package load

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"math/big"
	"math/bits"
	"math/rand/v2"
	"path/filepath"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/decimal128"
	"github.com/apache/arrow-go/v18/arrow/extensions"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/iceberg-go"
	icebergio "github.com/apache/iceberg-go/io"
	"github.com/apache/iceberg-go/table"
	"github.com/google/uuid"
)

// These tests check iceberg-go v0.8.0's partitioned writer (the path
// table.WriteRecords takes: Arrow value -> Iceberg value -> transform) for
// the bucket and truncate transforms against the Iceberg spec (Appendix B,
// "32-bit Hash Requirements", and the truncate definitions), before the
// loader accepts tables partitioned by them (checkTableWritable).

// murmur3x86 is an independent MurmurHash3 x86_32 (the spec's hash).
func murmur3x86(data []byte, seed uint32) uint32 {
	const c1, c2 = 0xcc9e2d51, 0x1b873593
	h := seed
	n := len(data)
	for i := 0; i+4 <= n; i += 4 {
		k := binary.LittleEndian.Uint32(data[i:])
		k *= c1
		k = bits.RotateLeft32(k, 15)
		k *= c2
		h ^= k
		h = bits.RotateLeft32(h, 13)
		h = h*5 + 0xe6546b64
	}
	tail := data[n&^3:]
	var k uint32
	switch len(tail) {
	case 3:
		k ^= uint32(tail[2]) << 16
		fallthrough
	case 2:
		k ^= uint32(tail[1]) << 8
		fallthrough
	case 1:
		k ^= uint32(tail[0])
		k *= c1
		k = bits.RotateLeft32(k, 15)
		k *= c2
		h ^= k
	}
	h ^= uint32(n)
	h ^= h >> 16
	h *= 0x85ebca6b
	h ^= h >> 13
	h *= 0xc2b2ae35
	h ^= h >> 16
	return h
}

func hashLong(v int64) int32 {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], uint64(v))
	return int32(murmur3x86(b[:], 0))
}

func hashBytes(b []byte) int32 { return int32(murmur3x86(b, 0)) }

// minBigEndian is the minimum two's-complement big-endian form of n (Java's
// BigInteger.toByteArray, which the spec uses for decimals).
func minBigEndian(n *big.Int) []byte {
	if n.Sign() >= 0 {
		b := n.Bytes()
		if len(b) == 0 || b[0]&0x80 != 0 {
			b = append([]byte{0}, b...)
		}
		return b
	}
	// -n-1 with every bit flipped.
	m := new(big.Int).Neg(n)
	m.Sub(m, big.NewInt(1))
	b := m.Bytes()
	if len(b) == 0 || b[0]&0x80 != 0 {
		b = append([]byte{0}, b...)
	}
	for i := range b {
		b[i] = ^b[i]
	}
	return b
}

// specHash is the spec's hash of a value given as a Go value of the kind the
// test builders take (see appendValue).
func specHash(t iceberg.Type, v any) int32 {
	switch t.(type) {
	case iceberg.Int32Type:
		return hashLong(int64(v.(int32)))
	case iceberg.Int64Type:
		return hashLong(v.(int64))
	case iceberg.DateType:
		return hashLong(int64(v.(int32)))
	case iceberg.TimeType, iceberg.TimestampType, iceberg.TimestampTzType:
		return hashLong(v.(int64))
	case iceberg.TimestampNsType, iceberg.TimestampTzNsType:
		ns := v.(int64)
		us := ns / 1000
		if ns%1000 < 0 {
			us--
		}
		return hashLong(us)
	case iceberg.DecimalType:
		return hashBytes(minBigEndian(v.(*big.Int)))
	case iceberg.StringType:
		return hashBytes([]byte(v.(string)))
	case iceberg.UUIDType:
		u := v.(uuid.UUID)
		return hashBytes(u[:])
	case iceberg.FixedType, iceberg.BinaryType:
		return hashBytes(v.([]byte))
	}
	panic("no hash for " + t.String())
}

// appendValue appends v to an Arrow builder of the type SchemaToArrowSchema
// gives for an Iceberg type: int32 (int, date), int64 (long, time and
// timestamps in their unit), *big.Int unscaled (decimal), string, uuid.UUID,
// []byte (fixed, binary), nil (null).
func appendValue(b array.Builder, v any) {
	if v == nil {
		b.AppendNull()
		return
	}
	switch b := b.(type) {
	case *array.Int32Builder:
		b.Append(v.(int32))
	case *array.Int64Builder:
		b.Append(v.(int64))
	case *array.Float64Builder:
		b.Append(v.(float64))
	case *array.Date32Builder:
		b.Append(arrow.Date32(v.(int32)))
	case *array.Time64Builder:
		b.Append(arrow.Time64(v.(int64)))
	case *array.TimestampBuilder:
		b.Append(arrow.Timestamp(v.(int64)))
	case *array.Decimal128Builder:
		b.Append(decimal128.FromBigInt(v.(*big.Int)))
	case *array.StringBuilder:
		b.Append(v.(string))
	case *array.BinaryBuilder:
		b.Append(v.([]byte))
	case *array.FixedSizeBinaryBuilder:
		b.Append(v.([]byte))
	case *extensions.UUIDBuilder:
		b.Append(v.(uuid.UUID))
	default:
		panic(fmt.Sprintf("no builder for %T", b))
	}
}

// writeLocal writes rows (one []any per row, in schema order) to a new local
// table with the given partition spec and sort order, and returns the data files.
func writeLocal(t *testing.T, sc *iceberg.Schema, spec iceberg.PartitionSpec, order table.SortOrder, fv int, rows [][]any) []iceberg.DataFile {
	t.Helper()
	loc := filepath.ToSlash(t.TempDir())
	meta, err := table.NewMetadata(sc, &spec, order, loc, iceberg.Properties{table.PropertyFormatVersion: fmt.Sprint(fv)})
	if err != nil {
		t.Fatal(err)
	}
	tbl := table.New(table.Identifier{"db", "t"}, meta, loc+"/metadata/v1.metadata.json",
		func(context.Context) (icebergio.IO, error) { return icebergio.LocalFS{}, nil }, nil)
	asc, err := table.SchemaToArrowSchema(tbl.Schema(), nil, true, false)
	if err != nil {
		t.Fatal(err)
	}
	rb := array.NewRecordBuilder(memory.DefaultAllocator, asc)
	defer rb.Release()
	for _, row := range rows {
		for i, v := range row {
			appendValue(rb.Field(i), v)
		}
	}
	rec := rb.NewRecordBatch()
	var out []iceberg.DataFile
	for df, err := range table.WriteRecords(context.Background(), tbl, asc, func(yield func(arrow.RecordBatch, error) bool) { yield(rec, nil) }) {
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, df)
	}
	return out
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func mustTime(s string) time.Time {
	ts, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		panic(err)
	}
	return ts
}

// bucketVectors cover every source type the spec allows for bucket, with the
// spec's reference value and hash for each.
var bucketVectors = []struct {
	name string
	typ  iceberg.Type
	val  any
	hash int32
}{
	{"int", iceberg.PrimitiveTypes.Int32, int32(34), 2017239379},
	{"long", iceberg.PrimitiveTypes.Int64, int64(34), 2017239379},
	{"decimal", must(iceberg.DecimalTypeOf(9, 2)), big.NewInt(1420), -500754589},
	{"date", iceberg.PrimitiveTypes.Date, int32(mustTime("2017-11-16T00:00:00Z").Unix() / 86400), -653330422},
	{"time", iceberg.PrimitiveTypes.Time, int64((22*3600 + 31*60 + 8) * 1_000_000), -662762989},
	{"timestamp", iceberg.PrimitiveTypes.Timestamp, mustTime("2017-11-16T22:31:08Z").UnixMicro(), -2047944441},
	{"timestamp_us1", iceberg.PrimitiveTypes.Timestamp, mustTime("2017-11-16T22:31:08.000001Z").UnixMicro(), -1207196810},
	{"timestamptz", iceberg.PrimitiveTypes.TimestampTz, mustTime("2017-11-16T14:31:08-08:00").UnixMicro(), -2047944441},
	{"timestamptz_us1", iceberg.PrimitiveTypes.TimestampTz, mustTime("2017-11-16T14:31:08.000001-08:00").UnixMicro(), -1207196810},
	{"timestamp_ns", iceberg.PrimitiveTypes.TimestampNs, mustTime("2017-11-16T22:31:08.000001001Z").UnixNano(), -1207196810},
	{"timestamptz_ns", iceberg.PrimitiveTypes.TimestampTzNs, mustTime("2017-11-16T14:31:08.000001001-08:00").UnixNano(), -1207196810},
	{"string", iceberg.PrimitiveTypes.String, "iceberg", 1210000089},
	{"uuid", iceberg.PrimitiveTypes.UUID, uuid.MustParse("f79c3e09-677c-4bbd-a479-3f349cb785e7"), 1488055340},
	{"fixed", must(iceberg.FixedTypeOf(4)), []byte{0, 1, 2, 3}, -188683207},
	{"binary", iceberg.PrimitiveTypes.Binary, []byte{0, 1, 2, 3}, -188683207},
}

// bucketTable returns a schema with one column per bucket vector and a spec
// bucketing every column into n buckets.
func bucketTable(n int) (*iceberg.Schema, iceberg.PartitionSpec) {
	fields := make([]iceberg.NestedField, len(bucketVectors))
	pf := make([]iceberg.PartitionField, len(bucketVectors))
	for i, v := range bucketVectors {
		fields[i] = iceberg.NestedField{ID: i + 1, Name: v.name, Type: v.typ}
		pf[i] = iceberg.PartitionField{SourceIDs: []int{i + 1}, FieldID: 1000 + i, Name: v.name + "_bucket", Transform: iceberg.BucketTransform{NumBuckets: n}}
	}
	return iceberg.NewSchema(0, fields...), iceberg.NewPartitionSpec(pf...)
}

func bucketOf(hash int32, n int) int32 { return (hash & math.MaxInt32) % int32(n) }

// TestBucketSpecVectors: the independent hash reproduces the spec's values,
// and the writer's partition values are those values' buckets. With
// NumBuckets = 2^31-1 the bucket is 31 bits of the hash itself.
func TestBucketSpecVectors(t *testing.T) {
	for _, v := range bucketVectors {
		if got := specHash(v.typ, v.val); got != v.hash {
			t.Errorf("%s: reference hash %d, spec says %d", v.name, got, v.hash)
		}
	}
	for _, n := range []int{math.MaxInt32, 16, 1} {
		sc, spec := bucketTable(n)
		row := make([]any, len(bucketVectors))
		for i, v := range bucketVectors {
			row[i] = v.val
		}
		// v3: the nanosecond timestamp types need it.
		dfs := writeLocal(t, sc, spec, table.UnsortedSortOrder, 3, [][]any{row})
		if len(dfs) != 1 {
			t.Fatalf("n=%d: %d data files", n, len(dfs))
		}
		part := dfs[0].Partition()
		for i, v := range bucketVectors {
			if got, want := part[1000+i], bucketOf(v.hash, n); got != want {
				t.Errorf("n=%d %s: partition value %v (%T), want %d", n, v.name, got, got, want)
			}
		}
	}
}

// TestBucketRandomValues compares the writer with the reference hash on
// random values, including negative numbers, pre-epoch times, nanosecond
// remainders, long decimals and multi-byte strings; nulls stay null.
func TestBucketRandomValues(t *testing.T) {
	const n = math.MaxInt32
	sc, spec := bucketTable(n)
	r := rand.New(rand.NewPCG(1, 2))
	var rows [][]any
	for range 40 {
		row := make([]any, len(bucketVectors))
		for i, v := range bucketVectors {
			switch v.typ.(type) {
			case iceberg.Int32Type, iceberg.DateType:
				row[i] = int32(r.Uint32())
			case iceberg.TimeType:
				row[i] = r.Int64N(86400 * 1_000_000)
			case iceberg.Int64Type, iceberg.TimestampType, iceberg.TimestampTzType, iceberg.TimestampNsType, iceberg.TimestampTzNsType:
				row[i] = int64(r.Uint64()) / 4
			case iceberg.DecimalType:
				u := new(big.Int).SetUint64(r.Uint64())
				u.Mul(u, big.NewInt(r.Int64N(1<<40)+1))
				if r.IntN(2) == 0 {
					u.Neg(u)
				}
				if r.IntN(5) == 0 {
					u.SetInt64(r.Int64N(512) - 256)
				}
				row[i] = u
			case iceberg.StringType:
				row[i] = fmt.Sprintf("v%d-ä€😀-%x", r.IntN(1000), r.Uint64())
			case iceberg.UUIDType:
				var u uuid.UUID
				for j := range u {
					u[j] = byte(r.Uint32())
				}
				row[i] = u
			case iceberg.FixedType:
				row[i] = []byte{byte(r.Uint32()), byte(r.Uint32()), byte(r.Uint32()), byte(r.Uint32())}
			case iceberg.BinaryType:
				b := make([]byte, r.IntN(20))
				for j := range b {
					b[j] = byte(r.Uint32())
				}
				row[i] = b
			}
		}
		rows = append(rows, row)
	}
	// Decimal(9,2) holds at most 9 digits: use the vector's column for small values only.
	for _, row := range rows {
		row[2] = new(big.Int).Mod(row[2].(*big.Int), big.NewInt(999_999_999))
		if r.IntN(2) == 0 {
			row[2] = new(big.Int).Neg(row[2].(*big.Int))
		}
	}
	nullRow := make([]any, len(bucketVectors))
	rows = append(rows, nullRow)

	dfs := writeLocal(t, sc, spec, table.UnsortedSortOrder, 3, rows)
	if len(dfs) != len(rows) {
		t.Fatalf("%d data files for %d distinct rows", len(dfs), len(rows))
	}
	// Index the expected partition tuples.
	want := map[string]bool{}
	for _, row := range rows {
		key := ""
		for i, v := range bucketVectors {
			if row[i] == nil {
				key += "null/"
				continue
			}
			key += fmt.Sprintf("%d/", bucketOf(specHash(v.typ, row[i]), n))
		}
		want[key] = true
	}
	for _, df := range dfs {
		key := ""
		for i := range bucketVectors {
			if v := df.Partition()[1000+i]; v == nil {
				key += "null/"
			} else {
				key += fmt.Sprintf("%d/", v)
			}
		}
		if !want[key] {
			t.Errorf("unexpected partition tuple %s", key)
		}
		delete(want, key)
	}
}

// TestTruncateSpec: truncate[W] of int, long, decimal, string (code points)
// and binary, as the spec defines them, through the writer.
func TestTruncateSpec(t *testing.T) {
	sc := iceberg.NewSchema(0,
		iceberg.NestedField{ID: 1, Name: "i", Type: iceberg.PrimitiveTypes.Int32},
		iceberg.NestedField{ID: 2, Name: "l", Type: iceberg.PrimitiveTypes.Int64},
		iceberg.NestedField{ID: 3, Name: "d", Type: must(iceberg.DecimalTypeOf(9, 2))},
		iceberg.NestedField{ID: 4, Name: "s", Type: iceberg.PrimitiveTypes.String},
		iceberg.NestedField{ID: 5, Name: "b", Type: iceberg.PrimitiveTypes.Binary},
	)
	spec := iceberg.NewPartitionSpec(
		iceberg.PartitionField{SourceIDs: []int{1}, FieldID: 1000, Name: "i_t", Transform: iceberg.TruncateTransform{Width: 10}},
		iceberg.PartitionField{SourceIDs: []int{2}, FieldID: 1001, Name: "l_t", Transform: iceberg.TruncateTransform{Width: 10}},
		iceberg.PartitionField{SourceIDs: []int{3}, FieldID: 1002, Name: "d_t", Transform: iceberg.TruncateTransform{Width: 50}},
		iceberg.PartitionField{SourceIDs: []int{4}, FieldID: 1003, Name: "s_t", Transform: iceberg.TruncateTransform{Width: 3}},
		iceberg.PartitionField{SourceIDs: []int{5}, FieldID: 1004, Name: "b_t", Transform: iceberg.TruncateTransform{Width: 3}},
	)
	type tc struct {
		in   []any
		want []any // int32, int64, unscaled int64, string, []byte
	}
	cases := []tc{
		// Spec examples: 1 -> 0, -1 -> -10, 10.65 -> 10.50, "iceberg" -> "ice".
		{[]any{int32(1), int64(1), big.NewInt(1065), "iceberg", []byte{1, 2, 3, 4}}, []any{int32(0), int64(0), int64(1050), "ice", []byte{1, 2, 3}}},
		{[]any{int32(-1), int64(-1), big.NewInt(-1065), "ab", []byte{9}}, []any{int32(-10), int64(-10), int64(-1100), "ab", []byte{9}}},
		{[]any{int32(10), int64(-10), big.NewInt(-50), "äöüß", []byte{}}, []any{int32(10), int64(-10), int64(-50), "äöü", []byte{}}},
		{[]any{int32(-11), int64(19), big.NewInt(49), "😀😁😂🤣", []byte{0xff, 0xfe, 0xfd, 0xfc}}, []any{int32(-20), int64(10), int64(0), "😀😁😂", []byte{0xff, 0xfe, 0xfd}}},
	}
	var rows [][]any
	for _, c := range cases {
		rows = append(rows, c.in)
	}
	dfs := writeLocal(t, sc, spec, table.UnsortedSortOrder, 2, rows)
	if len(dfs) != len(cases) {
		t.Fatalf("%d data files for %d rows", len(dfs), len(cases))
	}
	got := map[string]bool{}
	for _, df := range dfs {
		p := df.Partition()
		d, ok := p[1002].(iceberg.Decimal)
		if !ok {
			t.Fatalf("decimal partition value %T", p[1002])
		}
		got[fmt.Sprintf("%v|%v|%v|%v|%v", p[1000], p[1001], d.Val.BigInt(), p[1003], p[1004])] = true
	}
	for _, c := range cases {
		key := fmt.Sprintf("%v|%v|%v|%v|%v", c.want[0], c.want[1], c.want[2], c.want[3], c.want[4])
		if !got[key] {
			t.Errorf("missing partition %s; got %v", key, got)
		}
	}
}
