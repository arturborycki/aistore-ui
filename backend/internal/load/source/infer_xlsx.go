package source

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/apache/iceberg-go"
)

// XLSXOptions are the user's Excel settings. Zero values mean the defaults:
// the first worksheet, a header row, error cells failing the load.
type XLSXOptions struct {
	// Sheet is the worksheet to read, by name; "" is the first worksheet in
	// the workbook's tab order.
	Sheet string `json:"sheet,omitempty"`
	// Header: the first row holding a value names the columns (default
	// true). Without a header, columns are col_1, col_2... by position.
	Header *bool `json:"header,omitempty"`
	// ErrorsAsNull loads cells holding an Excel error (#N/A, #DIV/0!...) as
	// null; by default they are row errors (skippable with SkipBadRows).
	ErrorsAsNull bool `json:"errorsAsNull,omitempty"`
}

func (o XLSXOptions) header() bool { return o.Header == nil || *o.Header }

// openSampleBook opens a preview sample: the whole file, or ranges of it.
func openSampleBook(sample []byte, ranges []ByteRange, fileSize int64, lim Limits) (*xlsxBook, error) {
	if len(ranges) > 0 {
		sp, err := newSparse(sample, ranges, fileSize)
		if err != nil {
			return nil, err
		}
		return openBook(sp, fileSize, lim, true)
	}
	if fileSize > 0 && int64(len(sample)) != fileSize {
		return nil, fmt.Errorf("%w: an .xlsx preview needs the whole file, or byte ranges of it", ErrFormat)
	}
	return openBook(bytes.NewReader(sample), int64(len(sample)), lim, true)
}

// xlsxColStats adds Excel's own cell kinds to the CSV statistics.
type xlsxColStats struct {
	colStats
	dates     int // cells with a date format
	errors    int
	firstErr  string
	formulas  int // formulas without a saved result
	invalid   int
	firstWhy  string
	firstRow  int64
	firstCell string
}

func inferXLSX(ctx context.Context, opts Options, sample []byte, fileSize int64, lim Limits) (*Preview, error) {
	book, err := openSampleBook(sample, opts.SampleRanges, fileSize, lim)
	if err != nil {
		return nil, err
	}
	ref, err := book.sheetByName(opts.XLSX.Sheet)
	if err != nil {
		return nil, err
	}
	sc, err := book.openSheet(ref)
	if err != nil {
		return nil, err
	}
	header := opts.XLSX.header()

	type srow struct {
		n     int64
		cells []xcell
	}
	var headerRow *srow
	var rows []srow
	formulas := map[int]int{}
	ended := false
	for scanned := 0; len(rows) < MaxSampleRows; scanned++ {
		if scanned%1024 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		ok, err := sc.next()
		if err != nil {
			if errors.Is(err, errSampleEnd) {
				ended = true
				break // the sample ends here
			}
			return nil, err
		}
		if !ok {
			break
		}
		for _, c := range sc.cells {
			if c.formula {
				formulas[c.col]++
			}
		}
		if !hasValue(sc.cells) {
			continue
		}
		r := srow{n: sc.row, cells: append([]xcell(nil), sc.cells...)}
		if header && headerRow == nil {
			headerRow = &r
			continue
		}
		rows = append(rows, r)
	}
	if headerRow == nil && len(rows) == 0 && ended {
		return nil, fmt.Errorf("%w: the preview sample does not include the start of sheet %q", ErrFormat, ref.name)
	}
	if headerRow == nil && len(rows) == 0 {
		return nil, fmt.Errorf("%w: sheet %q has no values", ErrFormat, ref.name)
	}

	width := 0
	var headerText []string
	if header {
		width = lastValueColumn(headerRow.cells) + 1
		if width > lim.MaxColumns {
			return nil, fmt.Errorf("%w: the header has %d columns; at most %d are accepted", ErrLimit, width, lim.MaxColumns)
		}
		headerText = make([]string, width)
		for _, c := range headerRow.cells {
			if c.kind != cellEmpty {
				headerText[c.col] = c.text
			}
		}
	} else {
		for _, r := range rows {
			width = max(width, lastValueColumn(r.cells)+1)
		}
		if width > lim.MaxColumns {
			return nil, fmt.Errorf("%w: the sheet has values in %d columns; at most %d are accepted", ErrLimit, width, lim.MaxColumns)
		}
	}
	names, warns := columnNames(headerText, width)
	stats := make([]xlsxColStats, width)
	p := &Preview{Columns: names, RowCount: -1, Sheets: book.sheetNames(), Sheet: ref.name}
	beyond := 0
	for _, r := range rows {
		var row []*string
		if len(p.Rows) < MaxPreviewRows {
			row = make([]*string, width)
		}
		for i := range r.cells {
			c := &r.cells[i]
			if c.col >= width {
				if c.kind != cellEmpty {
					if beyond < 3 {
						warns = append(warns, Warning{Message: fmt.Sprintf("cell %s%d holds a value to the right of the header's last column; the load would fail there", columnLetters(c.col), r.n)})
					}
					beyond++
				}
				continue
			}
			st := &stats[c.col]
			switch c.kind {
			case cellEmpty:
				continue
			case cellError:
				if st.errors == 0 {
					st.firstErr = c.text
				}
				st.errors++
			case cellInvalid:
				if st.invalid == 0 {
					st.firstWhy, st.firstRow = c.text, r.n
					st.firstCell = columnLetters(c.col)
				}
				st.invalid++
				continue
			case cellDate:
				st.dates++
				st.add(c.text, isoConfig)
			default:
				st.add(c.text, isoConfig)
			}
			if row != nil {
				row[c.col] = &c.text
			}
		}
		if row != nil {
			p.Rows = append(p.Rows, row)
		}
	}
	if beyond > 3 {
		warns = append(warns, Warning{Message: fmt.Sprintf("%d sampled cells hold values to the right of the header's last column", beyond)})
	}
	fields := make([]iceberg.NestedField, width)
	for i := range stats {
		st := &stats[i]
		t, w := st.infer(names[i], opts.FormatVersion)
		if st.dates > 0 && st.dates == st.n && st.dateN+st.tsN == st.n && st.dateN > 0 && st.tsN > 0 {
			// Excel dates, some with a time of day: timestamps.
			t, w = iceberg.PrimitiveTypes.Timestamp, ""
		}
		fields[i] = iceberg.NestedField{ID: i + 1, Name: names[i], Type: t}
		if w != "" {
			warns = append(warns, Warning{Column: names[i], Message: w, Inference: true})
		}
		if st.errors > 0 {
			msg := fmt.Sprintf("column `%s`: %d sampled cells hold Excel errors (such as %s); ", names[i], st.errors, st.firstErr)
			if opts.XLSX.ErrorsAsNull {
				msg += "they load as null"
			} else {
				msg += "the load fails on them unless error cells load as null or bad rows are skipped"
			}
			warns = append(warns, Warning{Column: names[i], Message: msg})
		}
		if st.invalid > 0 {
			warns = append(warns, Warning{Column: names[i], Message: fmt.Sprintf("column `%s`: cell %s%d: %s; the load would fail there (%d sampled cells like it)", names[i], st.firstCell, st.firstRow, st.firstWhy, st.invalid)})
		}
		if n := formulas[i]; n > 0 {
			warns = append(warns, Warning{Column: names[i], Message: fmt.Sprintf("column `%s`: %d sampled cells hold formulas without a saved result; they load as null (open and save the file in Excel to calculate them)", names[i], n)})
		}
	}
	p.Schema = iceberg.NewSchema(0, fields...)
	p.Warnings = warns
	return p, nil
}
