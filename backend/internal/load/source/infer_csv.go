package source

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/apache/iceberg-go"
)

// colStats accumulates what the sample says about one column.
type colStats struct {
	n                         int // non-null values
	boolN, intN, decN, floatN int
	dateN, tsN, tstzN, uuidN  int
	intDigits, scale          int
	scaleSet, scaleMixed      bool
	nanos                     bool
}

func (c *colStats) add(v string, cfg *csvConfig) {
	c.n++
	if isInferBool(v) {
		c.boolN++
	}
	switch k, id, fd := classifyNumber(v); k {
	case numInt:
		c.intN++
		c.intDigits = max(c.intDigits, id)
	case numDecimal:
		c.decN++
		c.intDigits = max(c.intDigits, id)
		if fd > 0 {
			if c.scaleSet && fd != c.scale {
				c.scaleMixed = true
			}
			c.scale, c.scaleSet = max(c.scale, fd), true
		}
	case numFloat:
		c.floatN++
	}
	if _, ok := parseDateText(v, cfg.dateFormat); ok {
		c.dateN++
	}
	if t, ok := parseTimestampText(v, cfg); ok && t.hasTime {
		if t.hasOffset {
			c.tstzN++
		} else {
			c.tsN++
		}
		if t.fracDigits > 6 {
			c.nanos = true
		}
	}
	if _, ok := parseUUID(v); ok {
		c.uuidN++
	}
}

// infer picks the column type (first match of §4.1 wins) and any warning.
func (c *colStats) infer(name string, formatVersion int) (iceberg.Type, string) {
	n := c.n
	switch {
	case n == 0:
		if formatVersion >= 3 {
			return iceberg.PrimitiveTypes.Unknown, fmt.Sprintf("column `%s`: no values in the sample; typed as unknown, which must be retyped before data can be loaded", name)
		}
		return iceberg.PrimitiveTypes.String, fmt.Sprintf("column `%s`: no values in the sample; typed as string", name)
	case c.boolN == n:
		return iceberg.PrimitiveTypes.Bool, ""
	case c.intN == n:
		return iceberg.PrimitiveTypes.Int64, ""
	case c.intN+c.decN == n && !c.scaleMixed && c.intDigits+c.scale <= 38:
		if c.scale == 0 { // integers beyond int64
			return iceberg.MustDecimalTypeOf(38, 0), ""
		}
		return iceberg.MustDecimalTypeOf(roundPrecision(max(c.intDigits+c.scale, 1)), c.scale), ""
	case c.intN+c.decN+c.floatN == n:
		return iceberg.PrimitiveTypes.Float64, ""
	case c.dateN == n:
		return iceberg.PrimitiveTypes.Date, ""
	case c.tsN == n || c.tstzN == n:
		tz := c.tstzN == n
		if c.nanos {
			if formatVersion >= 3 {
				if tz {
					return iceberg.PrimitiveTypes.TimestampTzNs, ""
				}
				return iceberg.PrimitiveTypes.TimestampNs, ""
			}
			w := fmt.Sprintf("column `%s`: values have more than 6 fraction digits; a v%d table stores microseconds, so the extra digits are truncated (a v3 table keeps nanoseconds)", name, max(formatVersion, 1))
			if tz {
				return iceberg.PrimitiveTypes.TimestampTz, w
			}
			return iceberg.PrimitiveTypes.Timestamp, w
		}
		if tz {
			return iceberg.PrimitiveTypes.TimestampTz, ""
		}
		return iceberg.PrimitiveTypes.Timestamp, ""
	case c.uuidN == n:
		return iceberg.PrimitiveTypes.UUID, ""
	}
	if c.tsN > 0 && c.tstzN > 0 && c.tsN+c.tstzN == n {
		return iceberg.PrimitiveTypes.String, fmt.Sprintf("column `%s`: some timestamps have a time zone offset and some do not; typed as string", name)
	}
	best, what := 0, ""
	for _, k := range []struct {
		n    int
		what string
	}{
		{c.intN + c.decN + c.floatN, "numbers"},
		{c.boolN, "booleans"},
		{c.dateN, "dates"},
		{c.tsN + c.tstzN, "timestamps"},
		{c.uuidN, "UUIDs"},
	} {
		if k.n > best {
			best, what = k.n, k.what
		}
	}
	if best*2 >= n {
		return iceberg.PrimitiveTypes.String, fmt.Sprintf("column `%s`: %d of %d sampled values are not %s; typed as string", name, n-best, n, what)
	}
	return iceberg.PrimitiveTypes.String, ""
}

// columnNames turns header cells into unique, non-empty names (or col_1..
// without a header). Infer and Open use the same function, so a mapping
// made from a preview names the same columns.
func columnNames(header []string, n int) ([]string, []Warning) {
	var warns []Warning
	out := make([]string, n)
	seen := map[string]bool{}
	for i := range n {
		name := ""
		if i < len(header) {
			name = strings.TrimSpace(header[i])
		}
		if name == "" {
			name = "col_" + strconv.Itoa(i+1)
			if header != nil {
				warns = append(warns, Warning{Column: name, Message: fmt.Sprintf("column %d has no name in the header; named `%s`", i+1, name)})
			}
		}
		base := name
		for k := 2; seen[strings.ToLower(name)]; k++ {
			name = base + "_" + strconv.Itoa(k)
		}
		if name != base {
			warns = append(warns, Warning{Column: name, Message: fmt.Sprintf("column name `%s` appears more than once; this one is named `%s`", base, name)})
		}
		seen[strings.ToLower(name)] = true
		out[i] = name
	}
	return out, warns
}

// sampleReader turns the end of a truncated gzip sample into a clean EOF.
type sampleReader struct {
	r         io.Reader
	truncated bool
}

func (s *sampleReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if err != nil && errors.Is(err, io.ErrUnexpectedEOF) {
		s.truncated = true
		err = io.EOF
	}
	return n, err
}

func inferCSV(ctx context.Context, opts Options, sample []byte, fileSize int64, lim Limits) (*Preview, error) {
	cfg, err := opts.CSV.config()
	if err != nil {
		return nil, err
	}
	r, gz, err := decompress(bytes.NewReader(sample), min(lim.MaxInflated, maxSampleInflated), true)
	if err != nil {
		return nil, err
	}
	sr := &sampleReader{r: r}
	// The sample is the whole file when it is as long as the file; a gzip
	// sample is complete when the stream ends cleanly.
	truncated := fileSize <= 0 || int64(len(sample)) < fileSize
	sc := newCSVScanner(sr, &cfg, lim)

	type rec struct {
		line   int64
		fields []string
		quoted []bool
	}
	var recs []rec
	var stopWarn *Warning
	for len(recs) <= MaxSampleRows {
		if len(recs)%1024 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		ok, err := sc.next()
		if err != nil {
			if p, isP := isRowProblem(err); isP {
				if !(p.atEOF && (truncated || sr.truncated)) {
					stopWarn = &Warning{Message: fmt.Sprintf("line %d: %s; the load would fail there", p.Line, p.Message)}
				}
				break
			}
			if gz && errors.Is(err, ErrFormat) && sr.truncated {
				break
			}
			return nil, err
		}
		if !ok {
			break
		}
		if !sc.terminated && (!gz && truncated || gz && (sr.truncated || isSoftCapped(r))) {
			break // the sample ends inside this record
		}
		rc := rec{line: sc.recLine, fields: make([]string, sc.numFields()), quoted: append([]bool(nil), sc.quoted...)}
		for i := range rc.fields {
			rc.fields[i] = sc.field(i)
		}
		recs = append(recs, rc)
	}
	if len(recs) == 0 {
		return nil, fmt.Errorf("%w: the sample has no rows", ErrFormat)
	}

	var header []string
	data := recs
	if cfg.header {
		header = recs[0].fields
		data = recs[1:]
	}
	if len(data) > MaxSampleRows {
		data = data[:MaxSampleRows]
	}
	width := len(recs[0].fields)
	names, warns := columnNames(header, width)
	stats := make([]colStats, width)
	p := &Preview{Columns: names, RowCount: -1}
	badRows := 0
	for _, r := range data {
		if len(r.fields) != width {
			if badRows < 3 {
				warns = append(warns, Warning{Message: fmt.Sprintf("line %d has %d fields, expected %d; the load would fail there", r.line, len(r.fields), width)})
			}
			badRows++
			continue
		}
		var row []*string
		if len(p.Rows) < MaxPreviewRows {
			row = make([]*string, width)
		}
		for i, v := range r.fields {
			if cfg.isNull(v, r.quoted[i]) {
				continue
			}
			stats[i].add(v, &cfg)
			if row != nil {
				row[i] = &r.fields[i]
			}
		}
		if row != nil {
			p.Rows = append(p.Rows, row)
		}
	}
	if badRows > 3 {
		warns = append(warns, Warning{Message: fmt.Sprintf("%d sampled lines have the wrong number of fields", badRows)})
	}
	if stopWarn != nil {
		warns = append(warns, *stopWarn)
	}
	fields := make([]iceberg.NestedField, width)
	for i := range stats {
		t, w := stats[i].infer(names[i], opts.FormatVersion)
		fields[i] = iceberg.NestedField{ID: i + 1, Name: names[i], Type: t}
		if w != "" {
			warns = append(warns, Warning{Column: names[i], Message: w, Inference: true})
		}
	}
	p.Schema = iceberg.NewSchema(0, fields...)
	p.Warnings = warns
	return p, nil
}

// isSoftCapped reports whether a gzip sample stopped at the inflate cap.
func isSoftCapped(r io.Reader) bool {
	if g, ok := r.(*gzipErrReader); ok {
		if c, ok := g.r.(*cappedReader); ok {
			return c.n >= c.max
		}
	}
	return false
}
