// Package source turns an uploaded CSV, Parquet, NDJSON or Excel file into Arrow
// record batches shaped like an Iceberg table schema (docs/DATA_LOADING.md
// §4).
//
// It knows nothing about AIStor, HTTP or Iceberg metadata files: the load
// package (one level up) owns the request, the writer and the commit. This
// file is the contract between the two; the function bodies are filled in
// by the source implementation.
package source

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/iceberg-go"
)

// Format of an uploaded file.
type Format string

const (
	CSV     Format = "csv"
	Parquet Format = "parquet"
	// NDJSON is one JSON object per line (Phase 2, §4.3). Nested objects
	// map to struct, arrays to list, mixed types fall back to string; any
	// value also loads into a variant column (v3) when the user picks it.
	NDJSON Format = "ndjson"
	// XLSX is an Excel workbook (Phase 3): one worksheet, read like a CSV
	// file whose cells keep their types (xlsx_*.go). It needs random
	// access, like Parquet.
	XLSX Format = "xlsx"
)

// CSVOptions are the user's CSV settings (§3.1 step 4, §4.1). Zero values
// mean the defaults: delimiter ",", quote `"`, header true, null markers
// "" and `\N`, no trimming, ISO dates and timestamps.
//
// Delimiter is one of , ; | or a tab ("\t", `\t` or "tab"). Quote is " or '
// ("none" disables quoting); Escape is \ or the quote (default: a doubled
// quote). NullMarkers absent (nil) means the defaults; an empty list means
// no null markers, so an empty field is "" in a string column and a row
// error elsewhere. Null markers match unquoted fields only: `""` is always
// the empty string. Sub-microsecond digits are truncated for timestamp
// columns of v1/v2 tables (Infer warns about it).
type CSVOptions struct {
	Delimiter       string   `json:"delimiter,omitempty"`
	Quote           string   `json:"quote,omitempty"`
	Escape          string   `json:"escape,omitempty"`
	Header          *bool    `json:"header,omitempty"`
	NullMarkers     []string `json:"nullMarkers"`
	TrimSpace       bool     `json:"trimSpace,omitempty"`
	DateFormat      string   `json:"dateFormat,omitempty"`      // Go layout; empty = ISO 8601
	TimestampFormat string   `json:"timestampFormat,omitempty"` // Go layout; empty = ISO 8601
}

// Options for reading one file.
type Options struct {
	Format Format     `json:"format"`
	CSV    CSVOptions `json:"csv"`
	// FormatVersion of the target table (1, 2 or 3); decides whether
	// nanosecond timestamps and `unknown` may be inferred or written.
	FormatVersion int `json:"formatVersion"`
	// SkipBadRows (Phase 2): rows with a value that cannot be converted are
	// left out and reported instead of failing the load, up to
	// MaxSkippedRows (0 = 1000); one more fails the load as before. Format
	// errors (broken quoting, invalid UTF-8, a broken Parquet page) still
	// fail it. The reader then implements SkipReport.
	//
	// Skippable: a value that does not convert, a null in a required
	// column or field, a CSV line with the wrong number of fields, and an
	// NDJSON line that is not a JSON object (invalid JSON included). Not
	// skippable: CSV quoting errors, invalid UTF-8 or NUL bytes, limits
	// (including NDJSON nesting depth), gzip corruption, Parquet page
	// errors. See skip.go.
	SkipBadRows    bool  `json:"skipBadRows,omitempty"`
	MaxSkippedRows int64 `json:"maxSkippedRows,omitempty"`
	// XLSX are the Excel settings (Phase 3).
	XLSX XLSXOptions `json:"xlsx"`
	// SampleRanges (Infer, Excel only): the sample is these ranges of the
	// file, concatenated, rather than the whole file. A zip archive's
	// directory is at its end, so a preview of a large workbook sends the
	// directory, the small parts, and the start of the large ones.
	SampleRanges []ByteRange `json:"-"`
	// TableProperties are the target table's properties (Open): a geometry
	// or geography column whose CRS is projjson:<property> names one, and
	// the Arrow type of the column carries its PROJJSON, as iceberg-go's
	// writer expects.
	TableProperties map[string]string `json:"-"`
}

// Limits bound what a file may cost before anything is allocated (§8).
type Limits struct {
	MaxColumns     int   // load.maxColumns, default 1000 (NDJSON: distinct keys per object level)
	MaxFieldBytes  int   // one CSV field or one whole NDJSON line, default 1 MiB
	MaxInflated    int64 // gzip: decompressed bytes allowed in total; capped (and defaulted) at 4 GiB
	MaxNestedDepth int   // Parquet and NDJSON, default 32
}

// RowError is one rejected value. Line is 1-based in the (decompressed)
// file, counting the header; Row is 1-based among data rows. Column is the
// file column name ("" when the whole line is bad).
type RowError struct {
	Line    int64  `json:"line,omitempty"`
	Row     int64  `json:"row,omitempty"`
	Column  string `json:"column,omitempty"`
	Message string `json:"message"`
}

// RowErrors is returned (wrapped or not) by a reader when values cannot be
// converted. It holds at most MaxRowErrors entries; the load fails (§12.4).
type RowErrors struct {
	Errors []RowError
}

// MaxRowErrors is how many row errors are collected before a reader stops.
const MaxRowErrors = 20

func (e *RowErrors) Error() string {
	if len(e.Errors) == 0 {
		return "row errors"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d row error(s); first: ", len(e.Errors))
	f := e.Errors[0]
	if f.Line > 0 {
		fmt.Fprintf(&b, "line %d ", f.Line)
	}
	if f.Column != "" {
		fmt.Fprintf(&b, "column %q ", f.Column)
	}
	b.WriteString(f.Message)
	return b.String()
}

// ErrLimit marks a violated limit (too many columns, field too large,
// gzip bomb, bad Parquet footer sizes...). Wrap it with details.
var ErrLimit = errors.New("limit exceeded")

// ErrFormat marks input that is not the declared format (not UTF-8, no PAR1
// magic, broken footer...). Wrap it with details.
var ErrFormat = errors.New("invalid file")

// Warning is a non-fatal note shown to the user, e.g. "column `amount`: 3 of
// 1000 sampled values are not numbers; typed as string".
type Warning struct {
	Column  string `json:"column,omitempty"`
	Message string `json:"message"`
	// Blocking marks a problem that prevents the load (CheckMapping only).
	Blocking bool `json:"blocking,omitempty"`
	// Hint marks a note that only says how values are read into a variant,
	// geometry or geography column (as JSON, WKT, GeoJSON...): what such a
	// mapping is for, not a problem (CheckMapping only).
	Hint bool `json:"hint,omitempty"`
	// Inference marks a preview warning that is only about the type
	// inferred for the column (mixed JSON types, no values in the sample,
	// values that do not all parse as one type). It does not matter when
	// the column feeds a variant, geometry or geography column, which takes
	// the values as they are; every other warning (error cells, renamed or
	// dropped columns...) still does.
	Inference bool `json:"inference,omitempty"`
}

// Preview is what a sample tells about a file (§3.1 step 3).
type Preview struct {
	// Schema is the inferred Iceberg schema, field ids 1..n, all optional.
	Schema *iceberg.Schema
	// Columns are the file's column names in file order (CSV header or
	// generated col_1.., Parquet top-level fields, NDJSON top-level keys
	// in first-seen order).
	Columns []string
	// Rows are up to 50 sample rows as strings (CSV: as written; Parquet:
	// empty, the footer has no rows; NDJSON: strings as their content,
	// numbers as written, objects and arrays as compact JSON). nil marks a
	// null (or, for NDJSON, a missing key).
	Rows [][]*string
	// RowCount is known for Parquet (from the footer), -1 for CSV, NDJSON
	// and Excel.
	RowCount int64
	Warnings []Warning
	// Sheets are an Excel workbook's worksheets in tab order, and Sheet the
	// one previewed.
	Sheets []string
	Sheet  string
}

// Infer reads a sample: the first bytes of a CSV or NDJSON file (possibly
// gzip, the sample may end mid-line; drop the partial last line), or for
// Parquet the footer bytes (the file's last N bytes, ending with the 4-byte
// length and "PAR1"; fileSize is the whole file's size), or for Excel the
// whole file or the ranges of it that Options.SampleRanges list.
func Infer(ctx context.Context, opts Options, sample []byte, fileSize int64, lim Limits) (*Preview, error) {
	lim = lim.withDefaults()
	switch opts.Format {
	case CSV:
		return inferCSV(ctx, opts, sample, fileSize, lim)
	case Parquet:
		return inferParquet(ctx, opts, sample, fileSize, lim)
	case NDJSON:
		return inferNDJSON(ctx, opts, sample, fileSize, lim)
	case XLSX:
		return inferXLSX(ctx, opts, sample, fileSize, lim)
	}
	return nil, fmt.Errorf("%w: unknown format %q", ErrFormat, opts.Format)
}

// SkipReport is implemented by readers opened with Options.SkipBadRows
// (every reader Open returns implements it; without SkipBadRows it reports
// nothing). Valid after Next returned false.
type SkipReport interface {
	// SkippedRows is how many rows were left out.
	SkippedRows() int64
	// SkippedSample is up to MaxRowErrors of the reasons, in file order.
	SkippedSample() []RowError
}

// DefaultMaxSkippedRows is Options.MaxSkippedRows when it is 0.
const DefaultMaxSkippedRows = 1000

// ColumnMapping maps one top-level table column to a file column.
// File == "" means "no file column": the value is null (an error when the
// table column is required).
type ColumnMapping struct {
	Table string `json:"table"`
	File  string `json:"file"`
	// Encoding (geometry and geography columns only) is how text values
	// hold a geometry: "wkt", "wkb" (hexadecimal WKB or EWKB) or "geojson";
	// empty detects it per value. WKB bytes (Parquet binary columns) need
	// none. See geo.go.
	Encoding string `json:"encoding,omitempty"`
}

// Input is a file to read. CSV and NDJSON are read sequentially from Reader
// (gzip detected by magic bytes). Parquet and Excel need random access:
// ReaderAt + Size.
type Input struct {
	Reader   io.Reader
	ReaderAt io.ReaderAt
	Size     int64
}

// Open returns a reader of record batches whose Arrow schema is the one
// iceberg-go expects for target (table.SchemaToArrowSchema(target, nil,
// true, false)), so the batches can be passed to iceberg-go's append. Every
// target column appears; mapping says where its values come from. Values
// are converted per the coercion rules of §3.2/§4 (safe widenings, string
// to date/timestamp with the chosen format, exact decimals); a value that
// cannot be converted is a RowError. Next() stops with the error (a
// *RowErrors, ErrLimit or ErrFormat, possibly wrapped) available from
// Err(). batchRows bounds rows per batch (0 = 8192).
func Open(ctx context.Context, opts Options, in Input, target *iceberg.Schema, mapping []ColumnMapping, mem memory.Allocator, lim Limits, batchRows int) (array.RecordReader, error) {
	lim = lim.withDefaults()
	if mem == nil {
		mem = memory.DefaultAllocator
	}
	if batchRows <= 0 {
		batchRows = 8192
	}
	if target == nil {
		return nil, fmt.Errorf("%w: no target schema", ErrMapping)
	}
	switch opts.Format {
	case CSV:
		return openCSV(ctx, opts, in, target, mapping, mem, lim, batchRows)
	case Parquet:
		return openParquet(ctx, opts, in, target, mapping, mem, lim, batchRows)
	case NDJSON:
		return openNDJSON(ctx, opts, in, target, mapping, mem, lim, batchRows)
	case XLSX:
		return openXLSX(ctx, opts, in, target, mapping, mem, lim, batchRows)
	}
	return nil, fmt.Errorf("%w: unknown format %q", ErrFormat, opts.Format)
}

// CheckMapping reports problems with a mapping before any data is read
// (§3.2 step 2): unknown columns, required table columns without a file
// column, impossible conversions. fileTypes are the file's inferred or
// declared column types (from Preview.Schema). It returns nil when the
// mapping is usable; the messages are user-facing, and Blocking ones stop
// the load.
func CheckMapping(target *iceberg.Schema, fileTypes *iceberg.Schema, mapping []ColumnMapping, formatVersion int) []Warning {
	_ = formatVersion // fileTypes were inferred for this version already
	return checkMapping(target, fileTypes, nil, mapping)
}

// CheckMappingFormat is CheckMapping with the rules of one input format:
// for NDJSON, a file column of objects or arrays may also load into a
// string table column (as JSON text), any value into a variant column and
// text or GeoJSON objects into a geometry column, which Open supports. For
// CSV and Excel, whose values are text whatever was inferred, any column
// may load into a variant (as JSON) or geometry column (as WKT, hex WKB or
// GeoJSON). For Parquet it is CheckMapping.
func CheckMappingFormat(format Format, target *iceberg.Schema, fileTypes *iceberg.Schema, mapping []ColumnMapping, formatVersion int) []Warning {
	switch format {
	case NDJSON:
		return checkMappingWith(target, fileTypes, nil, mapping, jsonConvertible)
	case CSV, XLSX:
		return checkMappingWith(target, fileTypes, nil, mapping, textConvertible)
	}
	return CheckMapping(target, fileTypes, mapping, formatVersion)
}

// DefaultMapping matches file columns to table columns by name,
// case-insensitively.
func DefaultMapping(target *iceberg.Schema, fileColumns []string) []ColumnMapping {
	return defaultMapping(target, fileColumns)
}
