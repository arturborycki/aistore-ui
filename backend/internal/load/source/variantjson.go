package source

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strconv"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/parquet/variant"
)

// VariantJSON writes a variant value as JSON. arrow-go's own MarshalJSON
// (v18.9.0) is not used: it writes an empty array as null (slices.Collect of
// no elements is a nil slice), at any depth, and formats timestamps without
// a zone and times in the server's local time zone.
func VariantJSON(v variant.Value) (out []byte, err error) {
	defer func() {
		if r := recover(); r != nil { // arrow-go panics on invalid type headers
			out, err = nil, fmt.Errorf("invalid variant value: %v", r)
		}
	}()
	var b bytes.Buffer
	if err := writeVariantJSON(&b, v); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

func writeVariantJSON(b *bytes.Buffer, v variant.Value) error {
	switch v.Type() {
	case variant.Object:
		obj, ok := v.Value().(variant.ObjectValue)
		if !ok {
			return fmt.Errorf("invalid variant object")
		}
		b.WriteByte('{')
		first := true
		for k, f := range obj.Values() {
			if !first {
				b.WriteByte(',')
			}
			first = false
			kb, _ := json.Marshal(k)
			b.Write(kb)
			b.WriteByte(':')
			if err := writeVariantJSON(b, f); err != nil {
				return err
			}
		}
		b.WriteByte('}')
		return nil
	case variant.Array:
		arr, ok := v.Value().(variant.ArrayValue)
		if !ok {
			return fmt.Errorf("invalid variant array")
		}
		b.WriteByte('[')
		first := true
		for e := range arr.Values() {
			if !first {
				b.WriteByte(',')
			}
			first = false
			if err := writeVariantJSON(b, e); err != nil {
				return err
			}
		}
		b.WriteByte(']')
		return nil
	case variant.Float, variant.Double:
		var f float64
		bits := 64
		switch x := v.Value().(type) {
		case float32:
			f, bits = float64(x), 32
		case float64:
			f = x
		}
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return writeJSONString(b, strconv.FormatFloat(f, 'g', -1, bits)) // JSON has no NaN or Infinity
		}
		b.WriteString(strconv.FormatFloat(f, 'g', -1, bits))
		return nil
	case variant.TimestampMicros, variant.TimestampMicrosNTZ, variant.TimestampNanos, variant.TimestampNanosNTZ:
		ts, ok := v.Value().(arrow.Timestamp)
		if !ok {
			return fmt.Errorf("invalid variant timestamp")
		}
		layout := "2006-01-02T15:04:05.999999"
		unit := arrow.Microsecond
		if t := v.Type(); t == variant.TimestampNanos || t == variant.TimestampNanosNTZ {
			layout, unit = "2006-01-02T15:04:05.999999999", arrow.Nanosecond
		}
		if t := v.Type(); t == variant.TimestampMicros || t == variant.TimestampNanos {
			layout += "Z07:00" // adjusted to UTC; without a zone the value is shown as stored
		}
		return writeJSONString(b, ts.ToTime(unit).UTC().Format(layout))
	case variant.Time:
		t, ok := v.Value().(arrow.Time64)
		if !ok {
			return fmt.Errorf("invalid variant time")
		}
		return writeJSONString(b, t.ToTime(arrow.Microsecond).UTC().Format("15:04:05.999999"))
	case variant.Date:
		d, ok := v.Value().(arrow.Date32)
		if !ok {
			return fmt.Errorf("invalid variant date")
		}
		return writeJSONString(b, d.FormattedString())
	}
	jb, err := json.Marshal(v.Value()) // null, booleans, integers, decimals, strings, binary (base64), UUIDs
	if err != nil {
		return err
	}
	b.Write(jb)
	return nil
}

func writeJSONString(b *bytes.Buffer, s string) error {
	jb, err := json.Marshal(s)
	if err != nil {
		return err
	}
	b.Write(jb)
	return nil
}
