package source

import (
	"math"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/extensions"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/arrow-go/v18/parquet/variant"
)

func TestVariantJSON(t *testing.T) {
	for _, in := range []string{
		`[]`,
		`{}`,
		`{"a":[],"b":{"c":[]},"d":[[],[1,"x"],{}]}`,
		`{"amount":12.5,"n":-3,"ok":true,"s":"é\"","z":null}`,
		`[1.5e+300,0.1]`,
	} {
		v, err := variant.ParseJSON(in, false)
		if err != nil {
			t.Fatal(err)
		}
		got, err := VariantJSON(v)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != in {
			t.Errorf("VariantJSON(%s) = %s", in, got)
		}
	}
}

func TestVariantJSONTypedValues(t *testing.T) {
	// Not in the server's time zone: a timestamp without a zone is shown as
	// stored, one with a zone in UTC.
	defer func(l *time.Location) { time.Local = l }(time.Local)
	time.Local = time.FixedZone("X", 5*3600)

	ts := time.Date(2026, 1, 2, 3, 4, 5, 600000000, time.UTC)
	var b variant.Builder
	start := b.Offset()
	fields := []variant.FieldEntry{b.NextField(start, "ntz")}
	must(t, b.AppendTimestamp(arrow.Timestamp(ts.UnixMicro()), true, false))
	fields = append(fields, b.NextField(start, "tz"))
	must(t, b.AppendTimestamp(arrow.Timestamp(ts.UnixMicro()), true, true))
	fields = append(fields, b.NextField(start, "f"))
	must(t, b.AppendFloat32(float32(math.NaN())))
	fields = append(fields, b.NextField(start, "g"))
	must(t, b.AppendFloat32(0.1))
	must(t, b.FinishObject(start, fields))
	v, err := b.Build()
	if err != nil {
		t.Fatal(err)
	}
	got, err := VariantJSON(v)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"f":"NaN","g":0.1,"ntz":"2026-01-02T03:04:05.6","tz":"2026-01-02T03:04:05.6Z"}`
	if string(got) != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// TestCheckedVariantNaN: a NaN in a Parquet VARIANT value is a valid value,
// not a row error (arrow-go's MarshalJSON refuses it).
func TestCheckedVariantNaN(t *testing.T) {
	var b variant.Builder
	must(t, b.AppendFloat64(math.Inf(-1)))
	v, err := b.Build()
	if err != nil {
		t.Fatal(err)
	}
	vb := extensions.NewVariantBuilder(memory.DefaultAllocator, extensions.NewDefaultVariantType())
	defer vb.Release()
	vb.Append(v)
	arr := vb.NewArray().(*extensions.VariantArray)
	defer arr.Release()
	if _, err := checkedVariant(arr, 0); err != nil {
		t.Fatalf("checkedVariant: %v", err)
	}
}
