package source

import (
	"bytes"
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/arrow-go/v18/parquet"
	"github.com/apache/arrow-go/v18/parquet/pqarrow"
	"github.com/apache/iceberg-go"
	icebergio "github.com/apache/iceberg-go/io"
	"github.com/apache/iceberg-go/table"
)

func schemaOf(fields ...iceberg.NestedField) *iceberg.Schema {
	for i := range fields {
		if fields[i].ID == 0 {
			fields[i].ID = i + 1
		}
	}
	return iceberg.NewSchema(0, fields...)
}

func opt(name string, t iceberg.Type) iceberg.NestedField {
	return iceberg.NestedField{Name: name, Type: t}
}

func req(name string, t iceberg.Type) iceberg.NestedField {
	return iceberg.NestedField{Name: name, Type: t, Required: true}
}

// readAll drains a reader and renders every value with ValueStr ("null"
// for nulls), one row per line, columns joined with "|".
func readAll(t *testing.T, rdr array.RecordReader) ([]string, error) {
	t.Helper()
	defer rdr.Release()
	var rows []string
	for rdr.Next() {
		rec := rdr.RecordBatch()
		if !rec.Schema().Equal(rdr.Schema()) {
			t.Fatalf("batch schema %v differs from reader schema %v", rec.Schema(), rdr.Schema())
		}
		for i := range int(rec.NumRows()) {
			var cells []string
			for _, c := range rec.Columns() {
				if c.IsNull(i) {
					cells = append(cells, "null")
				} else {
					cells = append(cells, c.ValueStr(i))
				}
			}
			rows = append(rows, strings.Join(cells, "|"))
		}
	}
	return rows, rdr.Err()
}

func openCSVText(t *testing.T, text string, target *iceberg.Schema, csv CSVOptions, lim Limits) ([]string, error) {
	t.Helper()
	mem := memory.NewCheckedAllocator(memory.NewGoAllocator())
	defer mem.AssertSize(t, 0)
	rdr, err := Open(context.Background(), Options{Format: CSV, CSV: csv, FormatVersion: 2},
		Input{Reader: strings.NewReader(text)}, target, DefaultMapping(target, csvHeader(text, csv)), mem, lim, 1000)
	if err != nil {
		return nil, err
	}
	return readAll(t, rdr)
}

func csvHeader(text string, csv CSVOptions) []string {
	cfg, _ := csv.config()
	line, _, _ := strings.Cut(strings.TrimPrefix(text, "\xEF\xBB\xBF"), "\n")
	cells := strings.Split(strings.TrimSuffix(line, "\r"), string(cfg.delim))
	if !cfg.header {
		for i := range cells {
			cells[i] = "col_" + strconv.Itoa(i+1)
		}
	}
	return cells
}

// writeParquet writes one record batch as a Parquet file.
func writeParquet(t testing.TB, rec arrow.RecordBatch, int96 bool) []byte {
	t.Helper()
	tbl := array.NewTableFromRecords(rec.Schema(), []arrow.RecordBatch{rec})
	defer tbl.Release()
	var buf bytes.Buffer
	props := parquet.NewWriterProperties(parquet.WithVersion(parquet.V2_LATEST))
	aprops := pqarrow.NewArrowWriterProperties(pqarrow.WithDeprecatedInt96Timestamps(int96))
	if err := pqarrow.WriteTable(tbl, &buf, 1024, props, aprops); err != nil {
		t.Fatalf("write parquet: %v", err)
	}
	return buf.Bytes()
}

// buildRecord makes a one-column batch from values appended by fill.
func buildRecord(name string, dt arrow.DataType, fill func(b array.Builder)) arrow.RecordBatch {
	sc := arrow.NewSchema([]arrow.Field{{Name: name, Type: dt, Nullable: true}}, nil)
	b := array.NewRecordBuilder(memory.DefaultAllocator, sc)
	defer b.Release()
	fill(b.Field(0))
	return b.NewRecordBatch()
}

func footerOf(data []byte) []byte {
	n := int(data[len(data)-8]) | int(data[len(data)-7])<<8 | int(data[len(data)-6])<<16 | int(data[len(data)-5])<<24
	return bytes.Clone(data[len(data)-8-n:])
}

// appendToTable creates a local table with schema sc and format version fv,
// appends the batches of open(tableSchema) with iceberg-go (its Arrow schema
// compatibility check included) and reads the rows back.
func appendToTable(t *testing.T, sc *iceberg.Schema, fv int, open func(*iceberg.Schema) (array.RecordReader, error)) arrow.Table {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	meta, err := table.NewMetadata(sc, iceberg.UnpartitionedSpec, table.UnsortedSortOrder, "file://"+dir,
		iceberg.Properties{table.PropertyFormatVersion: strconv.Itoa(fv)})
	if err != nil {
		t.Fatal(err)
	}
	fs := func(context.Context) (icebergio.IO, error) { return icebergio.LocalFS{}, nil }
	tbl := table.New(table.Identifier{"ns", "t"}, meta, dir+"/metadata/v1.metadata.json", fs, nil)
	rdr, err := open(tbl.Schema())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer rdr.Release()
	txn := tbl.NewTransaction()
	if err := txn.Append(ctx, rdr, iceberg.Properties{"aistor-ui.load-id": "test"}); err != nil {
		t.Fatalf("append: %v", err)
	}
	if rdr.Err() != nil {
		t.Fatalf("reader: %v", rdr.Err())
	}
	staged, err := txn.StagedTable()
	if err != nil {
		t.Fatal(err)
	}
	back := table.New(table.Identifier{"ns", "t"}, staged.Metadata(), "", fs, nil)
	out, err := back.Scan().ToArrowTable(ctx)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	t.Cleanup(out.Release)
	return out
}
