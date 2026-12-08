package source

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"
)

// How a cell format shows numbers (styles.xml, cellXfs).
type styleKind uint8

const (
	styleNumber   styleKind = iota
	styleDate               // a date format; a serial with a fraction is still a timestamp
	styleDateTime           // date and time of day
	styleTime               // time of day only (a serial ≥ 1 is a timestamp)
)

// builtinFormat classifies Excel's built-in number formats (ECMA-376
// §18.8.30). 27-36 and 50-58 are the East Asian date and time formats.
func builtinFormat(id int) styleKind {
	switch {
	case id >= 14 && id <= 17, id >= 27 && id <= 31, id == 36, id >= 50 && id <= 58:
		return styleDate
	case id == 22:
		return styleDateTime
	case id >= 18 && id <= 21, id == 45, id == 47, id >= 32 && id <= 35:
		return styleTime
	}
	// 46 is [h]:mm:ss, an elapsed time: a number of days, not a date.
	return styleNumber
}

// classifyFormat classifies a custom number format code by its first
// section: y and d mean a date, h, s and AM/PM a time, m is minutes next to
// h or s and months otherwise. Quoted text, escaped characters and
// [colour] or [$-locale] brackets are ignored; [h], [m] or [s] make an
// elapsed time, which stays a number.
func classifyFormat(code string) styleKind {
	var letters []byte
	add := func(c byte) {
		if n := len(letters); n == 0 || letters[n-1] != c {
			letters = append(letters, c)
		}
	}
	lower := strings.ToLower(code)
loop:
	for i := 0; i < len(lower); i++ {
		c := lower[i]
		switch {
		case c == ';':
			break loop
		case c == '"':
			j := strings.IndexByte(lower[i+1:], '"')
			if j < 0 {
				break loop
			}
			i += j + 1
		case c == '\\' || c == '_' || c == '*':
			i++
		case c == '[':
			j := strings.IndexByte(lower[i:], ']')
			if j < 0 {
				break loop
			}
			if in := lower[i+1 : i+j]; in != "" && strings.Trim(in, "hms") == "" {
				return styleNumber // [h]:mm elapsed time
			}
			i += j
		case strings.HasPrefix(lower[i:], "general"):
			i += len("general") - 1
		case strings.HasPrefix(lower[i:], "am/pm"):
			add('a')
			i += len("am/pm") - 1
		case strings.HasPrefix(lower[i:], "a/p"):
			add('a')
			i += len("a/p") - 1
		case c == 'e' && i+1 < len(lower) && (lower[i+1] == '+' || lower[i+1] == '-'):
			i++ // scientific notation
		case c == 'y' || c == 'd' || c == 'h' || c == 'm' || c == 's':
			add(c)
		}
	}
	hasDate, hasTime := false, false
	for k, c := range letters {
		switch c {
		case 'y', 'd':
			hasDate = true
		case 'h', 's', 'a':
			hasTime = true
		case 'm':
			if k > 0 && letters[k-1] == 'h' || k+1 < len(letters) && letters[k+1] == 's' {
				hasTime = true
			} else {
				hasDate = true
			}
		}
	}
	switch {
	case hasDate && hasTime:
		return styleDateTime
	case hasDate:
		return styleDate
	case hasTime:
		return styleTime
	}
	return styleNumber
}

func (b *xlsxBook) styleOf(s string) styleKind {
	if s == "" {
		return styleNumber
	}
	i, err := strconv.Atoi(s)
	if err != nil || i < 0 || i >= len(b.styles) {
		return styleNumber
	}
	return b.styles[i]
}

// maxExcelSerial is 9999-12-31 in the 1900 date system.
const maxExcelSerial = 2958466

// serialText converts an Excel date serial to ISO text: a date, a
// timestamp, or a time of day. why is set when the serial is no date.
func serialText(v float64, kind styleKind, date1904 bool) (text, why string) {
	if math.IsNaN(v) || v < 0 || v >= maxExcelSerial {
		return "", "is outside Excel's date range"
	}
	// Excel keeps milliseconds; the binary fraction is rounded to them.
	ms := int64(math.Round(v * 86_400_000))
	day, tod := ms/86_400_000, ms%86_400_000
	if kind == styleTime && day == 0 {
		return clockText(tod), ""
	}
	var days int64
	switch {
	case date1904:
		days = daysFromCivil(1904, 1, 1) + day
	case day == 60:
		return "", "is 1900-02-29, a day that does not exist (Excel's 1900 leap-year bug)"
	case day < 60:
		// Day 0 is Excel's "1900-01-00", the day before 1900-01-01.
		days = daysFromCivil(1899, 12, 31) + day
	default:
		days = daysFromCivil(1899, 12, 30) + day
	}
	if days > daysFromCivil(9999, 12, 31) {
		return "", "is outside Excel's date range"
	}
	date := time.Unix(days*86400, 0).UTC().Format("2006-01-02")
	if kind == styleDate && tod == 0 {
		return date, ""
	}
	return date + "T" + clockText(tod), ""
}

func clockText(ms int64) string {
	s := fmt.Sprintf("%02d:%02d:%02d", ms/3_600_000, ms/60_000%60, ms/1000%60)
	if f := ms % 1000; f != 0 {
		s += fmt.Sprintf(".%03d", f)
	}
	return s
}

// numberText writes a number the way the CSV rules read it: whole numbers
// exactly, others at Excel's 15 significant digits (so 0.1+0.2 reads 0.3,
// as Excel shows it), in exponent form when very large or small.
func numberText(v float64) string {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return strconv.FormatFloat(v, 'g', -1, 64)
	}
	if v == math.Trunc(v) && math.Abs(v) < 1<<53 {
		return strconv.FormatInt(int64(v), 10)
	}
	r, _ := strconv.ParseFloat(strconv.FormatFloat(v, 'g', 15, 64), 64)
	if a := math.Abs(r); a != 0 && (a < 1e-10 || a >= 1<<53) {
		return strconv.FormatFloat(r, 'g', -1, 64)
	}
	return strconv.FormatFloat(r, 'f', -1, 64)
}

// ---------------------------------------------------------------- cells

type cellKind uint8

const (
	cellEmpty   cellKind = iota // no value, an empty string, or a formula never calculated
	cellNumber                  // text: numberText(num)
	cellString                  // text: the string
	cellBool                    // text: "true" or "false"
	cellDate                    // text: ISO date, timestamp or time of day
	cellError                   // text: Excel's error code, e.g. #N/A
	cellInvalid                 // text: why the value cannot be read
)

type xcell struct {
	col  int // 0-based
	kind cellKind
	text string
	num  float64
	// formula is set for a formula cell without a saved result.
	formula bool
}

// sheetScanner reads a worksheet's rows as a stream.
type sheetScanner struct {
	b      *xlsxBook
	x      *xmlReader
	inData bool
	done   bool
	row    int64 // the current row's number in the sheet, 1-based
	cells  []xcell
}

func (b *xlsxBook) openSheet(s sheetRef) (*sheetScanner, error) {
	f := b.part(s.part)
	if f == nil {
		return nil, fmt.Errorf("%w: the workbook has no part %s for sheet %q", ErrFormat, s.part, s.name)
	}
	r, err := b.open(f, 0)
	if err != nil {
		if errors.Is(err, errSampleEnd) {
			return nil, fmt.Errorf("%w: the preview sample does not include sheet %q", ErrFormat, s.name)
		}
		return nil, err
	}
	// A tag with its attributes, or one value, is far below this.
	return &sheetScanner{b: b, x: newXMLReader(r, b.lim.MaxFieldBytes+64<<10, s.part)}, nil
}

// next reads the next <row>. It returns false after the last row.
func (s *sheetScanner) next() (bool, error) {
	if s.done {
		return false, nil
	}
	for {
		t, err := s.x.next()
		if err == io.EOF {
			if s.inData {
				return false, fmt.Errorf("%w: the sheet ends inside its data", ErrFormat)
			}
			s.done = true
			return false, nil
		}
		if err != nil {
			return false, err
		}
		switch t := t.(type) {
		case xml.StartElement:
			if !s.inData {
				s.inData = t.Name.Local == "sheetData"
				continue
			}
			if t.Name.Local == "row" {
				return true, s.readRow(t)
			}
			if err := s.x.skip(); err != nil {
				return false, err
			}
		case xml.EndElement:
			if s.inData && t.Name.Local == "sheetData" {
				// What follows (merged cells, filters...) is not read: a
				// merged range keeps its value in its top-left cell.
				s.done = true
				return false, nil
			}
		}
	}
}

func (s *sheetScanner) readRow(se xml.StartElement) error {
	n := s.row + 1
	if r := attr(se, "r"); r != "" {
		v, err := strconv.ParseInt(r, 10, 64)
		if err != nil || v < 1 || v > maxExcelRows {
			return fmt.Errorf("%w: row number %q is not valid", ErrFormat, r)
		}
		if v <= s.row {
			return fmt.Errorf("%w: row %d comes after row %d", ErrFormat, v, s.row)
		}
		n = v
	}
	if n > maxExcelRows {
		return fmt.Errorf("%w: the sheet has more than %d rows", ErrFormat, maxExcelRows)
	}
	s.row = n
	s.cells = s.cells[:0]
	last := -1
	for {
		t, err := s.x.next()
		if err != nil {
			return eofIsFormat(err, s.x.part)
		}
		switch t := t.(type) {
		case xml.StartElement:
			if t.Name.Local != "c" {
				if err := s.x.skip(); err != nil {
					return err
				}
				continue
			}
			c, err := s.readCell(t, last)
			if err != nil {
				return err
			}
			last = c.col
			if c.kind != cellEmpty || c.formula {
				s.cells = append(s.cells, c)
			}
		case xml.EndElement:
			if t.Name.Local == "row" {
				return nil
			}
		}
	}
}

// parseColumn reads the column letters of a cell reference such as "AB12".
func parseColumn(ref string) (int, bool) {
	col, i := 0, 0
	for ; i < len(ref); i++ {
		c := ref[i] | 0x20
		if c < 'a' || c > 'z' {
			break
		}
		if col = col*26 + int(c-'a'+1); col > maxExcelColumns {
			return 0, false
		}
	}
	if i == 0 || !allDigits(ref[i:]) {
		return 0, false
	}
	return col - 1, true
}

// columnLetters names a 0-based column as Excel does (A, B, ..., AA).
func columnLetters(col int) string {
	var b []byte
	for col++; col > 0; col = (col - 1) / 26 {
		b = append([]byte{byte('A' + (col-1)%26)}, b...)
	}
	return string(b)
}

func (s *sheetScanner) readCell(se xml.StartElement, last int) (xcell, error) {
	c := xcell{col: last + 1}
	if ref := attr(se, "r"); ref != "" {
		col, ok := parseColumn(ref)
		if !ok {
			return c, fmt.Errorf("%w: row %d: cell reference %q is not valid", ErrFormat, s.row, quoteValue(ref))
		}
		c.col = col
	}
	if c.col <= last {
		return c, fmt.Errorf("%w: row %d: cells are out of order", ErrFormat, s.row)
	}
	if c.col >= maxExcelColumns {
		return c, fmt.Errorf("%w: row %d has more than %d columns", ErrFormat, s.row, maxExcelColumns)
	}
	typ, style := attr(se, "t"), attr(se, "s")
	var v, inline string
	hasV, hasF, hasIS := false, false, false
	maxField := s.b.lim.MaxFieldBytes
	for {
		t, err := s.x.next()
		if err != nil {
			return c, eofIsFormat(err, s.x.part)
		}
		if t, ok := t.(xml.EndElement); ok && t.Name.Local == "c" {
			break
		}
		se, ok := t.(xml.StartElement)
		if !ok {
			continue
		}
		switch se.Name.Local {
		case "v":
			if v, err = s.x.text(maxField); err != nil {
				return c, cellLimit(err, s.row, c.col, maxField)
			}
			hasV = true
		case "is":
			if inline, err = s.inlineText(maxField); err != nil {
				return c, cellLimit(err, s.row, c.col, maxField)
			}
			hasIS = true
		case "f":
			hasF = true
			err = s.x.skip()
		default:
			err = s.x.skip()
		}
		if err != nil {
			return c, err
		}
	}
	switch typ {
	case "s":
		if !hasV {
			return c, nil
		}
		i, err := strconv.Atoi(strings.TrimSpace(v))
		str, ok := s.b.sst.get(i)
		if err != nil || !ok {
			if s.b.sst.truncated {
				return c, errSampleEnd
			}
			return c, fmt.Errorf("%w: cell %s%d refers to shared string %s, which does not exist", ErrFormat, columnLetters(c.col), s.row, quoteValue(v))
		}
		c.setString(str)
	case "inlineStr":
		if hasIS {
			c.setString(string(decodeOOXMLEscapes([]byte(inline))))
		} else if hasV {
			c.setString(v)
		}
	case "str":
		// A formula's text result.
		if hasV {
			c.setString(string(decodeOOXMLEscapes([]byte(v))))
		} else {
			c.formula = hasF
		}
	case "b":
		switch strings.TrimSpace(v) {
		case "1", "true", "TRUE":
			c.kind, c.text = cellBool, "true"
		case "0", "false", "FALSE":
			c.kind, c.text = cellBool, "false"
		case "":
			c.formula = hasF && !hasV
		default:
			c.kind, c.text = cellInvalid, quoteValue(v)+" is not a boolean"
		}
	case "e":
		if hasV {
			c.kind, c.text = cellError, strings.TrimSpace(v)
		}
	case "d":
		// An ISO 8601 date (strict OOXML and some writers).
		if !hasV {
			c.formula = hasF
			break
		}
		if _, ok := parseISO(strings.TrimSpace(v)); ok {
			c.kind, c.text = cellDate, strings.TrimSpace(v)
		} else if tm, ok := parseTimeOfDay(strings.TrimSpace(v)); ok {
			c.kind, c.text = cellDate, clockText(tm/1000)
		} else {
			c.kind, c.text = cellInvalid, quoteValue(v)+" is not an ISO date"
		}
	case "", "n":
		if !hasV || strings.TrimSpace(v) == "" {
			c.formula = hasF
			break
		}
		f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			c.kind, c.text = cellInvalid, quoteValue(v)+" is not a number"
			break
		}
		if k := s.b.styleOf(style); k != styleNumber {
			text, why := serialText(f, k, s.b.date1904)
			if why != "" {
				c.kind, c.text = cellInvalid, fmt.Sprintf("date serial %s %s", numberText(f), why)
			} else {
				c.kind, c.text = cellDate, text
			}
			break
		}
		c.kind, c.text, c.num = cellNumber, numberText(f), f
	default:
		c.kind, c.text = cellInvalid, "cell type "+quoteValue(typ)+" is not known"
	}
	return c, nil
}

func cellLimit(err error, row int64, col, max int) error {
	if errors.Is(err, ErrLimit) {
		return fmt.Errorf("%w: cell %s%d holds more than the %d bytes a value may have", ErrLimit, columnLetters(col), row, max)
	}
	return err
}

func (c *xcell) setString(s string) {
	if s == "" {
		return // an empty string is no value
	}
	c.kind, c.text = cellString, s
}

// inlineText reads an <is> element: the text of its t elements, phonetic
// runs (rPh) left out.
func (s *sheetScanner) inlineText(max int) (string, error) {
	var b []byte
	depth, inT, rph := 1, 0, 0
	for depth > 0 {
		t, err := s.x.next()
		if err != nil {
			return "", eofIsFormat(err, s.x.part)
		}
		switch t := t.(type) {
		case xml.StartElement:
			depth++
			switch t.Name.Local {
			case "t":
				inT++
			case "rPh":
				rph++
			}
		case xml.EndElement:
			depth--
			switch t.Name.Local {
			case "t":
				inT--
			case "rPh":
				rph--
			}
		case xml.CharData:
			if inT > 0 && rph == 0 {
				if len(b)+len(t) > max {
					return "", fmt.Errorf("%w: an inline string is longer than %d bytes", ErrLimit, max)
				}
				b = append(b, t...)
			}
		}
	}
	return string(b), nil
}

// hasValue reports whether a row holds any value (rows without are skipped).
func hasValue(cells []xcell) bool {
	for i := range cells {
		if cells[i].kind != cellEmpty {
			return true
		}
	}
	return false
}

// lastValueColumn is the 0-based column of the row's last value, or -1.
func lastValueColumn(cells []xcell) int {
	for i := len(cells) - 1; i >= 0; i-- {
		if cells[i].kind != cellEmpty {
			return cells[i].col
		}
	}
	return -1
}
