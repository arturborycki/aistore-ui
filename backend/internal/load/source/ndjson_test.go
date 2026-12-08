package source

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/iceberg-go"
)

// typeStr renders a type without field ids: struct<a:long,b:list<string>>.
func typeStr(t iceberg.Type) string {
	switch t := t.(type) {
	case *iceberg.StructType:
		var parts []string
		for _, f := range t.FieldList {
			parts = append(parts, f.Name+":"+typeStr(f.Type))
		}
		return "struct<" + strings.Join(parts, ",") + ">"
	case *iceberg.ListType:
		return "list<" + typeStr(t.Element) + ">"
	case *iceberg.MapType:
		return "map<" + typeStr(t.KeyType) + "," + typeStr(t.ValueType) + ">"
	}
	return t.String()
}

func schemaStr(sc *iceberg.Schema) string {
	var parts []string
	for _, f := range sc.Fields() {
		parts = append(parts, f.Name+":"+typeStr(f.Type))
	}
	return strings.Join(parts, " ")
}

func inferJSON(t *testing.T, text string, fv int) *Preview {
	t.Helper()
	p, err := Infer(context.Background(), Options{Format: NDJSON, FormatVersion: fv}, []byte(text), int64(len(text)), Limits{})
	if err != nil {
		t.Fatalf("infer: %v", err)
	}
	return p
}

func TestInferNDJSONTypes(t *testing.T) {
	cases := []struct {
		name   string
		values []string // JSON values of column x, one per line
		v2, v3 string   // typeStr; v3 "" = same as v2
		warn   string   // substring of a warning, if any
	}{
		{"bool", []string{"true", "false"}, "boolean", "", ""},
		{"long", []string{"1", "-42", "9223372036854775807"}, "long", "", ""},
		{"beyond int64", []string{"1", "92233720368547758070"}, "decimal(38, 0)", "", ""},
		{"decimal", []string{"1.50", "-0.25", "3"}, "decimal(9, 2)", "", ""},
		{"mixed scale is double", []string{"1.5", "2.25"}, "double", "", ""},
		{"exponent is double", []string{"1e3", "2"}, "double", "", ""},
		{"date", []string{`"2026-01-31"`, `"2026-02-01"`}, "date", "", ""},
		{"timestamp", []string{`"2026-01-31T10:00:00"`, `"2026-01-31 10:00:00.5"`}, "timestamp", "", ""},
		{"timestamptz", []string{`"2026-01-31T10:00:00Z"`, `"2026-01-31T10:00:00+02:00"`}, "timestamptz", "", ""},
		{"timestamp nanos", []string{`"2026-01-31T10:00:00.123456789"`}, "timestamp", "timestamp_ns", "truncated"},
		{"timestamptz nanos", []string{`"2026-01-31T10:00:00.123456789Z"`}, "timestamptz", "timestamptz_ns", "truncated"},
		{"uuid", []string{`"123e4567-e89b-12d3-a456-426614174000"`}, "uuid", "", ""},
		{"numeric strings stay strings", []string{`"1"`, `"2"`}, "string", "", ""},
		{"bool strings stay strings", []string{`"true"`, `"no"`}, "string", "", ""},
		{"string", []string{`"a"`, `"2026-01-31"`}, "string", "", "not dates"},
		{"null only", []string{"null", "null"}, "string", "unknown", "no values"},
		{"mixed kinds", []string{"1", `"a"`}, "string", "", "different JSON types (number, string)"},
		{"mixed with object", []string{`{"a":1}`, "[1]"}, "string", "", "different JSON types (object, array)"},
		{"nulls ignored", []string{"null", "7"}, "long", "", ""},
		{"struct", []string{`{"a":1,"b":"x"}`, `{"c":true,"a":2}`}, "struct<a:long,b:string,c:boolean>", "", ""},
		{"nested struct", []string{`{"p":{"q":{"r":1.5}}}`}, "struct<p:struct<q:struct<r:decimal(9, 1)>>>", "", ""},
		{"struct null-only field", []string{`{"a":null}`}, "struct<a:string>", "", "no values"},
		{"empty object", []string{`{}`}, "string", "", "only empty objects"},
		{"list", []string{"[1,2]", "[]", "[3]"}, "list<long>", "", ""},
		{"list merged", []string{`[{"a":1}]`, `[{"b":"2026-01-01"}]`}, "list<struct<a:long,b:date>>", "", ""},
		{"list mixed elements", []string{`[1,"a"]`}, "list<string>", "", "different JSON types"},
		{"list empty only", []string{"[]"}, "list<string>", "", "no values"},
		{"list of lists", []string{"[[1],[2,3]]"}, "list<list<long>>", "", ""},
	}
	for _, tc := range cases {
		for _, fv := range []int{2, 3} {
			t.Run(fmt.Sprintf("%s v%d", tc.name, fv), func(t *testing.T) {
				var b strings.Builder
				for _, v := range tc.values {
					fmt.Fprintf(&b, "{\"id\":1,\"x\":%s}\n", v)
				}
				p := inferJSON(t, b.String(), fv)
				want := tc.v2
				if fv == 3 && tc.v3 != "" {
					want = tc.v3
				}
				if got := typeStr(p.Schema.Field(1).Type); got != want {
					t.Fatalf("x: %s, want %s (warnings %v)", got, want, p.Warnings)
				}
				if tc.warn != "" && !hasWarning(p.Warnings, tc.warn) && !(fv == 3 && tc.v3 != "" && tc.warn == "truncated") {
					t.Fatalf("no warning %q in %v", tc.warn, p.Warnings)
				}
				// Warnings about the inferred type are marked as such.
				for _, w := range p.Warnings {
					if !w.Inference {
						t.Errorf("warning not marked as inference: %+v", w)
					}
				}
				if f := p.Schema.Field(1); f.Required {
					t.Fatal("inferred columns are optional")
				}
			})
		}
	}
}

func TestInferNDJSONShape(t *testing.T) {
	text := "\xEF\xBB\xBF{\"b\":1,\"a\":\"x\"}\r\n" +
		"\n" +
		"   \n" +
		"{\"a\":\"y\",\"c\":{\"k\":[1,2]},\"\":5,\"B\":2}\n" +
		"[1,2]\n" +
		"{\"a\": tru}\n" +
		"{\"a\":null,\"b\":3,\"b\":4}\n"
	p := inferJSON(t, text, 2)
	if got := strings.Join(p.Columns, ","); got != "b,a,c" {
		t.Fatalf("columns %s", got)
	}
	if got := schemaStr(p.Schema); got != "b:long a:string c:struct<k:list<long>>" {
		t.Fatalf("schema %s", got)
	}
	// Ids: top level 1..n, then nested.
	if p.Schema.Field(2).ID != 3 || p.Schema.HighestFieldID() != 5 {
		t.Fatalf("ids: %v", p.Schema)
	}
	render := func(row []*string) string {
		var cells []string
		for _, c := range row {
			if c == nil {
				cells = append(cells, "<nil>")
			} else {
				cells = append(cells, *c)
			}
		}
		return strings.Join(cells, "|")
	}
	var rows []string
	for _, r := range p.Rows {
		rows = append(rows, render(r))
	}
	want := []string{"1|x|<nil>", `<nil>|y|{"k":[1,2]}`, "4|<nil>|<nil>"}
	if strings.Join(rows, "\n") != strings.Join(want, "\n") {
		t.Fatalf("rows\n%s", strings.Join(rows, "\n"))
	}
	for _, w := range []string{"an empty key is not loaded", "key `B` differs from key `b` only in case",
		"line 5: the line is a JSON array, not an object", "line 6: the line is not valid JSON"} {
		if !hasWarning(p.Warnings, w) {
			t.Errorf("no warning %q in %v", w, p.Warnings)
		}
	}
	if p.RowCount != -1 {
		t.Fatalf("row count %d", p.RowCount)
	}
}

func TestInferNDJSONSample(t *testing.T) {
	full := "{\"a\":1}\n{\"a\":2}\n{\"a\":\"partial"
	// A truncated sample: the cut line is dropped.
	p, err := Infer(context.Background(), Options{Format: NDJSON}, []byte(full), int64(len(full))+100, Limits{})
	if err != nil || len(p.Rows) != 2 || typeStr(p.Schema.Field(0).Type) != "long" {
		t.Fatalf("p %+v err %v", p, err)
	}
	// The whole file: an unterminated last line counts (and is bad here).
	whole := "{\"a\":1}\n{\"a\":2}"
	p, err = Infer(context.Background(), Options{Format: NDJSON}, []byte(whole), int64(len(whole)), Limits{})
	if err != nil || len(p.Rows) != 2 {
		t.Fatalf("p %+v err %v", p, err)
	}
	// gzip, truncated mid-stream.
	var b strings.Builder
	for i := range 3000 {
		fmt.Fprintf(&b, "{\"n\":%d,\"s\":\"row %d\",\"t\":\"2026-01-01T00:00:00Z\"}\n", i, i)
	}
	gz := gzipped(t, b.String())
	cut := gz[:len(gz)/2]
	p, err = Infer(context.Background(), Options{Format: NDJSON}, cut, int64(len(gz)), Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if got := schemaStr(p.Schema); got != "n:long s:string t:timestamptz" || len(p.Rows) != MaxPreviewRows {
		t.Fatalf("schema %s rows %d", got, len(p.Rows))
	}
	// The sample row cap.
	var big strings.Builder
	for i := range MaxSampleRows + 5 {
		if i < MaxSampleRows {
			big.WriteString("{\"v\":1}\n")
		} else {
			big.WriteString("{\"v\":\"text\"}\n")
		}
	}
	p = inferJSON(t, big.String(), 2)
	if typeStr(p.Schema.Field(0).Type) != "long" {
		t.Fatalf("rows past the cap were sampled: %s", p.Schema)
	}
}

func TestInferNDJSONErrors(t *testing.T) {
	deep := `{"a":` + strings.Repeat("[", 40) + strings.Repeat("]", 40) + "}\n"
	wide := "{"
	for i := range 6 {
		wide += fmt.Sprintf(`"k%d":%d,`, i, i)
	}
	wide = strings.TrimSuffix(wide, ",") + "}\n"
	cases := []struct {
		name, text string
		lim        Limits
		kind       error
		msg        string
	}{
		{"empty", "", Limits{}, ErrFormat, "no rows"},
		{"blank only", "\n  \n", Limits{}, ErrFormat, "no rows"},
		{"no objects", "[1]\n\"x\"\n", Limits{}, ErrFormat, "no JSON objects (line 1: the line is a JSON array"},
		{"no keys", "{}\n", Limits{}, ErrFormat, "no keys"},
		{"invalid UTF-8", "{\"a\":\"\xff\"}\n", Limits{}, ErrFormat, "line 1 is not valid UTF-8"},
		{"NUL", "{\"a\":1}\n{\"a\":\x00}\n", Limits{}, ErrFormat, "line 2 contains a NUL"},
		{"long line", "{\"a\":\"" + strings.Repeat("x", 100) + "\"}\n", Limits{MaxFieldBytes: 50}, ErrLimit, "line 1 is longer than 50 bytes"},
		{"too deep", deep, Limits{}, ErrLimit, "more than 32 levels"},
		{"too many keys", wide, Limits{MaxColumns: 5}, ErrLimit, "more than 5 distinct keys"},
		{"too many nested keys", `{"o":` + strings.TrimSuffix(wide, "\n") + "}\n", Limits{MaxColumns: 5}, ErrLimit, "more than 5 distinct keys in `o`"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Infer(context.Background(), Options{Format: NDJSON}, []byte(tc.text), int64(len(tc.text)), tc.lim)
			if !errors.Is(err, tc.kind) || !strings.Contains(fmt.Sprint(err), tc.msg) {
				t.Fatalf("err %v, want %v containing %q", err, tc.kind, tc.msg)
			}
		})
	}
}

// openJSON reads text with Open and renders the rows (see readAll).
func openJSON(t *testing.T, text string, target *iceberg.Schema, mapping []ColumnMapping, opts Options, lim Limits, batch int) ([]string, array.RecordReader, error) {
	t.Helper()
	mem := memory.NewCheckedAllocator(memory.NewGoAllocator())
	t.Cleanup(func() { mem.AssertSize(t, 0) })
	opts.Format = NDJSON
	if mapping == nil {
		var names []string
		for _, f := range target.Fields() {
			names = append(names, f.Name)
		}
		mapping = DefaultMapping(target, names)
	}
	rdr, err := Open(context.Background(), opts, Input{Reader: strings.NewReader(text)}, target, mapping, mem, lim, batch)
	if err != nil {
		return nil, nil, err
	}
	rdr.Retain() // keep it for SkipReport after readAll releases it
	t.Cleanup(rdr.Release)
	rows, err := readAll(t, rdr)
	return rows, rdr, err
}

func TestOpenNDJSONAllTypes(t *testing.T) {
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
		opt("missing", iceberg.PrimitiveTypes.String),
	)
	text := `{"id":1,"i":-5,"ok":true,"f":1.5,"d":1e3,"amount":12.3,"day":"2026-01-31","tm":"10:11:12.5","ts":"2026-01-31T10:00:00.1234567","tz":"2026-01-31T10:00:00+02:00","u":"123e4567-e89b-12d3-a456-426614174000","s":"a \"q\" é","b":"xy","extra":[1]}` + "\n" +
		`{"id":2,"i":null,"ok":"no","d":-0.5,"amount":"-0.05","s":{"z":1, "a":[true, null]},"ts":"2026-01-31"}` + "\n" +
		`{"id":3,"s":12.50,"ok":false}` + "\n"
	rows, _, err := openJSON(t, text, target, nil, Options{}, Limits{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		`1|-5|true|1.5|1000|12.3|2026-01-31|10:11:12.500000|2026-01-31T10:00:00.123456|2026-01-31T08:00:00Z|123e4567-e89b-12d3-a456-426614174000|a "q" é|eHk=|null`,
		`2|null|false|null|-0.5|-0.05|null|null|2026-01-31T00:00:00|null|null|{"z":1,"a":[true,null]}|null|null`,
		`3|null|false|null|null|null|null|null|null|null|null|12.50|null|null`,
	}
	if strings.Join(rows, "\n") != strings.Join(want, "\n") {
		t.Fatalf("rows\n%s\nwant\n%s", strings.Join(rows, "\n"), strings.Join(want, "\n"))
	}
}

func TestOpenNDJSONNested(t *testing.T) {
	target := schemaOf(
		opt("id", iceberg.PrimitiveTypes.Int64),
		iceberg.NestedField{ID: 2, Name: "p", Type: &iceberg.StructType{FieldList: []iceberg.NestedField{
			{ID: 5, Name: "x", Type: iceberg.PrimitiveTypes.Int64},
			{ID: 6, Name: "Name", Type: iceberg.PrimitiveTypes.String},
			{ID: 7, Name: "q", Type: &iceberg.StructType{FieldList: []iceberg.NestedField{{ID: 8, Name: "d", Type: iceberg.PrimitiveTypes.Date}}}},
		}}},
		iceberg.NestedField{ID: 3, Name: "tags", Type: &iceberg.ListType{ElementID: 9, Element: iceberg.PrimitiveTypes.String}},
		iceberg.NestedField{ID: 4, Name: "m", Type: &iceberg.MapType{KeyID: 10, KeyType: iceberg.PrimitiveTypes.String, ValueID: 11, ValueType: iceberg.PrimitiveTypes.Int32}},
	)
	text := `{"id":1,"p":{"x":5,"name":"n","q":{"d":"2026-01-02"},"extra":1},"tags":["a",null,"c"],"m":{"k":1,"j":2}}` + "\n" +
		`{"id":2,"p":null,"tags":[],"m":{}}` + "\n" +
		`{"id":3,"p":{},"tags":[1,{"o":true}]}` + "\n"
	rows, _, err := openJSON(t, text, target, nil, Options{}, Limits{}, 2)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		`1|{"Name":"n","q":{"d":"2026-01-02"},"x":5}|["a",null,"c"]|[{"key":"k","value":1},{"key":"j","value":2}]`,
		`2|null|[]|[]`,
		`3|{"Name":null,"q":null,"x":null}|["1","{\"o\":true}"]|null`,
	}
	if strings.Join(rows, "\n") != strings.Join(want, "\n") {
		t.Fatalf("rows\n%s\nwant\n%s", strings.Join(rows, "\n"), strings.Join(want, "\n"))
	}
}

func TestOpenNDJSONRowErrors(t *testing.T) {
	target := schemaOf(
		req("id", iceberg.PrimitiveTypes.Int64),
		iceberg.NestedField{ID: 2, Name: "p", Type: &iceberg.StructType{FieldList: []iceberg.NestedField{
			{ID: 4, Name: "x", Type: iceberg.PrimitiveTypes.Int32, Required: true},
		}}},
		iceberg.NestedField{ID: 3, Name: "l", Type: &iceberg.ListType{ElementID: 5, Element: iceberg.PrimitiveTypes.Date}},
	)
	text := `{"id":1,"p":{"x":1},"l":["2026-01-01"]}` + "\n" + // line 1 ok
		"\n" + // line 2 blank
		`{"id":"x"}` + "\n" + // 3: not a number
		`{"id":2,"p":{"x":99999999999}}` + "\n" + // 4: out of int range
		`{"id":3,"p":{}}` + "\n" + // 5: required field null
		`{"id":4,"l":["2026-01-01","nope"]}` + "\n" + // 6: bad element
		`{"id":5,"p":[1]}` + "\n" + // 7: array, not object
		`{"id":6} trailing` + "\n" + // 8: trailing text
		`{"id":7}{"id":8}` + "\n" + // 9: two values
		`[1]` + "\n" + // 10: not an object
		`{"p":null}` + "\n" + // 11: required column missing
		`{"id":1.5}` + "\n" // 12: not whole
	_, _, err := openJSON(t, text, target, nil, Options{}, Limits{}, 100)
	errs := rowErrors(t, err)
	type short struct {
		Line, Row int64
		Column    string
		Msg       string
	}
	want := []short{
		{3, 2, "id", `"x" is not a whole number`},
		{4, 3, "p.x", `"99999999999" is out of range for int`},
		{5, 4, "p.x", "required field is null"},
		{6, 5, "l.element", `"nope" is not a date`},
		{7, 6, "p", "is a JSON array, not an object"},
		{8, 7, "", "the line is not valid JSON: invalid character 't' after top-level value"},
		{9, 8, "", "the line is not valid JSON: invalid character '{' after top-level value"},
		{10, 9, "", "the line is a JSON array, not an object"},
		{11, 10, "id", "value is null but table column `id` is required"},
		{12, 11, "id", `"1.5" is not a whole number`},
	}
	if len(errs) != len(want) {
		t.Fatalf("errors %+v", errs)
	}
	for i, w := range want {
		e := errs[i]
		if e.Line != w.Line || e.Row != w.Row || e.Column != w.Column || !strings.HasPrefix(e.Message, w.Msg) {
			t.Errorf("error %d: %+v, want %+v", i, e, w)
		}
	}
}

func TestOpenNDJSONFailures(t *testing.T) {
	target := schemaOf(opt("a", iceberg.PrimitiveTypes.String))
	cases := []struct {
		name, text string
		lim        Limits
		kind       error
		msg        string
	}{
		{"invalid UTF-8", "{\"a\":\"x\"}\n{\"a\":\"\xff\"}\n", Limits{}, ErrFormat, "line 2 is not valid UTF-8"},
		{"NUL", "{\"a\":\"x\"}\n\x00\n", Limits{}, ErrFormat, "line 2 contains a NUL"},
		{"long line", "{\"a\":\"x\"}\n{\"a\":\"" + strings.Repeat("y", 80) + "\"}\n", Limits{MaxFieldBytes: 40}, ErrLimit, "line 2 is longer than 40 bytes"},
		{"too deep", "{\"a\":[[[[1]]]]}\n", Limits{MaxNestedDepth: 3}, ErrLimit, "line 1 nests values more than 3 levels deep"},
		{"gzip bomb", string(gzipped(t, strings.Repeat("{\"a\":\"xxxxxxxxxx\"}\n", 1000))), Limits{MaxInflated: 1000}, ErrLimit, "decompresses to more than"},
	}
	for _, tc := range cases {
		for _, skip := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s skip=%v", tc.name, skip), func(t *testing.T) {
				_, _, err := openJSON(t, tc.text, target, nil, Options{SkipBadRows: skip}, tc.lim, 1)
				if !errors.Is(err, tc.kind) || !strings.Contains(fmt.Sprint(err), tc.msg) {
					t.Fatalf("err %v, want %v containing %q", err, tc.kind, tc.msg)
				}
			})
		}
	}
	// The mapping is still checked.
	_, _, err := openJSON(t, "{}\n", schemaOf(req("a", iceberg.PrimitiveTypes.String)), []ColumnMapping{{Table: "a"}}, Options{}, Limits{}, 0)
	if !errors.Is(err, ErrMapping) {
		t.Fatalf("err %v", err)
	}
	_, _, err = openJSON(t, "{}\n", schemaOf(opt("a", iceberg.PrimitiveTypes.Unknown)), []ColumnMapping{{Table: "a", File: "a"}}, Options{}, Limits{}, 0)
	if !errors.Is(err, ErrMapping) {
		t.Fatalf("unknown target: err %v", err)
	}
}

func TestOpenNDJSONGzipAndBatches(t *testing.T) {
	var b strings.Builder
	for i := range 1000 {
		fmt.Fprintf(&b, "{\"n\":%d,\"s\":{\"v\":\"%d\"}}\r\n", i, i)
		if i%100 == 0 {
			b.WriteString("\n")
		}
	}
	target := schemaOf(opt("n", iceberg.PrimitiveTypes.Int64),
		iceberg.NestedField{ID: 2, Name: "s", Type: &iceberg.StructType{FieldList: []iceberg.NestedField{{ID: 3, Name: "v", Type: iceberg.PrimitiveTypes.Int64}}}})
	mem := memory.NewCheckedAllocator(memory.NewGoAllocator())
	defer mem.AssertSize(t, 0)
	rdr, err := Open(context.Background(), Options{Format: NDJSON}, Input{Reader: bytes.NewReader(gzipped(t, b.String()))},
		target, DefaultMapping(target, []string{"n", "s"}), mem, Limits{}, 64)
	if err != nil {
		t.Fatal(err)
	}
	defer rdr.Release()
	total, batches := 0, 0
	for rdr.Next() {
		rec := rdr.RecordBatch()
		if rec.NumRows() > 64 {
			t.Fatalf("batch of %d rows", rec.NumRows())
		}
		total += int(rec.NumRows())
		batches++
	}
	if rdr.Err() != nil || total != 1000 || batches != 16 {
		t.Fatalf("err %v rows %d batches %d", rdr.Err(), total, batches)
	}
}

func TestOpenNDJSONCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	target := schemaOf(opt("a", iceberg.PrimitiveTypes.Int64))
	text := strings.Repeat("{\"a\":1}\n", 100)
	rdr, err := Open(ctx, Options{Format: NDJSON}, Input{Reader: strings.NewReader(text)}, target,
		[]ColumnMapping{{Table: "a", File: "a"}}, memory.DefaultAllocator, Limits{}, 10)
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

func TestNDJSONMapping(t *testing.T) {
	text := `{"id":1,"Tags":["a"],"o":{"x":1}}` + "\n"
	p := inferJSON(t, text, 2)
	target := schemaOf(opt("id", iceberg.PrimitiveTypes.Int64),
		iceberg.NestedField{ID: 2, Name: "tags", Type: &iceberg.ListType{ElementID: 4, Element: iceberg.PrimitiveTypes.String}},
		iceberg.NestedField{ID: 3, Name: "o", Type: &iceberg.StructType{FieldList: []iceberg.NestedField{{ID: 5, Name: "x", Type: iceberg.PrimitiveTypes.Float64}}}})
	m := DefaultMapping(target, p.Columns)
	if m[1].File != "Tags" {
		t.Fatalf("mapping %+v", m)
	}
	if ws := CheckMapping(target, p.Schema, m, 2); blocking(ws) != nil {
		t.Fatalf("problems %v", ws)
	}
	rows, _, err := openJSON(t, text, target, m, Options{}, Limits{}, 0)
	if err != nil || rows[0] != `1|["a"]|{"x":1}` {
		t.Fatalf("rows %v err %v", rows, err)
	}
	// A list into a long column is blocked.
	bad := schemaOf(opt("Tags", iceberg.PrimitiveTypes.Int64))
	if blocking(CheckMapping(bad, p.Schema, DefaultMapping(bad, p.Columns), 2)) == nil {
		t.Fatal("list into long should block")
	}
	// A struct or list into a string column: JSON text, for NDJSON only.
	asText := schemaOf(opt("Tags", iceberg.PrimitiveTypes.String), opt("o", iceberg.PrimitiveTypes.String))
	m = DefaultMapping(asText, p.Columns)
	if blocking(CheckMapping(asText, p.Schema, m, 2)) == nil {
		t.Fatal("CheckMapping: nested into string should block")
	}
	ws := CheckMappingFormat(NDJSON, asText, p.Schema, m, 2)
	if blocking(ws) != nil || !hasWarning(ws, "loaded as JSON text") {
		t.Fatalf("CheckMappingFormat: %v", ws)
	}
	if blocking(CheckMappingFormat(Parquet, asText, p.Schema, m, 2)) == nil {
		t.Fatal("CheckMappingFormat(Parquet): nested into string should block")
	}
	rows, _, err = openJSON(t, text, asText, m, Options{}, Limits{}, 0)
	if err != nil || rows[0] != `["a"]|{"x":1}` {
		t.Fatalf("rows %v err %v", rows, err)
	}
}

func BenchmarkOpenNDJSON(b *testing.B) {
	var sb strings.Builder
	for i := range 100_000 {
		fmt.Fprintf(&sb, `{"id":%d,"name":"customer, %d","amount":%d.25,"ts":"2026-01-31T10:00:00Z","d":"2026-01-31","flag":true}`+"\n", i, i%5000, i%100000)
	}
	text := sb.String()
	target := schemaOf(opt("id", iceberg.PrimitiveTypes.Int64), opt("name", iceberg.PrimitiveTypes.String),
		opt("amount", iceberg.MustDecimalTypeOf(12, 2)), opt("ts", iceberg.PrimitiveTypes.TimestampTz),
		opt("d", iceberg.PrimitiveTypes.Date), opt("flag", iceberg.PrimitiveTypes.Bool))
	mapping := DefaultMapping(target, []string{"id", "name", "amount", "ts", "d", "flag"})
	b.SetBytes(int64(len(text)))
	for b.Loop() {
		rdr, err := Open(context.Background(), Options{Format: NDJSON}, Input{Reader: strings.NewReader(text)}, target, mapping, memory.DefaultAllocator, Limits{}, 0)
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
