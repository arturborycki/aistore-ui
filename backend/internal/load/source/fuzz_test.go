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
		rdr, err := Open(ctx, Options{Format: CSV, CSV: csv}, Input{Reader: bytes.NewReader(data)}, fuzzTarget, mapping, mem, lim, 3)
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
