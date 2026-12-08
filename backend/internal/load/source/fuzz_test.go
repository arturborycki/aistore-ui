package source

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/iceberg-go"
)

var fuzzTarget = schemaOf(
	opt("a", iceberg.PrimitiveTypes.String),
	opt("b", iceberg.PrimitiveTypes.Int64),
	opt("c", iceberg.MustDecimalTypeOf(9, 2)),
	opt("d", iceberg.PrimitiveTypes.TimestampTz),
	opt("e", iceberg.PrimitiveTypes.Bool),
	opt("f", iceberg.PrimitiveTypes.Date),
)

// FuzzCSV: the CSV scanner, inference and reader never panic or leak, and
// fail only with the documented error kinds.
func FuzzCSV(f *testing.F) {
	f.Add([]byte("a,b,c,d,e,f\n1,2,3.5,2026-01-01T00:00:00Z,true,2026-01-01\n"), uint8(0))
	f.Add([]byte("a;b\r\n\"x\"\"y\";\"multi\nline\"\r\n"), uint8(1))
	f.Add([]byte("\xEF\xBB\xBFa\tb\n'q\\'x'\t\\N\n"), uint8(2))
	f.Add([]byte("\x1f\x8b\x08\x00\x00\x00\x00\x00\x00\xff"), uint8(3))
	f.Add([]byte("a\n\"unterminated\n"), uint8(0))
	f.Add([]byte("a,b,c,d,e,f\nx,y,z,1,2,3\n1,2,3.5,2026-01-01T00:00:00Z,true,2026-01-01\n1,2\nq,1,1,1,1,1\nr,1,1,1,1,1\n"), uint8(4))
	f.Fuzz(func(t *testing.T, data []byte, mode uint8) {
		csv := CSVOptions{}
		switch mode % 4 {
		case 1:
			csv.Delimiter = ";"
		case 2:
			csv.Delimiter, csv.Quote, csv.Escape, csv.TrimSpace = "\t", "'", `\`, true
		case 3:
			no := false
			csv.Header, csv.NullMarkers = &no, []string{}
		}
		lim := Limits{MaxColumns: 16, MaxFieldBytes: 256, MaxInflated: 1 << 20}
		ctx := context.Background()
		if _, err := Infer(ctx, Options{Format: CSV, CSV: csv, FormatVersion: int(mode%3) + 1}, data, int64(len(data)), lim); err != nil {
			checkKind(t, err)
		}
		mem := memory.NewCheckedAllocator(memory.NewGoAllocator())
		defer mem.AssertSize(t, 0)
		names := []string{"a", "b", "c", "d", "e", "f"}
		if mode%4 == 3 {
			names = []string{"col_1", "col_2", "col_3", "col_4", "col_5", "col_6"}
		}
		mapping := make([]ColumnMapping, len(names))
		for i, n := range names {
			mapping[i] = ColumnMapping{Table: fuzzTarget.Field(i).Name, File: n}
		}
		rdr, err := Open(ctx, Options{Format: CSV, CSV: csv, SkipBadRows: mode&4 != 0, MaxSkippedRows: 2}, Input{Reader: bytes.NewReader(data)}, fuzzTarget, mapping, mem, lim, 3)
		if err != nil {
			checkKind(t, err)
			return
		}
		defer rdr.Release()
		for rdr.Next() {
			if rdr.RecordBatch().NumCols() != 6 {
				t.Fatal("wrong width")
			}
		}
		if err := rdr.Err(); err != nil {
			checkKind(t, err)
		}
	})
}

func checkKind(t *testing.T, err error) {
	t.Helper()
	var re *RowErrors
	if errors.Is(err, ErrFormat) || errors.Is(err, ErrLimit) || errors.Is(err, ErrMapping) || errors.As(err, &re) {
		if re != nil && (len(re.Errors) == 0 || len(re.Errors) > MaxRowErrors) {
			t.Fatalf("row errors %d", len(re.Errors))
		}
		return
	}
	t.Fatalf("unexpected error kind: %v", err)
}

func fuzzParquetSeed(f *testing.F) []byte {
	sc := arrow.NewSchema([]arrow.Field{
		{Name: "a", Type: arrow.PrimitiveTypes.Int64, Nullable: true},
		{Name: "s", Type: arrow.StructOf(arrow.Field{Name: "x", Type: arrow.ListOf(arrow.BinaryTypes.String), Nullable: true}), Nullable: true},
		{Name: "m", Type: arrow.MapOf(arrow.BinaryTypes.String, &arrow.TimestampType{Unit: arrow.Nanosecond}), Nullable: true},
	}, nil)
	b := array.NewRecordBuilder(memory.DefaultAllocator, sc)
	defer b.Release()
	for _, fb := range b.Fields() {
		fb.AppendNull()
	}
	rec := b.NewRecordBatch()
	defer rec.Release()
	return writeParquet(f, rec, false)
}

// FuzzParquetFooter: footer checks, the Thrift pre-scan and metadata
// decoding never panic on arbitrary footers.
func FuzzParquetFooter(f *testing.F) {
	seed := fuzzParquetSeed(f)
	f.Add(footerOf(seed)[:len(footerOf(seed))-8], int64(len(seed)))
	f.Add([]byte{0x15, 0x00, 0x19, 0x1c}, int64(100))
	f.Add([]byte{0x19, 0xfc, 0xff, 0xff, 0xff, 0x0f}, int64(1000))
	f.Fuzz(func(t *testing.T, meta []byte, size int64) {
		tail := binary.LittleEndian.AppendUint32(append([]byte(nil), meta...), uint32(len(meta)))
		tail = append(tail, "PAR1"...)
		if size < int64(len(tail))+4 {
			size = int64(len(tail)) + 4
		}
		for _, fv := range []int{2, 3} {
			p, err := Infer(context.Background(), Options{Format: Parquet, FormatVersion: fv}, tail, size, Limits{MaxColumns: 50})
			if err != nil {
				checkKind(t, err)
				continue
			}
			if p.Schema == nil || len(p.Schema.Fields()) != len(p.Columns) {
				t.Fatalf("schema %v columns %v", p.Schema, p.Columns)
			}
		}
	})
}

// A whole hostile file through Open: the footer is valid, the pages are
// garbage; reading fails cleanly.
func TestOpenParquetCorruptPages(t *testing.T) {
	rec := richRecord(t)
	defer rec.Release()
	data := bytes.Clone(writeParquet(t, rec, false))
	footerStart := len(data) - len(footerOf(data))
	for i := 4; i < footerStart; i += 7 {
		data[i] ^= 0x5a
	}
	rows, err := openParquetData(t, data, schemaOf(opt("i64", iceberg.PrimitiveTypes.Int64), opt("s", iceberg.PrimitiveTypes.String)), 2,
		[]ColumnMapping{{Table: "i64", File: "i64"}, {Table: "s", File: "s"}})
	if err == nil {
		t.Logf("corrupt pages read as %q", rows) // possible with lucky bytes; must not panic
	} else {
		checkKind(t, err)
	}
}

var fuzzJSONTarget = schemaOf(
	opt("a", iceberg.PrimitiveTypes.String),
	opt("b", iceberg.PrimitiveTypes.Int64),
	opt("c", iceberg.MustDecimalTypeOf(9, 2)),
	opt("d", iceberg.PrimitiveTypes.TimestampTz),
	iceberg.NestedField{ID: 5, Name: "e", Type: &iceberg.StructType{FieldList: []iceberg.NestedField{
		{ID: 8, Name: "x", Type: iceberg.PrimitiveTypes.Bool, Required: true},
		{ID: 9, Name: "y", Type: &iceberg.ListType{ElementID: 10, Element: iceberg.PrimitiveTypes.Float64}},
	}}},
	iceberg.NestedField{ID: 6, Name: "f", Type: &iceberg.ListType{ElementID: 11, Element: iceberg.PrimitiveTypes.UUID}},
	iceberg.NestedField{ID: 7, Name: "g", Type: &iceberg.MapType{KeyID: 12, KeyType: iceberg.PrimitiveTypes.String, ValueID: 13, ValueType: iceberg.PrimitiveTypes.Date}},
)

// FuzzNDJSON: NDJSON inference and reading (with and without skip mode)
// never panic or leak, keep batches aligned, and fail only with the
// documented error kinds.
func FuzzNDJSON(f *testing.F) {
	f.Add([]byte(`{"a":"x","b":1,"c":1.25,"d":"2026-01-01T00:00:00Z","e":{"x":true,"y":[1.5,null]},"f":["123e4567-e89b-12d3-a456-426614174000"],"g":{"k":"2026-01-01"}}`+"\n"), uint8(0))
	f.Add([]byte("\xEF\xBB\xBF{\"a\":[1,{\"b\":null}]}\r\n\n[1]\n{\"b\":\"x\"} y\n{\"e\":{}}\n"), uint8(1))
	f.Add([]byte(`{"a":"😀\u0000","b":-0,"c":"1e5","e":{"x":"t"},"g":[]}`), uint8(2))
	f.Add([]byte("\x1f\x8b\x08\x00\x00\x00\x00\x00\x00\xff"), uint8(3))
	f.Add([]byte(`{"e":{"y":[[[[[1]]]]]},"f":[null,"x"],"g":{"a":null}}`+"\n{\"b\":99999999999999999999}\n"), uint8(4))
	f.Fuzz(func(t *testing.T, data []byte, mode uint8) {
		lim := Limits{MaxColumns: 16, MaxFieldBytes: 512, MaxInflated: 1 << 20, MaxNestedDepth: 4}
		ctx := context.Background()
		fv := int(mode%3) + 1
		if p, err := Infer(ctx, Options{Format: NDJSON, FormatVersion: fv}, data, int64(len(data)), lim); err != nil {
			checkKind(t, err)
		} else if len(p.Schema.Fields()) != len(p.Columns) || len(p.Columns) > lim.MaxColumns {
			t.Fatalf("schema %v columns %v", p.Schema, p.Columns)
		}
		mem := memory.NewCheckedAllocator(memory.NewGoAllocator())
		defer mem.AssertSize(t, 0)
		var mapping []ColumnMapping
		for _, fd := range fuzzJSONTarget.Fields() {
			mapping = append(mapping, ColumnMapping{Table: fd.Name, File: fd.Name})
		}
		opts := Options{Format: NDJSON, FormatVersion: fv, SkipBadRows: mode&4 != 0, MaxSkippedRows: int64(mode % 5)}
		rdr, err := Open(ctx, opts, Input{Reader: bytes.NewReader(data)}, fuzzJSONTarget, mapping, mem, lim, int(mode%4)+1)
		if err != nil {
			checkKind(t, err)
			return
		}
		defer rdr.Release()
		for rdr.Next() {
			rec := rdr.RecordBatch()
			if rec.NumCols() != 7 || rec.NumRows() == 0 {
				t.Fatalf("batch %d x %d", rec.NumCols(), rec.NumRows())
			}
			for _, c := range rec.Columns() {
				if int64(c.Len()) != rec.NumRows() {
					t.Fatal("column length differs from the batch")
				}
			}
		}
		if err := rdr.Err(); err != nil {
			checkKind(t, err)
		}
		if sr := rdr.(SkipReport); sr.SkippedRows() > 0 && !opts.SkipBadRows {
			t.Fatal("skipped rows without skip mode")
		}
	})
}
