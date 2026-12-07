package source

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/apache/iceberg-go"
)

func inferCSVText(t *testing.T, text string, fv int, csv CSVOptions) *Preview {
	t.Helper()
	p, err := Infer(context.Background(), Options{Format: CSV, CSV: csv, FormatVersion: fv}, []byte(text), int64(len(text)), Limits{})
	if err != nil {
		t.Fatalf("Infer: %v", err)
	}
	return p
}

func hasWarning(ws []Warning, sub string) bool {
	for _, w := range ws {
		if strings.Contains(w.Message, sub) {
			return true
		}
	}
	return false
}

// Every row of the §4.1 inference table, in order.
func TestInferCSVTypes(t *testing.T) {
	cases := []struct {
		name   string
		values []string
		fv     int
		want   iceberg.Type
		warn   string
	}{
		{"all null v2", []string{"", `\N`, ""}, 2, iceberg.PrimitiveTypes.String, "no values in the sample; typed as string"},
		{"all null v3", []string{"", `\N`}, 3, iceberg.PrimitiveTypes.Unknown, "typed as unknown"},
		{"booleans", []string{"true", "FALSE", "t", "F", "yes", "No"}, 2, iceberg.PrimitiveTypes.Bool, ""},
		{"integers", []string{"1", "-20", "+300", "9223372036854775807"}, 2, iceberg.PrimitiveTypes.Int64, ""},
		{"decimal p9", []string{"1.25", "-300.10", "7"}, 2, iceberg.MustDecimalTypeOf(9, 2), ""},
		{"decimal p18", []string{"1234567890123.45"}, 2, iceberg.MustDecimalTypeOf(18, 2), ""},
		{"decimal p38", []string{"12345678901234567890.123"}, 2, iceberg.MustDecimalTypeOf(38, 3), ""},
		{"integer beyond int64", []string{"99999999999999999999"}, 2, iceberg.MustDecimalTypeOf(38, 0), ""},
		{"mixed scale is double", []string{"1.5", "2.25"}, 2, iceberg.PrimitiveTypes.Float64, ""},
		{"too many digits is double", []string{"1234567890123456789012345678901234567.12"}, 2, iceberg.PrimitiveTypes.Float64, ""},
		{"exponent, NaN, Infinity", []string{"1e10", "NaN", "Infinity", "-Infinity", "2"}, 2, iceberg.PrimitiveTypes.Float64, ""},
		{"dates", []string{"2026-01-31", "2024-02-29"}, 2, iceberg.PrimitiveTypes.Date, ""},
		{"bad date is string", []string{"2023-02-29"}, 2, iceberg.PrimitiveTypes.String, ""},
		{"timestamps", []string{"2026-01-31T10:00:00", "2026-01-31 10:00:00.123456", "2026-02-01T00:00"}, 2, iceberg.PrimitiveTypes.Timestamp, ""},
		{"timestamps ns v3", []string{"2026-01-31T10:00:00.123456789"}, 3, iceberg.PrimitiveTypes.TimestampNs, ""},
		{"timestamps ns v2", []string{"2026-01-31T10:00:00.123456789"}, 2, iceberg.PrimitiveTypes.Timestamp, "truncated"},
		{"timestamptz", []string{"2026-01-31T10:00:00Z", "2026-01-31T10:00:00+02:00", "2026-01-31T10:00:00.5-0130"}, 2, iceberg.PrimitiveTypes.TimestampTz, ""},
		{"timestamptz ns v3", []string{"2026-01-31T10:00:00.1234567Z"}, 3, iceberg.PrimitiveTypes.TimestampTzNs, ""},
		{"mixed zones", []string{"2026-01-31T10:00:00Z", "2026-01-31T10:00:00"}, 2, iceberg.PrimitiveTypes.String, "some timestamps have a time zone"},
		{"uuids", []string{"123e4567-e89b-12d3-a456-426614174000", "123E4567-E89B-12D3-A456-426614174000"}, 2, iceberg.PrimitiveTypes.UUID, ""},
		{"other", []string{"hello", "world"}, 2, iceberg.PrimitiveTypes.String, ""},
		{"mostly numbers", []string{"1", "2", "3", "x"}, 2, iceberg.PrimitiveTypes.String, "1 of 4 sampled values are not numbers; typed as string"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			text := "col\n" + strings.Join(tc.values, "\n") + "\n"
			if tc.values[0] == "" {
				// a lone empty field is a blank line, which is skipped
				text = "col,other\n" + strings.Join(tc.values, ",x\n") + ",x\n"
			}
			p := inferCSVText(t, text, tc.fv, CSVOptions{})
			got := p.Schema.Field(0).Type
			if !got.Equals(tc.want) {
				t.Fatalf("type %s, want %s (warnings %v)", got, tc.want, p.Warnings)
			}
			if tc.warn != "" && !hasWarning(p.Warnings, tc.warn) {
				t.Fatalf("warnings %v, want %q", p.Warnings, tc.warn)
			}
			if tc.warn == "" && hasWarning(p.Warnings, "column `col`") {
				t.Fatalf("unexpected warnings %v", p.Warnings)
			}
		})
	}
}

func TestInferCSVShape(t *testing.T) {
	text := "\xEF\xBB\xBFid,Name,id,\r\n1,\"Smith, \"\"Jo\"\"\",x,\r\n2,\"multi\r\nline\",y,z\r\n3,\\N,,\r\n"
	p := inferCSVText(t, text, 2, CSVOptions{})
	if got := strings.Join(p.Columns, "|"); got != "id|Name|id_2|col_4" {
		t.Fatalf("columns %q", got)
	}
	if p.RowCount != -1 || len(p.Rows) != 3 {
		t.Fatalf("rowCount %d rows %d", p.RowCount, len(p.Rows))
	}
	if *p.Rows[0][1] != `Smith, "Jo"` || *p.Rows[1][1] != "multi\r\nline" || p.Rows[2][1] != nil {
		t.Fatalf("rows %q %q %v", *p.Rows[0][1], *p.Rows[1][1], p.Rows[2][1])
	}
	for i, f := range p.Schema.Fields() {
		if f.ID != i+1 || f.Required {
			t.Fatalf("field %v", f)
		}
	}
	if !hasWarning(p.Warnings, "appears more than once") || !hasWarning(p.Warnings, "has no name") {
		t.Fatalf("warnings %v", p.Warnings)
	}
}

func TestInferCSVNoHeaderAndOptions(t *testing.T) {
	no := false
	p := inferCSVText(t, "1;a\n2;b\n", 2, CSVOptions{Delimiter: ";", Header: &no})
	if strings.Join(p.Columns, ",") != "col_1,col_2" || len(p.Rows) != 2 {
		t.Fatalf("columns %v rows %d", p.Columns, len(p.Rows))
	}
	if !p.Schema.Field(0).Type.Equals(iceberg.PrimitiveTypes.Int64) {
		t.Fatalf("type %s", p.Schema.Field(0).Type)
	}
	// custom formats
	p = inferCSVText(t, "d|ts\n31/01/2026|31.01.2026 10:00\n", 2, CSVOptions{Delimiter: "|", DateFormat: "02/01/2006", TimestampFormat: "02.01.2006 15:04"})
	if !p.Schema.Field(0).Type.Equals(iceberg.PrimitiveTypes.Date) || !p.Schema.Field(1).Type.Equals(iceberg.PrimitiveTypes.Timestamp) {
		t.Fatalf("types %v", p.Schema)
	}
	// trim, tab, single quote
	p = inferCSVText(t, "a\tb\n  1 \t 'x'\n", 2, CSVOptions{Delimiter: "\t", Quote: "'", TrimSpace: true})
	if !p.Schema.Field(0).Type.Equals(iceberg.PrimitiveTypes.Int64) || *p.Rows[0][1] != "x" {
		t.Fatalf("schema %v rows %q", p.Schema, *p.Rows[0][1])
	}
}

func TestInferCSVNullMarkers(t *testing.T) {
	// nil: defaults ("" and \N); [] : none, so "" is an empty string.
	p := inferCSVText(t, "a,b\n,1\n\\N,2\n", 2, CSVOptions{})
	if p.Rows[0][0] != nil || p.Rows[1][0] != nil {
		t.Fatal("default null markers not applied")
	}
	p = inferCSVText(t, "a,b\n,1\n\\N,2\n", 2, CSVOptions{NullMarkers: []string{}})
	if p.Rows[0][0] == nil || *p.Rows[0][0] != "" || *p.Rows[1][0] != `\N` {
		t.Fatal("empty null marker list should keep values")
	}
	p = inferCSVText(t, "a,b\nNA,1\n\"NA\",2\n", 2, CSVOptions{NullMarkers: []string{"NA"}})
	if p.Rows[0][0] != nil || p.Rows[1][0] == nil {
		t.Fatal("quoted values are never null")
	}
}

func TestInferCSVPartialLastLine(t *testing.T) {
	full := "id,name\n1,a\n2,\"b\nc\"\n3,d\n"
	cut := full[:len(full)-4] // "...\n3," cut mid-line
	p, err := Infer(context.Background(), Options{Format: CSV}, []byte(cut), int64(len(full)), Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Rows) != 2 {
		t.Fatalf("rows %d, want the partial last line dropped", len(p.Rows))
	}
	// cut inside a quoted field: dropped, no warning
	cut = full[:strings.Index(full, "c\"")]
	p, err = Infer(context.Background(), Options{Format: CSV}, []byte(cut), int64(len(full)), Limits{})
	if err != nil || len(p.Rows) != 1 || len(p.Warnings) != 0 {
		t.Fatalf("rows %v warnings %v err %v", p.Rows, p.Warnings, err)
	}
	// the whole file without a final newline keeps its last line
	whole := "id\n1\n2"
	p = inferCSVText(t, whole, 2, CSVOptions{})
	if len(p.Rows) != 2 {
		t.Fatalf("rows %d", len(p.Rows))
	}
}

func TestInferCSVGzipSample(t *testing.T) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	zw.Write([]byte("id,v\n"))
	for i := range 5000 {
		zw.Write([]byte(strings.Repeat("x", i%7) + "1,2.50\n"))
	}
	zw.Close()
	all := buf.Bytes()
	sample := all[:len(all)/2] // a truncated gzip stream
	p, err := Infer(context.Background(), Options{Format: CSV}, sample, int64(len(all)), Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Rows) != MaxPreviewRows || !p.Schema.Field(1).Type.Equals(iceberg.MustDecimalTypeOf(9, 2)) {
		t.Fatalf("rows %d schema %v", len(p.Rows), p.Schema)
	}
}

func TestInferCSVErrors(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		text string
		lim  Limits
		want error
		sub  string
	}{
		"invalid utf8":  {"a\nok\n\"x\ny\xff\"\n", Limits{}, ErrFormat, "line 4"},
		"nul":           {"a\nb\x00c\n", Limits{}, ErrFormat, "NUL"},
		"too many cols": {"a,b,c,d\n", Limits{MaxColumns: 3}, ErrLimit, "more than 3 columns"},
		"field too big": {"a\n" + strings.Repeat("x", 100) + "\n", Limits{MaxFieldBytes: 10}, ErrLimit, "larger than 10 bytes"},
		"empty":         {"", Limits{}, ErrFormat, "no rows"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Infer(ctx, Options{Format: CSV}, []byte(tc.text), int64(len(tc.text)), tc.lim)
			if !errors.Is(err, tc.want) || !strings.Contains(err.Error(), tc.sub) {
				t.Fatalf("err %v, want %v containing %q", err, tc.want, tc.sub)
			}
		})
	}
	// a quote error in the middle: preview still works, with a warning
	p := inferCSVText(t, "a,b\n1,2\n\"x\"y,3\n4,5\n", 2, CSVOptions{})
	if len(p.Rows) != 1 || !hasWarning(p.Warnings, "line 3") {
		t.Fatalf("rows %d warnings %v", len(p.Rows), p.Warnings)
	}
	// rows with the wrong field count are reported
	p = inferCSVText(t, "a,b\n1,2\n1,2,3\n", 2, CSVOptions{})
	if !hasWarning(p.Warnings, "line 3 has 3 fields, expected 2") {
		t.Fatalf("warnings %v", p.Warnings)
	}
	if _, err := Infer(ctx, Options{Format: CSV, CSV: CSVOptions{Delimiter: "x"}}, []byte("a"), 1, Limits{}); !errors.Is(err, ErrFormat) {
		t.Fatalf("bad delimiter: %v", err)
	}
}

func TestInferCSVSampleRowCap(t *testing.T) {
	var b strings.Builder
	b.WriteString("v\n")
	for range MaxSampleRows {
		b.WriteString("1\n")
	}
	b.WriteString("oops\n") // row 10 001: beyond the sample
	p := inferCSVText(t, b.String(), 2, CSVOptions{})
	if !p.Schema.Field(0).Type.Equals(iceberg.PrimitiveTypes.Int64) {
		t.Fatalf("type %s", p.Schema.Field(0).Type)
	}
}
