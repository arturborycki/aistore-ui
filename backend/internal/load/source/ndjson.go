package source

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"unicode/utf8"
)

// NDJSON input (docs/DATA_LOADING.md §4.3): one JSON object per line.
//
// Lines are read with lineReader (gzip and UTF-8 handling as for CSV; a
// whole line is bounded by Limits.MaxFieldBytes), checked with encoding/json
// (strict: one value per line, no trailing text) and then parsed into an
// ordered jval tree, so object keys keep their file order. Blank lines are
// skipped. A line that is not JSON, or JSON but not an object, is a row
// error (skippable in skip mode); invalid UTF-8, NUL bytes, an over-long
// line and values nested deeper than Limits.MaxNestedDepth fail the load.

// lineReader splits input into lines, numbering them from 1.
type lineReader struct {
	br  *bufio.Reader
	buf []byte
	max int
	// line is the number of the line last returned; terminated says it
	// ended with a newline rather than the end of the input.
	line       int64
	terminated bool
}

func newLineReader(r io.Reader, maxLine int) *lineReader {
	return &lineReader{br: bufio.NewReaderSize(r, 64<<10), max: maxLine}
}

// next returns the next line without its line ending (valid until the next
// call); ok is false at the end of the input.
func (l *lineReader) next() (line []byte, ok bool, err error) {
	l.buf = l.buf[:0]
	l.terminated = false
	for {
		chunk, err := l.br.ReadSlice('\n')
		l.buf = append(l.buf, chunk...)
		if len(l.buf) > l.max+2 { // room for "\r\n"
			return nil, false, fmt.Errorf("%w: line %d is longer than %d bytes", ErrLimit, l.line+1, l.max)
		}
		if err == nil {
			l.terminated = true
			break
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err == io.EOF {
			if len(l.buf) == 0 {
				return nil, false, nil
			}
			break
		}
		return nil, false, err
	}
	l.line++
	b := l.buf
	if l.terminated {
		b = b[:len(b)-1]
		if n := len(b); n > 0 && b[n-1] == '\r' {
			b = b[:n-1]
		}
	}
	if l.line == 1 {
		b = bytes.TrimPrefix(b, []byte{0xEF, 0xBB, 0xBF})
	}
	if len(b) > l.max {
		return nil, false, fmt.Errorf("%w: line %d is longer than %d bytes", ErrLimit, l.line, l.max)
	}
	return b, true, nil
}

// checkText rejects NUL bytes and invalid UTF-8 (format errors, as in CSV).
func checkText(b []byte, line int64) error {
	if bytes.IndexByte(b, 0) >= 0 {
		return fmt.Errorf("%w: line %d contains a NUL byte; is this a text file?", ErrFormat, line)
	}
	if !utf8.Valid(b) {
		return fmt.Errorf("%w: line %d is not valid UTF-8 (only UTF-8 files can be loaded)", ErrFormat, line)
	}
	return nil
}

func isBlank(b []byte) bool {
	for _, c := range b {
		if c != ' ' && c != '\t' && c != '\r' {
			return false
		}
	}
	return true
}

// jkind is a JSON value's kind.
type jkind uint8

const (
	jNull jkind = iota
	jBool
	jNumber
	jString
	jObject
	jArray
)

func (k jkind) String() string {
	return [...]string{"null", "boolean", "number", "string", "object", "array"}[k]
}

// jval is a parsed JSON value. Objects keep their keys in file order
// (duplicates included; readers let the last one win).
type jval struct {
	kind jkind
	b    bool
	s    string // number literal as written, or the decoded string
	raw  []byte // object or array text, aliasing the line
	keys []string
	vals []jval // object values or array elements
}

// text is how a value loads into a string column and shows in a preview:
// strings as their content, numbers as written, objects and arrays as
// compact JSON.
func (v *jval) text() string {
	switch v.kind {
	case jBool:
		if v.b {
			return "true"
		}
		return "false"
	case jNumber, jString:
		return v.s
	case jObject, jArray:
		var buf bytes.Buffer
		if json.Compact(&buf, v.raw) == nil {
			return buf.String()
		}
		return string(v.raw)
	}
	return ""
}

// errTooDeep is returned by parseLine for values nested too deeply.
var errTooDeep = errors.New("too deep")

// lineProblem is why a line is not a loadable object ("" when it is).
func lineProblem(line []byte) string {
	if json.Valid(line) {
		return ""
	}
	var raw json.RawMessage
	err := json.Unmarshal(line, &raw)
	var se *json.SyntaxError
	if errors.As(err, &se) {
		return fmt.Sprintf("the line is not valid JSON: %s (at byte %d)", se.Error(), se.Offset)
	}
	if err != nil {
		return "the line is not valid JSON: " + err.Error()
	}
	return "the line is not valid JSON"
}

// parseLine parses one line into a value. It returns a non-empty problem
// for a line that is not a JSON object, and errTooDeep when values nest
// more than maxDepth levels below the top-level object.
func parseLine(line []byte, maxDepth int) (jval, string, error) {
	if p := lineProblem(line); p != "" {
		return jval{}, p, nil
	}
	ps := jparser{b: line, maxDepth: maxDepth}
	ps.ws()
	v, err := ps.value(0)
	if err != nil {
		return jval{}, "", err
	}
	if v.kind != jObject {
		return jval{}, fmt.Sprintf("the line is a JSON %s, not an object", v.kind), nil
	}
	return v, "", nil
}

// jparser parses JSON that json.Valid accepted, so it checks only what it
// needs to stay in bounds.
type jparser struct {
	b        []byte
	i        int
	maxDepth int
}

func (p *jparser) ws() {
	for p.i < len(p.b) {
		switch p.b[p.i] {
		case ' ', '\t', '\r', '\n':
			p.i++
		default:
			return
		}
	}
}

func (p *jparser) value(depth int) (jval, error) {
	if depth > p.maxDepth {
		return jval{}, errTooDeep
	}
	if p.i >= len(p.b) {
		return jval{}, io.ErrUnexpectedEOF
	}
	switch c := p.b[p.i]; {
	case c == '{':
		start := p.i
		p.i++
		v := jval{kind: jObject}
		p.ws()
		if p.i < len(p.b) && p.b[p.i] == '}' {
			p.i++
			v.raw = p.b[start:p.i]
			return v, nil
		}
		for p.i < len(p.b) {
			p.ws()
			k, err := p.str()
			if err != nil {
				return jval{}, err
			}
			p.ws()
			p.i++ // ':'
			p.ws()
			e, err := p.value(depth + 1)
			if err != nil {
				return jval{}, err
			}
			v.keys = append(v.keys, k)
			v.vals = append(v.vals, e)
			p.ws()
			if p.i < len(p.b) && p.b[p.i] == ',' {
				p.i++
				continue
			}
			p.i++ // '}'
			break
		}
		v.raw = p.b[start:min(p.i, len(p.b))]
		return v, nil
	case c == '[':
		start := p.i
		p.i++
		v := jval{kind: jArray}
		p.ws()
		if p.i < len(p.b) && p.b[p.i] == ']' {
			p.i++
			v.raw = p.b[start:p.i]
			return v, nil
		}
		for p.i < len(p.b) {
			p.ws()
			e, err := p.value(depth + 1)
			if err != nil {
				return jval{}, err
			}
			v.vals = append(v.vals, e)
			p.ws()
			if p.i < len(p.b) && p.b[p.i] == ',' {
				p.i++
				continue
			}
			p.i++ // ']'
			break
		}
		v.raw = p.b[start:min(p.i, len(p.b))]
		return v, nil
	case c == '"':
		s, err := p.str()
		return jval{kind: jString, s: s}, err
	case c == 't':
		p.i += 4
		return jval{kind: jBool, b: true}, nil
	case c == 'f':
		p.i += 5
		return jval{kind: jBool}, nil
	case c == 'n':
		p.i += 4
		return jval{kind: jNull}, nil
	}
	start := p.i
	for p.i < len(p.b) {
		switch p.b[p.i] {
		case '-', '+', '.', 'e', 'E', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
			p.i++
			continue
		}
		break
	}
	if p.i == start {
		return jval{}, fmt.Errorf("unexpected %q", p.b[p.i])
	}
	return jval{kind: jNumber, s: string(p.b[start:p.i])}, nil
}

// str reads a string token, decoding escapes like encoding/json does.
func (p *jparser) str() (string, error) {
	if p.i >= len(p.b) || p.b[p.i] != '"' {
		return "", errors.New("expected a string")
	}
	start := p.i
	p.i++
	esc := false
	for p.i < len(p.b) {
		c := p.b[p.i]
		if c == '\\' {
			esc = true
			p.i += 2
			continue
		}
		p.i++
		if c == '"' {
			if !esc {
				return string(p.b[start+1 : p.i-1]), nil
			}
			var s string
			err := json.Unmarshal(p.b[start:p.i], &s)
			return s, err
		}
	}
	return "", io.ErrUnexpectedEOF
}
