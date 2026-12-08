package source

import (
	"errors"
	"fmt"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/extensions"
	"github.com/apache/arrow-go/v18/parquet/variant"
	geoarrow "github.com/geoarrow/geoarrow-go"
)

// Parquet columns into variant, geometry and geography columns (mapping.go
// toVariant and toGeo say which).

type bytesValues interface{ Value(int) []byte }
type stringValues interface{ Value(int) string }

// jsonExtension is arrow-go's canonical JSON extension type (UTF-8 JSON
// text in a string column).
const jsonExtension = "arrow.json"

// toVariant copies a VARIANT column value by value (shredded or not; each
// value is checked by decoding it), or reads a string column as JSON.
func (c *arrConv) toVariant(src arrow.Array, dt arrow.DataType, col string) (out arrow.Array, err error) {
	b := array.NewBuilder(c.mem, dt)
	defer b.Release()
	b.Reserve(src.Len())
	switch s := src.(type) {
	case *extensions.VariantArray:
		for i := range s.Len() {
			if s.Storage().IsNull(i) {
				b.AppendNull()
				continue
			}
			v, err := checkedVariant(s, i)
			if err != nil {
				c.fail(i, col, "the variant value cannot be read: "+err.Error())
				b.AppendNull()
				continue
			}
			if err := appendVariant(b, v); err != nil {
				return nil, err
			}
		}
	case *array.String, *array.LargeString, *array.StringView, *array.Binary, *array.LargeBinary, *array.BinaryView:
		// Strings, and binary columns the file annotates as JSON (pqSchema
		// types them string).
		text := func(i int) string {
			if sv, ok := s.(stringValues); ok {
				return sv.Value(i)
			}
			return string(s.(bytesValues).Value(i))
		}
		for i := range src.Len() {
			if src.IsNull(i) {
				b.AppendNull()
				continue
			}
			text := text(i)
			v, err := variantFromJSON(text)
			switch {
			case errors.Is(err, errJSONNull):
				b.AppendNull()
			case err != nil:
				c.fail(i, col, badValue(text, err.Error()).Error())
				b.AppendNull()
			default:
				if err := appendVariant(b, v); err != nil {
					return nil, err
				}
			}
		}
	default:
		return nil, fmt.Errorf("%w: column `%s` (%s) cannot be loaded into a variant column", ErrMapping, col, src.DataType())
	}
	return b.NewArray(), nil
}

// checkedVariant reads value i and walks it whole (as JSON), so a malformed
// value from an untrusted file is a row error rather than written as is.
func checkedVariant(s *extensions.VariantArray, i int) (v variant.Value, err error) {
	defer func() {
		if r := recover(); r != nil {
			v, err = variant.Value{}, fmt.Errorf("malformed value")
		}
	}()
	if v, err = s.Value(i); err != nil {
		return variant.Value{}, err
	}
	if _, err := VariantJSON(v); err != nil { // not arrow-go's MarshalJSON: it refuses NaN and ±Inf
		return variant.Value{}, err
	}
	return v, nil
}

// toGeo copies WKB values (a GEOMETRY/GEOGRAPHY column or plain binary),
// checking each, or reads a string column as WKT, hex WKB or GeoJSON.
func (c *arrConv) toGeo(src arrow.Array, dt arrow.DataType, col string) (arrow.Array, error) {
	if ext, ok := src.(array.ExtensionArray); ok {
		if ext.ExtensionType().ExtensionName() != geoarrow.ExtensionNameWKB {
			return nil, fmt.Errorf("%w: column `%s` (%s) cannot be loaded into a geometry column", ErrMapping, col, src.DataType())
		}
		src = ext.Storage()
	}
	b := array.NewBuilder(c.mem, dt)
	defer b.Release()
	b.Reserve(src.Len())
	var get func(i int) ([]byte, string, error)
	switch s := src.(type) {
	case *array.String, *array.LargeString, *array.StringView:
		sv := s.(stringValues)
		get = func(i int) ([]byte, string, error) {
			t := sv.Value(i)
			w, err := geoFromText(t, c.enc)
			return w, quoteValue(t), err
		}
	case *array.Binary, *array.LargeBinary, *array.BinaryView:
		bv := s.(bytesValues)
		get = func(i int) ([]byte, string, error) {
			raw := bv.Value(i)
			w, err := normalizeWKB(raw)
			return w, fmt.Sprintf("a %d-byte value", len(raw)), err
		}
	default:
		return nil, fmt.Errorf("%w: column `%s` (%s) cannot be loaded into a geometry column", ErrMapping, col, src.DataType())
	}
	for i := range src.Len() {
		if src.IsNull(i) {
			b.AppendNull()
			continue
		}
		w, what, err := get(i)
		if err != nil {
			c.fail(i, col, what+" "+err.Error())
			b.AppendNull()
			continue
		}
		if err := appendWKB(b, w); err != nil {
			return nil, err
		}
	}
	return b.NewArray(), nil
}
