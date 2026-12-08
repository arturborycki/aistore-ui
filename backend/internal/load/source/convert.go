package source

import (
	"errors"
	"fmt"
	"math"
	"strconv"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/extensions"
	"github.com/apache/iceberg-go"
)

// valueError is a user-facing message about one value.
type valueError string

func (e valueError) Error() string { return string(e) }

func badValue(s, why string) error { return valueError(quoteValue(s) + " " + why) }

// textConv appends the value written as text s to b (the builder of the
// target column's Arrow type).
type textConv func(b array.Builder, s string) error

// textConverter returns how text becomes a value of type t, or an error for
// types that cannot be loaded from text.
func textConverter(t iceberg.Type, cfg *csvConfig) (textConv, error) {
	return textConverterEnc(t, cfg, GeoAuto)
}

// textConverterEnc is textConverter with the geometry encoding of the
// column (ColumnMapping.Encoding; geometry and geography columns only).
func textConverterEnc(t iceberg.Type, cfg *csvConfig, enc string) (textConv, error) {
	dateLayout := ""
	if cfg != nil {
		dateLayout = cfg.dateFormat
	}
	switch t := t.(type) {
	case iceberg.StringType:
		return func(b array.Builder, s string) error {
			b.(*array.StringBuilder).Append(s)
			return nil
		}, nil
	case iceberg.BooleanType:
		return func(b array.Builder, s string) error {
			v, ok := parseBool(s)
			if !ok {
				return badValue(s, "is not a boolean (true/false, yes/no, 1/0)")
			}
			b.(*array.BooleanBuilder).Append(v)
			return nil
		}, nil
	case iceberg.Int32Type:
		return func(b array.Builder, s string) error {
			v, err := strconv.ParseInt(s, 10, 32)
			if err != nil {
				return intError(s, err, "int")
			}
			b.(*array.Int32Builder).Append(int32(v))
			return nil
		}, nil
	case iceberg.Int64Type:
		return func(b array.Builder, s string) error {
			v, err := strconv.ParseInt(s, 10, 64)
			if err != nil {
				return intError(s, err, "long")
			}
			b.(*array.Int64Builder).Append(v)
			return nil
		}, nil
	case iceberg.Float32Type:
		return func(b array.Builder, s string) error {
			v, err := strconv.ParseFloat(s, 32)
			if err != nil {
				return floatError(s, err, "float")
			}
			b.(*array.Float32Builder).Append(float32(v))
			return nil
		}, nil
	case iceberg.Float64Type:
		return func(b array.Builder, s string) error {
			v, err := strconv.ParseFloat(s, 64)
			if err != nil {
				return floatError(s, err, "double")
			}
			b.(*array.Float64Builder).Append(v)
			return nil
		}, nil
	case iceberg.DecimalType:
		p, sc := t.Precision(), t.Scale()
		return func(b array.Builder, s string) error {
			n, why := parseDecimal(s, p, sc)
			if why != "" {
				return badValue(s, why)
			}
			b.(*array.Decimal128Builder).Append(n)
			return nil
		}, nil
	case iceberg.DateType:
		return func(b array.Builder, s string) error {
			d, ok := parseDateText(s, dateLayout)
			if !ok || d < math.MinInt32 || d > math.MaxInt32 {
				return badValue(s, "is not a date"+layoutHint(dateLayout, "YYYY-MM-DD"))
			}
			b.(*array.Date32Builder).Append(arrow.Date32(d))
			return nil
		}, nil
	case iceberg.TimeType:
		return func(b array.Builder, s string) error {
			v, ok := parseTimeOfDay(s)
			if !ok {
				return badValue(s, "is not a time of day (HH:MM:SS)")
			}
			b.(*array.Time64Builder).Append(arrow.Time64(v))
			return nil
		}, nil
	case iceberg.TimestampType, iceberg.TimestampTzType:
		return func(b array.Builder, s string) error {
			v, ok := parseTimestampText(s, cfg)
			if !ok {
				return badValue(s, "is not a timestamp"+layoutHint(tsLayout(cfg), "YYYY-MM-DDTHH:MM:SS"))
			}
			b.(*array.TimestampBuilder).Append(arrow.Timestamp(v.micros()))
			return nil
		}, nil
	case iceberg.TimestampNsType, iceberg.TimestampTzNsType:
		return func(b array.Builder, s string) error {
			v, ok := parseTimestampText(s, cfg)
			if !ok {
				return badValue(s, "is not a timestamp"+layoutHint(tsLayout(cfg), "YYYY-MM-DDTHH:MM:SS"))
			}
			ns, ok := v.nanosSinceEpoch()
			if !ok {
				return badValue(s, "is outside the nanosecond timestamp range (1677-2262)")
			}
			b.(*array.TimestampBuilder).Append(arrow.Timestamp(ns))
			return nil
		}, nil
	case iceberg.UUIDType:
		return func(b array.Builder, s string) error {
			u, ok := parseUUID(s)
			if !ok {
				return badValue(s, "is not a UUID")
			}
			b.(*extensions.UUIDBuilder).AppendBytes(u)
			return nil
		}, nil
	case iceberg.BinaryType:
		return func(b array.Builder, s string) error {
			b.(*array.BinaryBuilder).Append([]byte(s))
			return nil
		}, nil
	case iceberg.FixedType:
		n := t.Len()
		return func(b array.Builder, s string) error {
			if len(s) != n {
				return badValue(s, fmt.Sprintf("is %d bytes long; the column holds exactly %d", len(s), n))
			}
			b.(*array.FixedSizeBinaryBuilder).Append([]byte(s))
			return nil
		}, nil
	case iceberg.UnknownType:
		return func(b array.Builder, s string) error {
			return badValue(s, "cannot be stored: the column's type is unknown (retype it first)")
		}, nil
	case iceberg.VariantType:
		return func(b array.Builder, s string) error {
			v, err := variantFromJSON(s)
			if errors.Is(err, errJSONNull) {
				b.AppendNull()
				return nil
			}
			if err != nil {
				return badValue(s, err.Error())
			}
			return appendVariant(b, v)
		}, nil
	case iceberg.GeometryType, iceberg.GeographyType:
		if !ValidGeoEncoding(enc) {
			return nil, fmt.Errorf("%w: unknown geometry encoding %q", ErrMapping, enc)
		}
		return func(b array.Builder, s string) error {
			w, err := geoFromText(s, enc)
			if err != nil {
				return badValue(s, err.Error())
			}
			return appendWKB(b, w)
		}, nil
	}
	return nil, fmt.Errorf("%w: a %s column cannot be loaded from text", ErrMapping, t)
}

func tsLayout(cfg *csvConfig) string {
	if cfg == nil {
		return ""
	}
	return cfg.tsFormat
}

func layoutHint(layout, iso string) string {
	if layout != "" {
		return " in the format " + strconv.Quote(layout)
	}
	return " (expected " + iso + ")"
}

func intError(s string, err error, typ string) error {
	if errors.Is(err, strconv.ErrRange) {
		return badValue(s, "is out of range for "+typ)
	}
	return badValue(s, "is not a whole number")
}

func floatError(s string, err error, typ string) error {
	if errors.Is(err, strconv.ErrRange) {
		return badValue(s, "is out of range for "+typ)
	}
	return badValue(s, "is not a number")
}
