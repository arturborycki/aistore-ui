package source

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"unicode/utf8"
)

// rowProblem is a CSV structure error (bad quoting). The reader cannot
// resynchronise after one, so it is reported as a row error and reading
// stops. atEOF marks an unterminated quote at the end of the input, which in
// a truncated sample only means the sample was cut inside a field.
type rowProblem struct {
	RowError
	atEOF bool
}

func (p *rowProblem) Error() string { return fmt.Sprintf("line %d: %s", p.Line, p.Message) }

// csvScanner splits RFC 4180 input into records, tracking line numbers across
// quoted newlines and enforcing the column and field size limits before the
// data grows.
type csvScanner struct {
	r        io.Reader
	buf      []byte
	pos, end int
	rerr     error
	cfg      *csvConfig
	maxField int
	maxCols  int
	line     int64 // line of the next byte, 1-based
	started  bool

	// The current record: fields are data[start:ends[i]].
	data       []byte
	ends       []int
	quoted     []bool
	recLine    int64
	terminated bool // the record ended with a newline rather than EOF
}

func newCSVScanner(r io.Reader, cfg *csvConfig, lim Limits) *csvScanner {
	return &csvScanner{r: r, buf: make([]byte, 64<<10), cfg: cfg,
		maxField: lim.MaxFieldBytes, maxCols: lim.MaxColumns, line: 1}
}

func (s *csvScanner) fill() (byte, bool) {
	for s.rerr == nil {
		n, err := s.r.Read(s.buf)
		s.pos, s.end, s.rerr = 0, n, err
		if !s.started && n > 0 {
			s.started = true
			// A UTF-8 byte-order mark is skipped. Reads shorter than three
			// bytes at the very start are not worth handling: no real reader
			// returns them, and a split BOM then fails UTF-8 validation.
			if n >= 3 && s.buf[0] == 0xEF && s.buf[1] == 0xBB && s.buf[2] == 0xBF {
				s.pos = 3
			}
		}
		if s.pos < s.end {
			c := s.buf[s.pos]
			s.pos++
			return c, true
		}
	}
	return 0, false
}

func (s *csvScanner) readByte() (byte, bool) {
	if s.pos < s.end {
		c := s.buf[s.pos]
		s.pos++
		return c, true
	}
	return s.fill()
}

// readErr is the underlying reader's error, nil at a clean end of input.
func (s *csvScanner) readErr() error {
	if s.rerr == io.EOF {
		return nil
	}
	return s.rerr
}

const (
	stStart = iota
	stUnquoted
	stQuoted
	stAfterQuote
)

// next reads one record. It returns false at the end of input (err nil) or
// on an error: a *rowProblem, an ErrFormat/ErrLimit error with the line, or
// the reader's error. Blank lines are skipped.
func (s *csvScanner) next() (bool, error) {
	for {
		ok, blank, err := s.record()
		if err != nil || !ok {
			return false, err
		}
		if !blank {
			return true, s.validate()
		}
	}
}

func (s *csvScanner) record() (ok, blank bool, err error) {
	s.data, s.ends, s.quoted = s.data[:0], s.ends[:0], s.quoted[:0]
	s.recLine, s.terminated = s.line, false
	cfg := s.cfg
	state := stStart
	fieldStart := 0
	quoted := false
	any := false
	quoteOK := !cfg.noQuote

	endField := func() error {
		if len(s.ends) >= s.maxCols {
			return fmt.Errorf("%w: line %d has more than %d columns", ErrLimit, s.recLine, s.maxCols)
		}
		end := len(s.data)
		if cfg.trim && !quoted {
			for end > fieldStart && (s.data[end-1] == ' ' || s.data[end-1] == '\t') {
				end--
			}
			s.data = s.data[:end]
		}
		s.ends = append(s.ends, end)
		s.quoted = append(s.quoted, quoted)
		fieldStart, quoted = len(s.data), false
		return nil
	}
	appendByte := func(c byte) error {
		if len(s.data)-fieldStart >= s.maxField {
			return fmt.Errorf("%w: line %d: a field is larger than %d bytes", ErrLimit, s.line, s.maxField)
		}
		s.data = append(s.data, c)
		return nil
	}
	endLine := func() (bool, bool, error) {
		s.line++
		s.terminated = true
		if !any {
			return true, true, nil
		}
		if err := endField(); err != nil {
			return false, false, err
		}
		return true, false, nil
	}

	for {
		c, more := s.readByte()
		if !more {
			if err := s.readErr(); err != nil {
				return false, false, err
			}
			if state == stQuoted {
				return false, false, &rowProblem{RowError: RowError{Line: s.recLine,
					Message: "a quoted field is not closed before the end of the file"}, atEOF: true}
			}
			if !any {
				return false, false, nil
			}
			if err := endField(); err != nil {
				return false, false, err
			}
			return true, false, nil
		}
		switch state {
		case stStart:
			if c == '\n' {
				return endLine()
			}
			if c == '\r' {
				if n, ok := s.readByte(); ok {
					if n == '\n' {
						return endLine()
					}
					s.pos--
				}
			}
			any = true
			if cfg.trim && (c == ' ' || c == '\t') && c != cfg.delim {
				continue
			}
			if quoteOK && c == cfg.quote {
				state, quoted = stQuoted, true
				continue
			}
			if c == cfg.delim {
				if err := endField(); err != nil {
					return false, false, err
				}
				continue
			}
			state = stUnquoted
			if err := appendByte(c); err != nil {
				return false, false, err
			}
		case stUnquoted:
			switch c {
			case cfg.delim:
				if err := endField(); err != nil {
					return false, false, err
				}
				state = stStart
			case '\n':
				return endLine()
			case '\r':
				if n, ok := s.readByte(); ok {
					if n == '\n' {
						return endLine()
					}
					s.pos--
				}
				if err := appendByte(c); err != nil {
					return false, false, err
				}
			default:
				if err := appendByte(c); err != nil {
					return false, false, err
				}
				if err := s.copyRun(fieldStart, cfg.delim, '\n', '\r'); err != nil {
					return false, false, err
				}
			}
		case stQuoted:
			switch {
			case c == cfg.quote:
				state = stAfterQuote
			case c == cfg.escape:
				n, ok := s.readByte()
				if !ok {
					continue // EOF: reported as an unterminated quote above
				}
				if n != cfg.quote && n != cfg.escape {
					if err := appendByte(c); err != nil {
						return false, false, err
					}
				}
				if n == '\n' {
					s.line++
				}
				if err := appendByte(n); err != nil {
					return false, false, err
				}
			default:
				if c == '\n' {
					s.line++
				}
				if err := appendByte(c); err != nil {
					return false, false, err
				}
				if err := s.copyRun(fieldStart, cfg.quote, cfg.escape, '\n'); err != nil {
					return false, false, err
				}
			}
		case stAfterQuote:
			switch {
			case c == cfg.quote:
				if err := appendByte(c); err != nil {
					return false, false, err
				}
				state = stQuoted
			case c == cfg.delim:
				if err := endField(); err != nil {
					return false, false, err
				}
				state = stStart
			case c == '\n':
				return endLine()
			case c == '\r':
				if n, ok := s.readByte(); ok && n == '\n' {
					return endLine()
				}
				return false, false, &rowProblem{RowError: RowError{Line: s.line,
					Message: "unexpected character after a closing quote"}}
			case cfg.trim && (c == ' ' || c == '\t'):
			default:
				return false, false, &rowProblem{RowError: RowError{Line: s.line,
					Message: fmt.Sprintf("unexpected character %q after a closing quote", rune(c))}}
			}
		}
	}
}

// copyRun appends the bytes up to the next stop byte (or the end of the
// buffer) to the current field in one go: the fast path for ordinary text.
func (s *csvScanner) copyRun(fieldStart int, a, b, c byte) error {
	j := s.pos
	for j < s.end {
		x := s.buf[j]
		if x == a || x == b || x == c {
			break
		}
		j++
	}
	if j == s.pos {
		return nil
	}
	if len(s.data)-fieldStart+(j-s.pos) > s.maxField {
		return fmt.Errorf("%w: line %d: a field is larger than %d bytes", ErrLimit, s.line, s.maxField)
	}
	s.data = append(s.data, s.buf[s.pos:j]...)
	s.pos = j
	return nil
}

// validate checks the record for NUL bytes and invalid UTF-8.
func (s *csvScanner) validate() error {
	if i := bytes.IndexByte(s.data, 0); i >= 0 {
		return fmt.Errorf("%w: line %d contains a NUL byte; is this a text file?", ErrFormat,
			s.recLine+int64(bytes.Count(s.data[:i], []byte{'\n'})))
	}
	start := 0
	for _, end := range s.ends {
		f := s.data[start:end]
		if !utf8.Valid(f) {
			off := start
			for len(f) > 0 {
				r, size := utf8.DecodeRune(f)
				if r == utf8.RuneError && size <= 1 {
					break
				}
				f, off = f[size:], off+size
			}
			return fmt.Errorf("%w: line %d is not valid UTF-8 (only UTF-8 files can be loaded)", ErrFormat,
				s.recLine+int64(bytes.Count(s.data[:off], []byte{'\n'})))
		}
		start = end
	}
	return nil
}

func (s *csvScanner) numFields() int { return len(s.ends) }

func (s *csvScanner) field(i int) string {
	start := 0
	if i > 0 {
		start = s.ends[i-1]
	}
	return string(s.data[start:s.ends[i]])
}

// fieldBytes returns field i without copying; valid until the next record.
func (s *csvScanner) fieldBytes(i int) []byte {
	start := 0
	if i > 0 {
		start = s.ends[i-1]
	}
	return s.data[start:s.ends[i]]
}

func isRowProblem(err error) (*rowProblem, bool) {
	var p *rowProblem
	ok := errors.As(err, &p)
	return p, ok
}
