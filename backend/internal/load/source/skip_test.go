package source

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/iceberg-go"
)

// drainSkip reads every batch, checking that all columns of a batch have
// its length, and returns the rows, the skip report and the error.
func drainSkip(t *testing.T, rdr array.RecordReader) ([]string, int64, []RowError, error) {
	t.Helper()
	defer rdr.Release()
	var rows []string
	for rdr.Next() {
		rec := rdr.RecordBatch()
		if rec.NumRows() == 0 {
			t.Fatal("empty batch")
		}
		for _, c := range rec.Columns() {
			if int64(c.Len()) != rec.NumRows() {
				t.Fatalf("column of %d rows in a batch of %d", c.Len(), rec.NumRows())
			}
			if v, ok := c.(interface{ ValidateFull() error }); ok && v.ValidateFull() != nil {
				t.Fatalf("invalid column: %v", v.ValidateFull())
			}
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
	sr, ok := rdr.(SkipReport)
	if !ok {
		t.Fatal("reader does not implement SkipReport")
	}
	return rows, sr.SkippedRows(), sr.SkippedSample(), rdr.Err()
}

func openSkip(t *testing.T, format Format, text string, target *iceberg.Schema, mapping []ColumnMapping, maxSkipped int64, batch int) ([]string, int64, []RowError, error) {
	t.Helper()
	mem := memory.NewCheckedAllocator(memory.NewGoAllocator())
	defer mem.AssertSize(t, 0)
	if mapping == nil {
		var names []string
		for _, f := range target.Fields() {
			names = append(names, f.Name)
		}
		mapping = DefaultMapping(target, names)
	}
	in := Input{Reader: strings.NewReader(text)}
	if format == Parquet {
		in = Input{ReaderAt: strings.NewReader(text), Size: int64(len(text))}
	}
	rdr, err := Open(context.Background(), Options{Format: format, SkipBadRows: true, MaxSkippedRows: maxSkipped},
		in, target, mapping, mem, Limits{}, batch)
	if err != nil {
		return nil, 0, nil, err
	}
	return drainSkip(t, rdr)
}

func lines(errs []RowError) string {
	var out []string
	for _, e := range errs {
		out = append(out, fmt.Sprintf("%d/%d/%s", e.Line, e.Row, e.Column))
	}
	return strings.Join(out, " ")
}

func TestSkipCSV(t *testing.T) {
	target := schemaOf(req("id", iceberg.PrimitiveTypes.Int64), opt("n", iceberg.PrimitiveTypes.Int32), opt("s", iceberg.PrimitiveTypes.String))
	text := "id,n,s\n" +
		"1,1,a\n" + // line 2 ok
		"x,2,b\n" + // 3 bad id
		",3,c\n" + // 4 required null
		"4,99999999999,d\n" + // 5 out of range
		"5,5\n" + // 6 wrong field count
		"6,6,f\n" + // 7 ok
		"7,x,y\n" + // 8 bad n
		"8,8,\"multi\nline\"\n" + // 9-10 ok
		"9,9,i\n" // 11 ok
	rows, skipped, sample, err := openSkip(t, CSV, text, target, nil, 0, 3)
	if err != nil {
		t.Fatal(err)
	}
	want := "1|1|a\n6|6|f\n8|8|multi\nline\n9|9|i"
	if strings.Join(rows, "\n") != want {
		t.Fatalf("rows\n%s", strings.Join(rows, "\n"))
	}
	if skipped != 5 || lines(sample) != "3/2/id 4/3/id 5/4/n 6/5/ 8/7/n" {
		t.Fatalf("skipped %d sample %s", skipped, lines(sample))
	}

	t.Run("limit reached", func(t *testing.T) {
		_, skipped, sample, err := openSkip(t, CSV, text, target, nil, 3, 3)
		errs := rowErrors(t, err)
		if len(errs) != 2 || !strings.Contains(errs[0].Message, "more than 3 rows had bad values") || errs[0].Line != 6 ||
			errs[1].Line != 6 || !strings.Contains(errs[1].Message, "fields") {
			t.Fatalf("errors %+v", errs)
		}
		if skipped != 3 || len(sample) != 3 {
			t.Fatalf("skipped %d sample %v", skipped, sample)
		}
	})

	t.Run("default limit", func(t *testing.T) {
		var b strings.Builder
		b.WriteString("id,n,s\n")
		for i := range DefaultMaxSkippedRows {
			fmt.Fprintf(&b, "x%d,1,a\n", i)
		}
		b.WriteString("1,1,ok\n")
		rows, skipped, sample, err := openSkip(t, CSV, b.String(), target, nil, 0, 100)
		if err != nil || len(rows) != 1 || skipped != DefaultMaxSkippedRows || len(sample) != MaxRowErrors || sample[MaxRowErrors-1].Row != MaxRowErrors {
			t.Fatalf("rows %d skipped %d sample %d err %v", len(rows), skipped, len(sample), err)
		}
		_, _, _, err = openSkip(t, CSV, b.String()+"y,1,a\n", target, nil, 0, 100)
		if errs := rowErrors(t, err); errs[1].Line != DefaultMaxSkippedRows+3 {
			t.Fatalf("errors %+v", errs)
		}
	})

	t.Run("no header, first row bad", func(t *testing.T) {
		no := false
		mem := memory.NewCheckedAllocator(memory.NewGoAllocator())
		defer mem.AssertSize(t, 0)
		rdr, err := Open(context.Background(), Options{Format: CSV, CSV: CSVOptions{Header: &no}, SkipBadRows: true},
			Input{Reader: strings.NewReader("x,1,a\n2,2,b\n")}, target,
			[]ColumnMapping{{Table: "id", File: "col_1"}, {Table: "n", File: "col_2"}, {Table: "s", File: "col_3"}}, mem, Limits{}, 0)
		if err != nil {
			t.Fatal(err)
		}
		rows, skipped, sample, err := drainSkip(t, rdr)
		if err != nil || strings.Join(rows, ";") != "2|2|b" || skipped != 1 || sample[0].Line != 1 {
			t.Fatalf("rows %v skipped %d sample %v err %v", rows, skipped, sample, err)
		}
	})

	t.Run("quoting still fails", func(t *testing.T) {
		_, _, _, err := openSkip(t, CSV, "id,n,s\n1,1,\"a\"x\n", target, nil, 0, 0)
		if errs := rowErrors(t, err); len(errs) != 1 || !strings.Contains(errs[0].Message, "closing quote") {
			t.Fatalf("errors %+v", errs)
		}
		_, _, _, err = openSkip(t, CSV, "id,n,s\n1,1,\xff\n", target, nil, 0, 0)
		if err == nil || !strings.Contains(err.Error(), "UTF-8") {
			t.Fatalf("err %v", err)
		}
	})

	t.Run("without skip mode", func(t *testing.T) {
		mem := memory.NewCheckedAllocator(memory.NewGoAllocator())
		defer mem.AssertSize(t, 0)
		rdr, err := Open(context.Background(), Options{Format: CSV}, Input{Reader: strings.NewReader(text)}, target,
			DefaultMapping(target, []string{"id", "n", "s"}), mem, Limits{}, 3)
		if err != nil {
			t.Fatal(err)
		}
		_, skipped, _, err := drainSkip(t, rdr)
		if errs := rowErrors(t, err); len(errs) != 2 || skipped != 0 { // the first batch's errors
			t.Fatalf("errors %+v skipped %d", errs, skipped)
		}
	})
}

func TestSkipNDJSON(t *testing.T) {
	target := schemaOf(req("id", iceberg.PrimitiveTypes.Int64),
		iceberg.NestedField{ID: 2, Name: "l", Type: &iceberg.ListType{ElementID: 4, Element: iceberg.PrimitiveTypes.Int32}},
		iceberg.NestedField{ID: 3, Name: "p", Type: &iceberg.StructType{FieldList: []iceberg.NestedField{{ID: 5, Name: "x", Type: iceberg.PrimitiveTypes.String, Required: true}}}})
	text := `{"id":1,"l":[1,2],"p":{"x":"a"}}` + "\n" + // 1 ok
		`{"id":2,"l":[1,"x"]}` + "\n" + // 2 bad element
		"\n" + // 3 blank
		`not json` + "\n" + // 4 bad line
		`{"id":3,"p":{}}` + "\n" + // 5 required field null
		`{"l":[3]}` + "\n" + // 6 required column null
		`[]` + "\n" + // 7 not an object
		`{"id":4,"l":[],"p":{"x":"d"}}` + "\n" + // 8 ok
		`{"id":5,"p":"s"}` + "\n" + // 9 not an object
		`{"id":6}` + "\n" // 10 ok
	rows, skipped, sample, err := openSkip(t, NDJSON, text, target, nil, 0, 2)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(rows, ";") != `1|[1,2]|{"x":"a"};4|[]|{"x":"d"};6|null|null` {
		t.Fatalf("rows %q", rows)
	}
	if skipped != 6 || lines(sample) != "2/2/l.element 4/3/ 5/4/p.x 6/5/id 7/6/ 9/8/p" {
		t.Fatalf("skipped %d sample %s", skipped, lines(sample))
	}
	_, _, _, err = openSkip(t, NDJSON, text, target, nil, 5, 2)
	if errs := rowErrors(t, err); errs[0].Line != 9 || !strings.Contains(errs[0].Message, "skip limit") || errs[1].Column != "p" {
		t.Fatalf("errors %+v", errs)
	}
	// Every row of every batch bad: no batch at all, no error.
	rows, skipped, _, err = openSkip(t, NDJSON, strings.Repeat("{\"id\":\"x\"}\n", 50), target, nil, 50, 7)
	if err != nil || len(rows) != 0 || skipped != 50 {
		t.Fatalf("rows %d skipped %d err %v", len(rows), skipped, err)
	}
}

// pqSkipFile has 10 rows: id 1..10; n out of int range in rows 3 and 7;
// l with an out-of-range element in row 5; s null in rows 2 and 9.
func pqSkipFile(t *testing.T) []byte {
	sc := arrow.NewSchema([]arrow.Field{
		{Name: "id", Type: arrow.PrimitiveTypes.Int64, Nullable: true},
		{Name: "n", Type: arrow.PrimitiveTypes.Int64, Nullable: true},
		{Name: "l", Type: arrow.ListOf(arrow.PrimitiveTypes.Int64), Nullable: true},
		{Name: "s", Type: arrow.BinaryTypes.String, Nullable: true},
	}, nil)
	b := array.NewRecordBuilder(memory.DefaultAllocator, sc)
	defer b.Release()
	for i := 1; i <= 10; i++ {
		b.Field(0).(*array.Int64Builder).Append(int64(i))
		n := int64(i)
		if i == 3 || i == 7 {
			n = math.MaxInt32 + 1
		}
		b.Field(1).(*array.Int64Builder).Append(n)
		lb := b.Field(2).(*array.ListBuilder)
		lb.Append(true)
		vb := lb.ValueBuilder().(*array.Int64Builder)
		vb.Append(int64(i))
		if i == 5 {
			vb.Append(math.MaxInt64)
		}
		if i == 2 || i == 9 {
			b.Field(3).AppendNull()
		} else {
			b.Field(3).(*array.StringBuilder).Append(fmt.Sprint("s", i))
		}
	}
	rec := b.NewRecordBatch()
	defer rec.Release()
	return writeParquet(t, rec, false)
}

func TestSkipParquet(t *testing.T) {
	data := pqSkipFile(t)
	target := schemaOf(opt("id", iceberg.PrimitiveTypes.Int64), opt("n", iceberg.PrimitiveTypes.Int32),
		iceberg.NestedField{ID: 3, Name: "l", Type: &iceberg.ListType{ElementID: 5, Element: iceberg.PrimitiveTypes.Int32}},
		req("s", iceberg.PrimitiveTypes.String))
	for _, batch := range []int{1, 3, 100} {
		t.Run(fmt.Sprint("batch ", batch), func(t *testing.T) {
			rows, skipped, sample, err := openSkip(t, Parquet, string(data), target, nil, 0, batch)
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			for _, r := range rows {
				ids = append(ids, strings.Split(r, "|")[0])
			}
			if strings.Join(ids, ",") != "1,4,6,8,10" || rows[0] != "1|1|[1]|s1" {
				t.Fatalf("rows %q", rows)
			}
			if skipped != 5 || lines(sample) != "0/2/s 0/3/n 0/5/l.element 0/7/n 0/9/s" {
				t.Fatalf("skipped %d sample %s", skipped, lines(sample))
			}
		})
	}
	_, _, _, err := openSkip(t, Parquet, string(data), target, nil, 2, 3)
	if errs := rowErrors(t, err); errs[0].Row != 5 || !strings.Contains(errs[0].Message, "more than 2 rows") || errs[1].Column != "l.element" {
		t.Fatalf("errors %+v", errs)
	}
	// Without skip mode, list element errors name the right row.
	_, err = openParquetData(t, data, target, 2, DefaultMapping(target, []string{"id", "n", "l", "s"}))
	if errs := rowErrors(t, err); lines(errs) != "0/2/s" {
		t.Fatalf("errors %s", lines(errs))
	}
	target2 := schemaOf(opt("l", &iceberg.ListType{ElementID: 2, Element: iceberg.PrimitiveTypes.Int32}))
	_, err = openParquetData(t, data, target2, 2, []ColumnMapping{{Table: "l", File: "l"}})
	if errs := rowErrors(t, err); lines(errs) != "0/5/l.element" {
		t.Fatalf("errors %s", lines(errs))
	}
}

func TestKeepRowsNested(t *testing.T) {
	mem := memory.NewCheckedAllocator(memory.NewGoAllocator())
	defer mem.AssertSize(t, 0)
	target := schemaOf(opt("u", iceberg.PrimitiveTypes.UUID),
		iceberg.NestedField{ID: 2, Name: "m", Type: &iceberg.MapType{KeyID: 4, KeyType: iceberg.PrimitiveTypes.String, ValueID: 5, ValueType: iceberg.MustDecimalTypeOf(9, 2)}},
		iceberg.NestedField{ID: 3, Name: "p", Type: &iceberg.StructType{FieldList: []iceberg.NestedField{{ID: 6, Name: "t", Type: iceberg.PrimitiveTypes.TimestampTz}}}})
	text := `{"u":"123e4567-e89b-12d3-a456-426614174000","m":{"a":1.5},"p":{"t":"2026-01-01T00:00:00Z"}}` + "\n" +
		`{"u":"bad","m":{"b":2}}` + "\n" +
		`{"m":{"c":"x"},"p":{"t":"2026-01-02T00:00:00Z"}}` + "\n" +
		`{"m":{"d":3},"p":null}` + "\n"
	rdr, err := Open(context.Background(), Options{Format: NDJSON, SkipBadRows: true}, Input{Reader: strings.NewReader(text)},
		target, DefaultMapping(target, []string{"u", "m", "p"}), mem, Limits{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	rows, skipped, _, err := drainSkip(t, rdr)
	if err != nil || skipped != 2 || len(rows) != 2 || !strings.Contains(rows[1], `"d"`) {
		t.Fatalf("rows %q skipped %d err %v", rows, skipped, err)
	}
}
