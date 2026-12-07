package source

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/decimal128"
	"github.com/apache/arrow-go/v18/arrow/extensions"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/iceberg-go"
)

// richRecord has one column per Parquet logical type of §4.2.
func richRecord(t testing.TB) arrow.RecordBatch {
	t.Helper()
	sc := arrow.NewSchema([]arrow.Field{
		{Name: "b", Type: arrow.FixedWidthTypes.Boolean, Nullable: true},
		{Name: "i8", Type: arrow.PrimitiveTypes.Int8, Nullable: true},
		{Name: "i32", Type: arrow.PrimitiveTypes.Int32, Nullable: true},
		{Name: "u32", Type: arrow.PrimitiveTypes.Uint32, Nullable: true},
		{Name: "i64", Type: arrow.PrimitiveTypes.Int64, Nullable: true},
		{Name: "f32", Type: arrow.PrimitiveTypes.Float32, Nullable: true},
		{Name: "f64", Type: arrow.PrimitiveTypes.Float64, Nullable: true},
		{Name: "dec", Type: &arrow.Decimal128Type{Precision: 12, Scale: 3}, Nullable: true},
		{Name: "s", Type: arrow.BinaryTypes.String, Nullable: true},
		{Name: "bin", Type: arrow.BinaryTypes.Binary, Nullable: true},
		{Name: "fix", Type: &arrow.FixedSizeBinaryType{ByteWidth: 3}, Nullable: true},
		{Name: "u", Type: extensions.NewUUIDType(), Nullable: true},
		{Name: "d", Type: arrow.FixedWidthTypes.Date32, Nullable: true},
		{Name: "tm", Type: arrow.FixedWidthTypes.Time64us, Nullable: true},
		{Name: "ts_us", Type: &arrow.TimestampType{Unit: arrow.Microsecond}, Nullable: true},
		{Name: "tstz_ms", Type: &arrow.TimestampType{Unit: arrow.Millisecond, TimeZone: "UTC"}, Nullable: true},
		{Name: "ts_ns", Type: &arrow.TimestampType{Unit: arrow.Nanosecond}, Nullable: true},
		{Name: "tstz_ns", Type: &arrow.TimestampType{Unit: arrow.Nanosecond, TimeZone: "UTC"}, Nullable: true},
		{Name: "lst", Type: arrow.ListOf(arrow.PrimitiveTypes.Int32), Nullable: true},
		{Name: "m", Type: arrow.MapOf(arrow.BinaryTypes.String, arrow.PrimitiveTypes.Int64), Nullable: true},
		{Name: "st", Type: arrow.StructOf(arrow.Field{Name: "x", Type: arrow.PrimitiveTypes.Int32, Nullable: true},
			arrow.Field{Name: "y", Type: arrow.ListOf(arrow.BinaryTypes.String), Nullable: true}), Nullable: true},
	}, nil)
	b := array.NewRecordBuilder(memory.DefaultAllocator, sc)
	defer b.Release()
	for row := range 3 {
		if row == 2 {
			for _, f := range b.Fields() {
				f.AppendNull()
			}
			continue
		}
		b.Field(0).(*array.BooleanBuilder).Append(row == 0)
		b.Field(1).(*array.Int8Builder).Append(int8(-row))
		b.Field(2).(*array.Int32Builder).Append(int32(row * 100))
		b.Field(3).(*array.Uint32Builder).Append(4_000_000_000)
		b.Field(4).(*array.Int64Builder).Append(1 << 40)
		b.Field(5).(*array.Float32Builder).Append(1.5)
		b.Field(6).(*array.Float64Builder).Append(-2.25)
		b.Field(7).(*array.Decimal128Builder).Append(decimal128.FromI64(123456))
		b.Field(8).(*array.StringBuilder).Append("héllo")
		b.Field(9).(*array.BinaryBuilder).Append([]byte{0, 1})
		b.Field(10).(*array.FixedSizeBinaryBuilder).Append([]byte("abc"))
		b.Field(11).(*extensions.UUIDBuilder).AppendBytes([16]byte{0x12, 0x3e, 0x45, 0x67, 0xe8, 0x9b, 0x12, 0xd3, 0xa4, 0x56, 0x42, 0x66, 0x14, 0x17, 0x40, 0x00})
		b.Field(12).(*array.Date32Builder).Append(20484)
		b.Field(13).(*array.Time64Builder).Append(36_000_000_000)
		b.Field(14).(*array.TimestampBuilder).Append(1_769_853_600_123_456)
		b.Field(15).(*array.TimestampBuilder).Append(1_769_853_600_123)
		b.Field(16).(*array.TimestampBuilder).Append(1_769_853_600_123_456_789)
		b.Field(17).(*array.TimestampBuilder).Append(-1)
		lb := b.Field(18).(*array.ListBuilder)
		lb.Append(true)
		lb.ValueBuilder().(*array.Int32Builder).AppendValues([]int32{1, 2, int32(row)}, nil)
		mb := b.Field(19).(*array.MapBuilder)
		mb.Append(true)
		mb.KeyBuilder().(*array.StringBuilder).Append("k")
		mb.ItemBuilder().(*array.Int64Builder).Append(7)
		sb := b.Field(20).(*array.StructBuilder)
		sb.Append(true)
		sb.FieldBuilder(0).(*array.Int32Builder).Append(int32(row))
		yb := sb.FieldBuilder(1).(*array.ListBuilder)
		yb.Append(true)
		yb.ValueBuilder().(*array.StringBuilder).Append("y")
	}
	return b.NewRecordBatch()
}

func TestInferParquetTypes(t *testing.T) {
	rec := richRecord(t)
	defer rec.Release()
	data := writeParquet(t, rec, false)
	want := map[int][]string{
		2: {"boolean", "int", "int", "long", "long", "float", "double", "decimal(12, 3)", "string", "binary", "fixed[3]", "uuid",
			"date", "time", "timestamp", "timestamptz", "timestamp", "timestamptz", "list<int>", "map<string, long>", "struct<"},
		3: {"boolean", "int", "int", "long", "long", "float", "double", "decimal(12, 3)", "string", "binary", "fixed[3]", "uuid",
			"date", "time", "timestamp", "timestamptz", "timestamp_ns", "timestamptz_ns", "list<int>", "map<string, long>", "struct<"},
	}
	for fv, types := range want {
		p, err := Infer(context.Background(), Options{Format: Parquet, FormatVersion: fv}, footerOf(data), int64(len(data)), Limits{})
		if err != nil {
			t.Fatal(err)
		}
		if p.RowCount != 3 || len(p.Columns) != len(types) || p.Rows != nil {
			t.Fatalf("v%d: rowCount %d columns %v", fv, p.RowCount, p.Columns)
		}
		ids := map[int]bool{}
		for i, f := range p.Schema.Fields() {
			if f.ID != i+1 || f.Required || !strings.HasPrefix(f.Type.String(), types[i]) {
				t.Errorf("v%d: field %d = %v, want %s", fv, i, f, types[i])
			}
		}
		// nested ids continue after the top-level ones, without repeats
		iceberg.IndexByID(p.Schema)
		for id := range p.Schema.HighestFieldID() + 1 {
			if _, ok := p.Schema.FindFieldByID(id); ok {
				ids[id] = true
			}
		}
		if len(ids) != p.Schema.HighestFieldID() || p.Schema.HighestFieldID() <= len(types) {
			t.Errorf("v%d: ids %v", fv, ids)
		}
		nanoWarn := hasWarning(p.Warnings, "TIMESTAMP(NANOS) needs a v3 table")
		if nanoWarn != (fv == 2) {
			t.Errorf("v%d: warnings %v", fv, p.Warnings)
		}
	}
}

func TestInferParquetInt96(t *testing.T) {
	rec := buildRecord("old", &arrow.TimestampType{Unit: arrow.Nanosecond}, func(b array.Builder) {
		b.(*array.TimestampBuilder).Append(1_769_853_600_123_456_789)
	})
	defer rec.Release()
	data := writeParquet(t, rec, true)
	for _, fv := range []int{2, 3} {
		p, err := Infer(context.Background(), Options{Format: Parquet, FormatVersion: fv}, data, int64(len(data)), Limits{})
		if err != nil {
			t.Fatal(err)
		}
		if !p.Schema.Field(0).Type.Equals(iceberg.PrimitiveTypes.Timestamp) || !hasWarning(p.Warnings, "INT96") {
			t.Fatalf("v%d: %v %v", fv, p.Schema, p.Warnings)
		}
	}
	// and it loads, truncated to microseconds
	target := schemaOf(opt("old", iceberg.PrimitiveTypes.Timestamp))
	rows := openParquetRows(t, data, target, 2)
	if rows[0] != "2026-01-31T10:00:00.123456" {
		t.Fatalf("rows %v", rows)
	}
}

func openParquetRows(t *testing.T, data []byte, target *iceberg.Schema, fv int) []string {
	t.Helper()
	rows, err := openParquetData(t, data, target, fv, nil)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func openParquetData(t *testing.T, data []byte, target *iceberg.Schema, fv int, mapping []ColumnMapping) ([]string, error) {
	t.Helper()
	mem := memory.NewCheckedAllocator(memory.NewGoAllocator())
	defer mem.AssertSize(t, 0)
	if mapping == nil {
		p, err := Infer(context.Background(), Options{Format: Parquet, FormatVersion: fv}, data, int64(len(data)), Limits{})
		if err != nil {
			return nil, err
		}
		mapping = DefaultMapping(target, p.Columns)
	}
	rdr, err := Open(context.Background(), Options{Format: Parquet, FormatVersion: fv},
		Input{ReaderAt: bytes.NewReader(data), Size: int64(len(data))}, target, mapping, mem, Limits{}, 2)
	if err != nil {
		return nil, err
	}
	return readAll(t, rdr)
}

func TestOpenParquetRich(t *testing.T) {
	rec := richRecord(t)
	defer rec.Release()
	data := writeParquet(t, rec, false)
	p, err := Infer(context.Background(), Options{Format: Parquet, FormatVersion: 3}, footerOf(data), int64(len(data)), Limits{})
	if err != nil {
		t.Fatal(err)
	}
	rows := openParquetRows(t, data, p.Schema, 3)
	if len(rows) != 3 || rows[2] != strings.TrimSuffix(strings.Repeat("null|", len(p.Columns)), "|") {
		t.Fatalf("rows %q", rows)
	}
	if !strings.Contains(rows[0], "123.456") || !strings.Contains(rows[0], "2026-01-31T10:00:00.123456789") ||
		!strings.Contains(rows[0], "123e4567-e89b-12d3-a456-426614174000") {
		t.Fatalf("row %q", rows[0])
	}
}

// The coercion matrix: file type × table type × format version.
func TestCoercionMatrix(t *testing.T) {
	ts := int64(1_769_853_600_123_456_789) // 2026-01-31T10:00:00.123456789
	cases := []struct {
		name   string
		dt     arrow.DataType
		fill   func(array.Builder)
		to     iceberg.Type
		fv     int
		want   string // value, or "!" prefix for an Open error, or "?" prefix for a row error
		blocks bool
	}{
		{"int→long", arrow.PrimitiveTypes.Int32, func(b array.Builder) { b.(*array.Int32Builder).Append(-7) }, iceberg.PrimitiveTypes.Int64, 2, "-7", false},
		{"int→double", arrow.PrimitiveTypes.Int32, func(b array.Builder) { b.(*array.Int32Builder).Append(3) }, iceberg.PrimitiveTypes.Float64, 2, "3", false},
		{"int→decimal", arrow.PrimitiveTypes.Int32, func(b array.Builder) { b.(*array.Int32Builder).Append(3) }, iceberg.MustDecimalTypeOf(12, 2), 2, "3", false},
		{"int→string", arrow.PrimitiveTypes.Int32, func(b array.Builder) { b.(*array.Int32Builder).Append(3) }, iceberg.PrimitiveTypes.String, 2, "3", false},
		{"int→bool", arrow.PrimitiveTypes.Int32, func(b array.Builder) { b.(*array.Int32Builder).Append(1) }, iceberg.PrimitiveTypes.Bool, 2, "true", false},
		{"int→date", arrow.PrimitiveTypes.Int32, func(b array.Builder) { b.(*array.Int32Builder).Append(1) }, iceberg.PrimitiveTypes.Date, 2, "", true},
		{"long→int ok", arrow.PrimitiveTypes.Int64, func(b array.Builder) { b.(*array.Int64Builder).Append(5) }, iceberg.PrimitiveTypes.Int32, 2, "5", false},
		{"long→int overflow", arrow.PrimitiveTypes.Int64, func(b array.Builder) { b.(*array.Int64Builder).Append(1 << 40) }, iceberg.PrimitiveTypes.Int32, 2, "?out of range for int", false},
		{"uint64→long overflow", arrow.PrimitiveTypes.Uint64, func(b array.Builder) { b.(*array.Uint64Builder).Append(1 << 63) }, iceberg.PrimitiveTypes.Int64, 2, "?out of range for long", false},
		{"long→decimal overflow", arrow.PrimitiveTypes.Int64, func(b array.Builder) { b.(*array.Int64Builder).Append(1000) }, iceberg.MustDecimalTypeOf(4, 2), 2, "?does not fit decimal(4, 2)", false},
		{"float→double", arrow.PrimitiveTypes.Float32, func(b array.Builder) { b.(*array.Float32Builder).Append(1.5) }, iceberg.PrimitiveTypes.Float64, 2, "1.5", false},
		{"double→float", arrow.PrimitiveTypes.Float64, func(b array.Builder) { b.(*array.Float64Builder).Append(0.25) }, iceberg.PrimitiveTypes.Float32, 2, "0.25", false},
		{"double→decimal exact", arrow.PrimitiveTypes.Float64, func(b array.Builder) { b.(*array.Float64Builder).Append(0.25) }, iceberg.MustDecimalTypeOf(9, 2), 2, "0.25", false},
		{"double→decimal rounding", arrow.PrimitiveTypes.Float64, func(b array.Builder) { b.(*array.Float64Builder).Append(0.125) }, iceberg.MustDecimalTypeOf(9, 2), 2, "?decimal places", false},
		{"double→long", arrow.PrimitiveTypes.Float64, func(b array.Builder) { b.(*array.Float64Builder).Append(1) }, iceberg.PrimitiveTypes.Int64, 2, "", true},
		{"decimal widen", &arrow.Decimal128Type{Precision: 5, Scale: 2}, func(b array.Builder) { b.(*array.Decimal128Builder).Append(decimal128.FromI64(-12345)) }, iceberg.MustDecimalTypeOf(10, 4), 2, "-123.45", false},
		{"decimal narrow fails", &arrow.Decimal128Type{Precision: 5, Scale: 2}, func(b array.Builder) { b.(*array.Decimal128Builder).Append(decimal128.FromI64(-12345)) }, iceberg.MustDecimalTypeOf(4, 1), 2, "?does not fit", false},
		{"decimal→double", &arrow.Decimal128Type{Precision: 5, Scale: 2}, func(b array.Builder) { b.(*array.Decimal128Builder).Append(decimal128.FromI64(150)) }, iceberg.PrimitiveTypes.Float64, 2, "1.5", false},
		{"decimal→string", &arrow.Decimal128Type{Precision: 5, Scale: 2}, func(b array.Builder) { b.(*array.Decimal128Builder).Append(decimal128.FromI64(150)) }, iceberg.PrimitiveTypes.String, 2, "1.50", false},
		{"string→long", arrow.BinaryTypes.String, func(b array.Builder) { b.(*array.StringBuilder).Append("42") }, iceberg.PrimitiveTypes.Int64, 2, "42", false},
		{"string→long bad", arrow.BinaryTypes.String, func(b array.Builder) { b.(*array.StringBuilder).Append("x") }, iceberg.PrimitiveTypes.Int64, 2, "?not a whole number", false},
		{"string→date", arrow.BinaryTypes.String, func(b array.Builder) { b.(*array.StringBuilder).Append("2026-01-31") }, iceberg.PrimitiveTypes.Date, 2, "2026-01-31", false},
		{"string→uuid", arrow.BinaryTypes.String, func(b array.Builder) { b.(*array.StringBuilder).Append("123e4567-e89b-12d3-a456-426614174000") }, iceberg.PrimitiveTypes.UUID, 2, "123e4567-e89b-12d3-a456-426614174000", false},
		{"string→list", arrow.BinaryTypes.String, func(b array.Builder) { b.(*array.StringBuilder).Append("x") }, iceberg.NewListType(2, iceberg.PrimitiveTypes.String, false), 2, "", true},
		{"bool→long", arrow.FixedWidthTypes.Boolean, func(b array.Builder) { b.(*array.BooleanBuilder).Append(true) }, iceberg.PrimitiveTypes.Int64, 2, "", true},
		{"bool→string", arrow.FixedWidthTypes.Boolean, func(b array.Builder) { b.(*array.BooleanBuilder).Append(true) }, iceberg.PrimitiveTypes.String, 2, "true", false},
		{"date→timestamp", arrow.FixedWidthTypes.Date32, func(b array.Builder) { b.(*array.Date32Builder).Append(20484) }, iceberg.PrimitiveTypes.Timestamp, 2, "2026-01-31T00:00:00", false},
		{"date→long", arrow.FixedWidthTypes.Date32, func(b array.Builder) { b.(*array.Date32Builder).Append(20484) }, iceberg.PrimitiveTypes.Int64, 2, "", true},
		{"ns→timestamp v2 truncates", &arrow.TimestampType{Unit: arrow.Nanosecond}, func(b array.Builder) { b.(*array.TimestampBuilder).Append(arrow.Timestamp(ts)) }, iceberg.PrimitiveTypes.Timestamp, 2, "2026-01-31T10:00:00.123456", false},
		{"ns→timestamp_ns v3", &arrow.TimestampType{Unit: arrow.Nanosecond}, func(b array.Builder) { b.(*array.TimestampBuilder).Append(arrow.Timestamp(ts)) }, iceberg.PrimitiveTypes.TimestampNs, 3, "2026-01-31T10:00:00.123456789", false},
		{"ns→timestamp v3 truncates", &arrow.TimestampType{Unit: arrow.Nanosecond}, func(b array.Builder) { b.(*array.TimestampBuilder).Append(arrow.Timestamp(ts)) }, iceberg.PrimitiveTypes.Timestamp, 3, "2026-01-31T10:00:00.123456", false},
		{"us→timestamp_ns", &arrow.TimestampType{Unit: arrow.Microsecond}, func(b array.Builder) { b.(*array.TimestampBuilder).Append(1) }, iceberg.PrimitiveTypes.TimestampNs, 3, "1970-01-01T00:00:00.000001", false},
		{"tz→timestamp", &arrow.TimestampType{Unit: arrow.Microsecond, TimeZone: "UTC"}, func(b array.Builder) { b.(*array.TimestampBuilder).Append(-1) }, iceberg.PrimitiveTypes.Timestamp, 2, "1969-12-31T23:59:59.999999", false},
		{"timestamp→tz", &arrow.TimestampType{Unit: arrow.Millisecond}, func(b array.Builder) { b.(*array.TimestampBuilder).Append(1000) }, iceberg.PrimitiveTypes.TimestampTz, 2, "1970-01-01T00:00:01Z", false},
		{"timestamp→date", &arrow.TimestampType{Unit: arrow.Millisecond}, func(b array.Builder) { b.(*array.TimestampBuilder).Append(1000) }, iceberg.PrimitiveTypes.Date, 2, "", true},
		{"timestamp→string", &arrow.TimestampType{Unit: arrow.Millisecond, TimeZone: "UTC"}, func(b array.Builder) { b.(*array.TimestampBuilder).Append(1500) }, iceberg.PrimitiveTypes.String, 2, "1970-01-01T00:00:01.5Z", false},
		{"binary→fixed", arrow.BinaryTypes.Binary, func(b array.Builder) { b.(*array.BinaryBuilder).Append([]byte("ab")) }, iceberg.MustFixedTypeOf(3), 2, "?exactly 3", false},
		{"binary→string bad utf8", arrow.BinaryTypes.Binary, func(b array.Builder) { b.(*array.BinaryBuilder).Append([]byte{0xff}) }, iceberg.PrimitiveTypes.String, 2, "?UTF-8", false},
		{"fixed→binary", &arrow.FixedSizeBinaryType{ByteWidth: 2}, func(b array.Builder) { b.(*array.FixedSizeBinaryBuilder).Append([]byte("ab")) }, iceberg.PrimitiveTypes.Binary, 2, "YWI=", false},
		{"long→unknown", arrow.PrimitiveTypes.Int64, func(b array.Builder) { b.(*array.Int64Builder).Append(1) }, iceberg.PrimitiveTypes.Unknown, 3, "", true},
		{"long→variant", arrow.PrimitiveTypes.Int64, func(b array.Builder) { b.(*array.Int64Builder).Append(1) }, iceberg.VariantType{}, 3, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := buildRecord("c", tc.dt, tc.fill)
			defer rec.Release()
			data := writeParquet(t, rec, false)
			target := schemaOf(opt("c", tc.to))
			p, err := Infer(context.Background(), Options{Format: Parquet, FormatVersion: tc.fv}, data, int64(len(data)), Limits{})
			if err != nil {
				t.Fatal(err)
			}
			mapping := []ColumnMapping{{Table: "c", File: "c"}}
			problems := CheckMapping(target, p.Schema, mapping, tc.fv)
			if got := blocking(problems) != nil; got != tc.blocks {
				t.Fatalf("blocking %v, want %v: %v", got, tc.blocks, problems)
			}
			for _, w := range problems {
				if w.Column != "c" {
					t.Fatalf("problem column %q", w.Column)
				}
			}
			rows, err := openParquetData(t, data, target, tc.fv, mapping)
			switch {
			case tc.blocks:
				if !errors.Is(err, ErrMapping) {
					t.Fatalf("err %v, want ErrMapping", err)
				}
			case strings.HasPrefix(tc.want, "?"):
				errs := rowErrors(t, err)
				if errs[0].Row != 1 || errs[0].Column != "c" || !strings.Contains(errs[0].Message, tc.want[1:]) {
					t.Fatalf("errors %+v", errs)
				}
			default:
				if err != nil || len(rows) != 1 || rows[0] != tc.want {
					t.Fatalf("rows %q err %v, want %q", rows, err, tc.want)
				}
			}
		})
	}
}

// The same matrix rules, from CSV text (all values are strings).
func TestCoercionMatrixCSV(t *testing.T) {
	cases := []struct {
		value string
		to    iceberg.Type
		want  string
	}{
		{"7", iceberg.PrimitiveTypes.Int32, "7"},
		{"1", iceberg.PrimitiveTypes.Bool, "true"},
		{"-1.50", iceberg.MustDecimalTypeOf(38, 10), "-1.5"},
		{"12345678901234567890.12", iceberg.MustDecimalTypeOf(38, 2), "12345678901234567890.12"},
		{"123456789012345678901234567890123456789", iceberg.MustDecimalTypeOf(38, 0), "?does not fit"},
		{"2026-01-31T10:00:00.123456789", iceberg.PrimitiveTypes.TimestampNs, "2026-01-31T10:00:00.123456789"},
		{"2026-01-31T10:00:00.123456789+01:00", iceberg.PrimitiveTypes.TimestampTzNs, "2026-01-31T09:00:00.123456789Z"},
		{"2026-01-31T10:00:00.123456789", iceberg.PrimitiveTypes.Timestamp, "2026-01-31T10:00:00.123456"},
		{"3000-01-01T00:00:00", iceberg.PrimitiveTypes.TimestampNs, "?nanosecond timestamp range"},
		{"2026-13-01", iceberg.PrimitiveTypes.Date, "?not a date"},
		{"25:00", iceberg.PrimitiveTypes.Time, "?not a time"},
		{"123e4567-e89b-12d3-a456-42661417400", iceberg.PrimitiveTypes.UUID, "?not a UUID"},
		{"1e400", iceberg.PrimitiveTypes.Float64, "?out of range"},
		{"maybe", iceberg.PrimitiveTypes.Bool, "?not a boolean"},
	}
	for _, tc := range cases {
		t.Run(tc.value+"→"+tc.to.String(), func(t *testing.T) {
			rows, err := openCSVText(t, "c\n"+tc.value+"\n", schemaOf(opt("c", tc.to)), CSVOptions{}, Limits{})
			if strings.HasPrefix(tc.want, "?") {
				if errs := rowErrors(t, err); !strings.Contains(errs[0].Message, tc.want[1:]) {
					t.Fatalf("errors %+v", errs)
				}
				return
			}
			if err != nil || rows[0] != tc.want {
				t.Fatalf("rows %q err %v", rows, err)
			}
		})
	}
}

func TestOpenParquetRequiredAndMissing(t *testing.T) {
	rec := buildRecord("a", arrow.PrimitiveTypes.Int64, func(b array.Builder) {
		b.(*array.Int64Builder).AppendValues([]int64{1, 0, 3}, []bool{true, false, true})
	})
	defer rec.Release()
	data := writeParquet(t, rec, false)
	target := schemaOf(req("a", iceberg.PrimitiveTypes.Int64), opt("b", iceberg.PrimitiveTypes.String))
	_, err := openParquetData(t, data, target, 2, nil)
	if errs := rowErrors(t, err); errs[0].Row != 2 || errs[0].Column != "a" {
		t.Fatalf("errors %+v", errs)
	}
	target = schemaOf(opt("A", iceberg.PrimitiveTypes.Int64), opt("b", iceberg.PrimitiveTypes.String))
	rows := openParquetRows(t, data, target, 2)
	if strings.Join(rows, ";") != "1|null;null|null;3|null" {
		t.Fatalf("rows %q", rows)
	}
}

func TestOpenParquetNested(t *testing.T) {
	rec := richRecord(t)
	defer rec.Release()
	data := writeParquet(t, rec, false)
	// Widen nested children, drop one struct field, add an optional one.
	target := schemaOf(
		iceberg.NestedField{ID: 1, Name: "lst", Type: iceberg.NewListType(10, iceberg.PrimitiveTypes.Int64, false)},
		iceberg.NestedField{ID: 2, Name: "m", Type: iceberg.NewMapType(11, iceberg.PrimitiveTypes.String, 12, iceberg.MustDecimalTypeOf(20, 1), false)},
		iceberg.NestedField{ID: 3, Name: "st", Type: &iceberg.StructType{FieldList: []iceberg.NestedField{
			{ID: 13, Name: "X", Type: iceberg.PrimitiveTypes.Int64},
			{ID: 14, Name: "z", Type: iceberg.PrimitiveTypes.String},
		}}},
	)
	rows := openParquetRows(t, data, target, 2)
	want := []string{`[1,2,0]|[{"key":"k","value":"7"}]|{"X":0,"z":null}`, `[1,2,1]|[{"key":"k","value":"7"}]|{"X":1,"z":null}`, "null|null|null"}
	if strings.Join(rows, "\n") != strings.Join(want, "\n") {
		t.Fatalf("rows\n%s", strings.Join(rows, "\n"))
	}
	// a required nested field that the file lacks blocks the load
	target = schemaOf(iceberg.NestedField{ID: 1, Name: "st", Type: &iceberg.StructType{FieldList: []iceberg.NestedField{
		{ID: 2, Name: "w", Type: iceberg.PrimitiveTypes.Int64, Required: true}}}})
	if _, err := openParquetData(t, data, target, 2, nil); !errors.Is(err, ErrMapping) {
		t.Fatalf("err %v", err)
	}
}

func TestParquetFooterChecks(t *testing.T) {
	rec := buildRecord("a", arrow.PrimitiveTypes.Int64, func(b array.Builder) { b.(*array.Int64Builder).Append(1) })
	defer rec.Release()
	data := writeParquet(t, rec, false)
	ctx := context.Background()
	infer := func(sample []byte, size int64) error {
		_, err := Infer(ctx, Options{Format: Parquet}, sample, size, Limits{})
		return err
	}
	set := func(b []byte, n uint32) []byte {
		b = append([]byte(nil), b...)
		binary.LittleEndian.PutUint32(b[len(b)-8:], n)
		return b
	}
	for name, tc := range map[string]struct {
		err  error
		want error
	}{
		"ok":               {infer(footerOf(data), int64(len(data))), nil},
		"no magic":         {infer(append(footerOf(data)[:len(footerOf(data))-1], 'X'), int64(len(data))), ErrFormat},
		"encrypted":        {infer(append(footerOf(data)[:len(footerOf(data))-4], "PARE"...), int64(len(data))), ErrFormat},
		"too short":        {infer([]byte("PAR1"), 4), ErrFormat},
		"len beyond file":  {infer(set(footerOf(data), uint32(len(data))), int64(len(data))), ErrFormat},
		"len beyond limit": {infer(set(footerOf(data), MaxParquetFooter+1), 1<<30), ErrLimit},
		"sample too short": {infer(footerOf(data)[10:], int64(len(data))), ErrFormat},
		"zero":             {infer(set(footerOf(data), 0), int64(len(data))), ErrFormat},
	} {
		if !errors.Is(tc.err, tc.want) && !(tc.want == nil && tc.err == nil) {
			t.Errorf("%s: %v, want %v", name, tc.err, tc.want)
		}
	}
	// Open checks the leading magic too.
	bad := append([]byte("XXXX"), data[4:]...)
	_, err := Open(ctx, Options{Format: Parquet}, Input{ReaderAt: bytes.NewReader(bad), Size: int64(len(bad))},
		schemaOf(opt("a", iceberg.PrimitiveTypes.Int64)), []ColumnMapping{{Table: "a", File: "a"}}, memory.DefaultAllocator, Limits{}, 0)
	if !errors.Is(err, ErrFormat) {
		t.Fatalf("leading magic: %v", err)
	}
	// Too many columns / too deep.
	wide := arrow.NewSchema([]arrow.Field{{Name: "a", Type: arrow.PrimitiveTypes.Int32}, {Name: "b", Type: arrow.PrimitiveTypes.Int32}}, nil)
	wb := array.NewRecordBuilder(memory.DefaultAllocator, wide)
	defer wb.Release()
	wr := wb.NewRecordBatch()
	defer wr.Release()
	wd := writeParquet(t, wr, false)
	if _, err := Infer(ctx, Options{Format: Parquet}, wd, int64(len(wd)), Limits{MaxColumns: 1}); !errors.Is(err, ErrLimit) {
		t.Fatalf("columns: %v", err)
	}
	var dt arrow.DataType = arrow.PrimitiveTypes.Int32
	for range 20 {
		dt = arrow.ListOf(dt) // 2 Parquet levels each
	}
	deep := buildRecord("d", dt, func(b array.Builder) { b.AppendNull() })
	defer deep.Release()
	dd := writeParquet(t, deep, false)
	if _, err := Infer(ctx, Options{Format: Parquet}, dd, int64(len(dd)), Limits{}); !errors.Is(err, ErrLimit) || !strings.Contains(err.Error(), "nested") {
		t.Fatalf("depth: %v", err)
	}
}
