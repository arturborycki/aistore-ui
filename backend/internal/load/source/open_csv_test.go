package source

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"strconv"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/iceberg-go"
)

func TestOpenCSVAllTypes(t *testing.T) {
	target := schemaOf(
		req("id", iceberg.PrimitiveTypes.Int64),
		opt("i", iceberg.PrimitiveTypes.Int32),
		opt("ok", iceberg.PrimitiveTypes.Bool),
		opt("f", iceberg.PrimitiveTypes.Float32),
		opt("d", iceberg.PrimitiveTypes.Float64),
		opt("amount", iceberg.MustDecimalTypeOf(9, 2)),
		opt("day", iceberg.PrimitiveTypes.Date),
		opt("tm", iceberg.PrimitiveTypes.Time),
		opt("ts", iceberg.PrimitiveTypes.Timestamp),
		opt("tz", iceberg.PrimitiveTypes.TimestampTz),
		opt("u", iceberg.PrimitiveTypes.UUID),
		opt("s", iceberg.PrimitiveTypes.String),
		opt("b", iceberg.PrimitiveTypes.Binary),
		opt("fx", iceberg.MustFixedTypeOf(2)),
		opt("missing", iceberg.PrimitiveTypes.String),
	)
	text := "id,i,ok,f,d,amount,day,tm,ts,tz,u,s,b,fx,extra\r\n" +
		"1,-5,yes,1.5,NaN,12.3,2026-01-31,10:11:12.5,2026-01-31T10:00:00.1234567,2026-01-31T10:00:00+02:00,123e4567-e89b-12d3-a456-426614174000,\"a,\"\"b\"\"\",xy,ab,zzz\r\n" +
		"2,,0,,-Infinity,-0.05,,,2026-01-31,2026-01-31 10:00,,\"\",,,\r\n"
	rows, err := openCSVText(t, text, target, CSVOptions{}, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		`1|-5|true|1.5|NaN|12.3|2026-01-31|10:11:12.500000|2026-01-31T10:00:00.123456|2026-01-31T08:00:00Z|123e4567-e89b-12d3-a456-426614174000|a,"b"|eHk=|YWI=|null`,
		`2|null|false|null|-Inf|-0.05|null|null|2026-01-31T00:00:00|2026-01-31T10:00:00Z|null||null|null|null`,
	}
	if strings.Join(rows, "\n") != strings.Join(want, "\n") {
		t.Fatalf("rows\n%s\nwant\n%s", strings.Join(rows, "\n"), strings.Join(want, "\n"))
	}
}

func rowErrors(t *testing.T, err error) []RowError {
	t.Helper()
	var re *RowErrors
	if !errors.As(err, &re) {
		t.Fatalf("err %v, want *RowErrors", err)
	}
	return re.Errors
}

func TestOpenCSVRowErrors(t *testing.T) {
	target := schemaOf(req("id", iceberg.PrimitiveTypes.Int64), opt("amount", iceberg.MustDecimalTypeOf(5, 2)), opt("n", iceberg.PrimitiveTypes.Int32))
	text := "id,amount,n\n" +
		"1,1.5,1\n" +
		"2,\"12\n3.45\",2\n" + // quoted newline: next record is on line 4
		"x,999.99,3\n" + // line 4: not a number
		"4,1000.00,4\n" + // line 5: overflow
		"5,1.234,5\n" + // line 6: would need rounding
		",1,1\n" + // line 7: null in a required column
		"7,1,99999999999\n" + // line 8: out of int range
		"8,1\n" // line 9: wrong field count
	_, err := openCSVText(t, text, target, CSVOptions{}, Limits{})
	errs := rowErrors(t, err)
	want := []RowError{
		{Line: 3, Row: 2, Column: "amount", Message: `"12\n3.45" is not a decimal number`},
		{Line: 5, Row: 3, Column: "id", Message: `"x" is not a whole number`},
		{Line: 6, Row: 4, Column: "amount", Message: `"1000.00" does not fit decimal(5, 2)`},
		{Line: 7, Row: 5, Column: "amount", Message: `"1.234" has more than 2 decimal places (values are not rounded)`},
		{Line: 8, Row: 6, Column: "id", Message: "value is null but table column `id` is required"},
		{Line: 9, Row: 7, Column: "n", Message: `"99999999999" is out of range for int`},
		{Line: 10, Row: 8, Message: "the line has 2 fields; expected 3"},
	}
	if len(errs) != len(want) {
		t.Fatalf("errors %+v", errs)
	}
	for i := range want {
		if errs[i] != want[i] {
			t.Errorf("error %d: %+v, want %+v", i, errs[i], want[i])
		}
	}
}

func TestOpenCSVErrorCapAndStructure(t *testing.T) {
	target := schemaOf(opt("n", iceberg.PrimitiveTypes.Int64))
	text := "n\n" + strings.Repeat("x\n", 100)
	mem := memory.NewCheckedAllocator(memory.NewGoAllocator())
	defer mem.AssertSize(t, 0)
	rdr, err := Open(context.Background(), Options{Format: CSV}, Input{Reader: strings.NewReader(text)}, target,
		[]ColumnMapping{{Table: "n", File: "n"}}, mem, Limits{}, 1000)
	if err != nil {
		t.Fatal(err)
	}
	_, err = readAll(t, rdr)
	if errs := rowErrors(t, err); len(errs) != MaxRowErrors {
		t.Fatalf("%d errors", len(errs))
	}
	_, err = openCSVText(t, "n\n1\n\"2\n", target, CSVOptions{}, Limits{})
	if errs := rowErrors(t, err); errs[0].Line != 3 || !strings.Contains(errs[0].Message, "not closed") {
		t.Fatalf("errors %+v", errs)
	}
	_, err = openCSVText(t, "n\n1\n\"2\"x\n", target, CSVOptions{}, Limits{})
	if errs := rowErrors(t, err); errs[0].Line != 3 || !strings.Contains(errs[0].Message, "after a closing quote") {
		t.Fatalf("errors %+v", errs)
	}
}

func TestOpenCSVNullMarkers(t *testing.T) {
	target := schemaOf(opt("s", iceberg.PrimitiveTypes.String), opt("n", iceberg.PrimitiveTypes.Int64))
	// defaults: unquoted "" and \N are null; quoted "" is an empty string
	rows, err := openCSVText(t, "s,n\n,1\n\\N,\\N\n\"\",2\n", target, CSVOptions{}, Limits{})
	if err != nil || strings.Join(rows, ";") != "null|1;null|null;|2" {
		t.Fatalf("rows %q err %v", rows, err)
	}
	// no markers: "" is a string value, and an error in a long column
	rows, err = openCSVText(t, "s,n\n,1\n\\N,3\n", target, CSVOptions{NullMarkers: []string{}}, Limits{})
	if err != nil || strings.Join(rows, ";") != `|1;\N|3` {
		t.Fatalf("rows %q err %v", rows, err)
	}
	_, err = openCSVText(t, "s,n\na,\n", target, CSVOptions{NullMarkers: []string{}}, Limits{})
	if errs := rowErrors(t, err); errs[0].Column != "n" || !strings.Contains(errs[0].Message, "empty value") {
		t.Fatalf("errors %+v", errs)
	}
	// quoted empty value in a non-string column is not null either
	_, err = openCSVText(t, "s,n\na,\"\"\n", target, CSVOptions{}, Limits{})
	if errs := rowErrors(t, err); errs[0].Column != "n" {
		t.Fatalf("errors %+v", errs)
	}
}

func TestOpenCSVOptions(t *testing.T) {
	target := schemaOf(opt("col_1", iceberg.PrimitiveTypes.String), opt("col_2", iceberg.PrimitiveTypes.Date),
		opt("col_3", iceberg.PrimitiveTypes.TimestampTz))
	no := false
	csv := CSVOptions{Delimiter: "|", Quote: "'", Escape: `\`, Header: &no, TrimSpace: true, DateFormat: "02/01/2006",
		TimestampFormat: "2006-01-02 15:04:05 -0700", NullMarkers: []string{"NULL"}}
	rows, err := openCSVText(t, " 'it\\'s' | 31/01/2026 |2026-01-31 10:00:00 +0100\nNULL|NULL|NULL\n", target, csv, Limits{})
	if err != nil || strings.Join(rows, ";") != "it's|2026-01-31|2026-01-31T09:00:00Z;null|null|null" {
		t.Fatalf("rows %q err %v", rows, err)
	}
}

func TestOpenCSVBatches(t *testing.T) {
	target := schemaOf(opt("N", iceberg.PrimitiveTypes.Int64))
	text := "n\n" + strings.Repeat("1\n", 25)
	rdr, err := Open(context.Background(), Options{Format: CSV}, Input{Reader: strings.NewReader(text)}, target,
		DefaultMapping(target, []string{"n"}), memory.DefaultAllocator, Limits{}, 10)
	if err != nil {
		t.Fatal(err)
	}
	defer rdr.Release()
	var sizes []int64
	for rdr.Next() {
		sizes = append(sizes, rdr.RecordBatch().NumRows())
	}
	if rdr.Err() != nil || len(sizes) != 3 || sizes[2] != 5 {
		t.Fatalf("batches %v err %v", sizes, rdr.Err())
	}
}

func TestOpenCSVLimits(t *testing.T) {
	target := schemaOf(opt("a", iceberg.PrimitiveTypes.String))
	_, err := openCSVText(t, "a,b,c\n", target, CSVOptions{}, Limits{MaxColumns: 2})
	if !errors.Is(err, ErrLimit) {
		t.Fatalf("columns: %v", err)
	}
	_, err = openCSVText(t, "a\nshort\n"+strings.Repeat("y", 2000)+"\n", target, CSVOptions{}, Limits{MaxFieldBytes: 1000})
	if !errors.Is(err, ErrLimit) || !strings.Contains(err.Error(), "line 3") {
		t.Fatalf("field: %v", err)
	}
	_, err = openCSVText(t, "a\nok\nbad\xc3\x28\n", target, CSVOptions{}, Limits{})
	if !errors.Is(err, ErrFormat) || !strings.Contains(err.Error(), "line 3") {
		t.Fatalf("utf8: %v", err)
	}
	_, err = openCSVText(t, "a\nok\nb\x00\n", target, CSVOptions{}, Limits{})
	if !errors.Is(err, ErrFormat) || !strings.Contains(err.Error(), "NUL") {
		t.Fatalf("nul: %v", err)
	}
	if got := (Limits{MaxInflated: 1 << 50}).withDefaults().MaxInflated; got != AbsoluteMaxInflated {
		t.Fatalf("inflate cap %d", got)
	}
}

func gzipped(t *testing.T, text string) []byte {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := io.WriteString(zw, text); err != nil {
		t.Fatal(err)
	}
	zw.Close()
	return buf.Bytes()
}

func TestOpenCSVGzip(t *testing.T) {
	target := schemaOf(opt("a", iceberg.PrimitiveTypes.Int64))
	data := gzipped(t, "a\n1\n2\n")
	rdr, err := Open(context.Background(), Options{Format: CSV}, Input{Reader: bytes.NewReader(data)}, target,
		[]ColumnMapping{{Table: "a", File: "a"}}, memory.DefaultAllocator, Limits{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if rows, err := readAll(t, rdr); err != nil || len(rows) != 2 {
		t.Fatalf("rows %v err %v", rows, err)
	}

	// A gzip bomb: 64 MiB of rows from a few KB, against a 1 MiB cap.
	var buf bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	zw.Write([]byte("a\n"))
	chunk := []byte(strings.Repeat("1\n", 1<<15))
	for range (64 << 20) / len(chunk) {
		zw.Write(chunk)
	}
	zw.Close()
	if buf.Len() > 1<<20 {
		t.Fatalf("bomb is %d bytes", buf.Len())
	}
	rdr, err = Open(context.Background(), Options{Format: CSV}, Input{Reader: bytes.NewReader(buf.Bytes())}, target,
		[]ColumnMapping{{Table: "a", File: "a"}}, memory.DefaultAllocator, Limits{MaxInflated: 1 << 20}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := readAll(t, rdr); !errors.Is(err, ErrLimit) {
		t.Fatalf("bomb: %v", err)
	}

	// corrupt gzip
	bad := append([]byte(nil), data...)
	bad[len(bad)-5] ^= 0xff // checksum
	rdr, err = Open(context.Background(), Options{Format: CSV}, Input{Reader: bytes.NewReader(bad)}, target,
		[]ColumnMapping{{Table: "a", File: "a"}}, memory.DefaultAllocator, Limits{}, 0)
	if err == nil {
		_, err = readAll(t, rdr)
	}
	if !errors.Is(err, ErrFormat) {
		t.Fatalf("corrupt: %v", err)
	}
}

func TestOpenCSVMappingErrors(t *testing.T) {
	target := schemaOf(req("id", iceberg.PrimitiveTypes.Int64), opt("tags", iceberg.NewListType(3, iceberg.PrimitiveTypes.String, false)))
	for name, m := range map[string][]ColumnMapping{
		"required unmapped": {{Table: "id"}},
		"unknown file col":  {{Table: "id", File: "nope"}},
		"nested from text":  {{Table: "id", File: "id"}, {Table: "tags", File: "tags"}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Open(context.Background(), Options{Format: CSV}, Input{Reader: strings.NewReader("id,tags\n1,a\n")},
				target, m, memory.DefaultAllocator, Limits{}, 0)
			if !errors.Is(err, ErrMapping) {
				t.Fatalf("err %v", err)
			}
		})
	}
}

func BenchmarkOpenCSV(b *testing.B) {
	var sb strings.Builder
	sb.WriteString("id,name,amount,ts,d,flag\n")
	for i := range 100_000 {
		sb.WriteString(strings.Join([]string{strconv.Itoa(i), "\"customer, " + strconv.Itoa(i%5000) + "\"", strconv.Itoa(i%100000) + ".25",
			"2026-01-31T10:00:00Z", "2026-01-31", "true"}, ",") + "\n")
	}
	text := sb.String()
	target := schemaOf(opt("id", iceberg.PrimitiveTypes.Int64), opt("name", iceberg.PrimitiveTypes.String),
		opt("amount", iceberg.MustDecimalTypeOf(12, 2)), opt("ts", iceberg.PrimitiveTypes.TimestampTz),
		opt("d", iceberg.PrimitiveTypes.Date), opt("flag", iceberg.PrimitiveTypes.Bool))
	mapping := DefaultMapping(target, []string{"id", "name", "amount", "ts", "d", "flag"})
	b.SetBytes(int64(len(text)))
	for b.Loop() {
		rdr, err := Open(context.Background(), Options{Format: CSV}, Input{Reader: strings.NewReader(text)}, target, mapping, memory.DefaultAllocator, Limits{}, 0)
		if err != nil {
			b.Fatal(err)
		}
		for rdr.Next() {
		}
		if rdr.Err() != nil {
			b.Fatal(rdr.Err())
		}
		rdr.Release()
	}
}

func TestOpenCSVCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	target := schemaOf(opt("a", iceberg.PrimitiveTypes.String))
	rdr, err := Open(ctx, Options{Format: CSV}, Input{Reader: strings.NewReader("a\nx\ny\n")}, target,
		[]ColumnMapping{{Table: "a", File: "a"}}, memory.DefaultAllocator, Limits{}, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer rdr.Release()
	if !rdr.Next() {
		t.Fatal(rdr.Err())
	}
	cancel()
	if rdr.Next() || !errors.Is(rdr.Err(), context.Canceled) {
		t.Fatalf("err %v", rdr.Err())
	}
}
