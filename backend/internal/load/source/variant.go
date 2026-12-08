package source

import (
	"encoding/json"
	"errors"
	"fmt"
	"unicode/utf8"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/extensions"
	"github.com/apache/arrow-go/v18/parquet/variant"
)

// Variant values (Iceberg v3, docs/DATA_LOADING.md §4.4) are read from JSON:
// a CSV field or Excel cell holding a JSON document, an NDJSON value of any
// kind, or a Parquet string column of JSON text. Parquet VARIANT columns are
// copied value by value. arrow-go's Variant encoder writes them: JSON
// integers become integers, other numbers decimals when they fit 38 digits
// (doubles otherwise), and a key repeated in one object keeps its last
// value, as the NDJSON reader does. A JSON null at the top level is SQL
// NULL; nested nulls stay Variant nulls.

// maxVariantDepth bounds the nesting of one JSON value read as a variant
// (arrow-go's JSON reader recurses per level).
const maxVariantDepth = 64

var errJSONNull = errors.New("null")

// variantFromJSON encodes JSON text as a Variant. It returns errJSONNull
// for a top-level JSON null.
func variantFromJSON(text string) (v variant.Value, err error) {
	defer func() {
		if r := recover(); r != nil {
			v, err = variant.Value{}, errors.New("cannot be stored as a variant")
		}
	}()
	if !utf8.ValidString(text) {
		return variant.Value{}, errors.New("is not valid UTF-8 text")
	}
	if !json.Valid([]byte(text)) {
		return variant.Value{}, errors.New(jsonProblem(text))
	}
	if d := jsonDepth(text); d > maxVariantDepth {
		return variant.Value{}, fmt.Errorf("nests JSON values more than %d levels deep", maxVariantDepth)
	}
	v, err = variant.ParseJSON(text, true)
	if err != nil {
		return variant.Value{}, fmt.Errorf("cannot be stored as a variant (%v)", err)
	}
	if v.Type() == variant.Null {
		return variant.Value{}, errJSONNull
	}
	return v, nil
}

// appendVariant appends v to the builder of a variant column.
func appendVariant(b array.Builder, v variant.Value) error {
	vb, ok := b.(*extensions.VariantBuilder)
	if !ok {
		return fmt.Errorf("%w: unexpected builder %T for a variant column", ErrMapping, b)
	}
	vb.Append(v)
	return nil
}

// jsonProblem describes why text is not JSON, following the quoted value.
func jsonProblem(text string) string {
	var raw json.RawMessage
	err := json.Unmarshal([]byte(text), &raw)
	var se *json.SyntaxError
	if errors.As(err, &se) {
		return fmt.Sprintf("is not valid JSON (%s at byte %d); text values must be quoted", se.Error(), se.Offset)
	}
	return "is not valid JSON; text values must be quoted"
}

// jsonDepth is the deepest nesting of objects and arrays in valid JSON.
func jsonDepth(text string) int {
	depth, deepest := 0, 0
	inStr, esc := false, false
	for i := range len(text) {
		c := text[i]
		switch {
		case inStr:
			switch {
			case esc:
				esc = false
			case c == '\\':
				esc = true
			case c == '"':
				inStr = false
			}
		case c == '"':
			inStr = true
		case c == '{' || c == '[':
			depth++
			deepest = max(deepest, depth)
		case c == '}' || c == ']':
			depth--
		}
	}
	return deepest
}

// jsonText is v written as JSON (for a variant): strings quoted, objects
// and arrays as in the file.
func (v *jval) jsonText() string {
	switch v.kind {
	case jString:
		b, _ := json.Marshal(v.s)
		return string(b)
	case jObject, jArray:
		return string(v.raw)
	case jNull:
		return "null"
	}
	return v.text()
}
