package load

import (
	"fmt"
	"net/http"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/extensions"
	"github.com/apache/arrow-go/v18/parquet/variant"
)

// arrow-go 18.9's shredding writer (extensions.VariantBuilder, used by
// iceberg-go for write.parquet.shred-variants) writes an empty array that it
// shreds as a typed list wrongly: it appends two list entries for it
// (shreddedArrayBuilder.tryTyped calls Append(true) and then
// AppendEmptyValue), so the lists of every later row in the file belong to
// the wrong rows. Which arrays are shredded depends on the layout inferred
// for each file, so a shredded load refuses any variant value that holds an
// empty array, at any depth. Nothing is committed; the same load without
// shredding writes the values exactly. Remove this when arrow-go is fixed
// (apache/arrow-go#1754).

// guardShredEmptyArrays stops the batches at the first value of a shredded
// column that holds an empty array.
func guardShredEmptyArrays(cols []string, batches func(func(arrow.RecordBatch, error) bool)) func(func(arrow.RecordBatch, error) bool) {
	return func(yield func(arrow.RecordBatch, error) bool) {
		for rec, err := range batches {
			if err == nil {
				if err = shredEmptyArray(rec, cols); err != nil {
					rec.Release()
					yield(nil, err)
					return
				}
			}
			if !yield(rec, err) {
				return
			}
		}
	}
}

func shredEmptyArray(rec arrow.RecordBatch, cols []string) error {
	for _, col := range cols {
		idx := rec.Schema().FieldIndices(col)
		if len(idx) == 0 {
			continue
		}
		va, ok := rec.Column(idx[0]).(*extensions.VariantArray)
		if !ok {
			continue
		}
		for i := range va.Len() {
			if va.IsNull(i) {
				continue
			}
			v, err := va.Value(i)
			if err != nil {
				continue // the writer reports values it cannot read
			}
			if where, ok := emptyArrayPath(v, ""); ok {
				what := "the value is an empty array"
				if where != "" {
					what = fmt.Sprintf("%s is an empty array", where)
				}
				return newErr(http.StatusUnprocessableEntity, "LoadRejected",
					"column %q cannot be shredded: in one of its values %s, and the Parquet library this server uses (arrow-go 18.9) writes shredded empty arrays wrongly. Nothing was loaded; load the file again without \"Shred variant columns\"", col, what)
			}
		}
	}
	return nil
}

// emptyArrayPath returns the path of the first empty array in v ("" for v
// itself), such as tags or user.roles[].
func emptyArrayPath(v variant.Value, path string) (where string, found bool) {
	defer func() {
		if recover() != nil { // invalid type header: left to the writer
			where, found = "", false
		}
	}()
	switch v.Type() {
	case variant.Array:
		arr, ok := v.Value().(variant.ArrayValue)
		if !ok {
			return "", false
		}
		if arr.Len() == 0 {
			return path, true
		}
		for e := range arr.Values() {
			if p, ok := emptyArrayPath(e, path+"[]"); ok {
				return p, true
			}
		}
	case variant.Object:
		obj, ok := v.Value().(variant.ObjectValue)
		if !ok {
			return "", false
		}
		for k, f := range obj.Values() {
			p := k
			if path != "" {
				p = path + "." + k
			}
			if p, ok := emptyArrayPath(f, p); ok {
				return p, true
			}
		}
	}
	return "", false
}
