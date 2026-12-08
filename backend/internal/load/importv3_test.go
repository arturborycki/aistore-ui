package load

import (
	"bytes"
	"math"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/arrow-go/v18/parquet"
	"github.com/apache/arrow-go/v18/parquet/file"
	"github.com/apache/arrow-go/v18/parquet/metadata"
	"github.com/apache/arrow-go/v18/parquet/pqarrow"
	"github.com/apache/arrow-go/v18/parquet/schema"
	"github.com/apache/iceberg-go"
	geoarrow "github.com/geoarrow/geoarrow-go"
	"github.com/twpayne/go-geom/encoding/wkb"
	"github.com/twpayne/go-geom/encoding/wkbcommon"
	"github.com/twpayne/go-geom/encoding/wkt"
)

// ---------------------------------------------------------------- schema nodes

var (
	pqReq = parquet.Repetitions.Required
	pqOpt = parquet.Repetitions.Optional
	pqRep = parquet.Repetitions.Repeated
)

func leafNode(name string, rep parquet.Repetition, phys parquet.Type, lt schema.LogicalType, id int32) schema.Node {
	n := 0
	if phys == parquet.Types.FixedLenByteArray {
		n = 16
	}
	return schema.MustPrimitive(schema.NewPrimitiveNodeLogical(name, rep, lt, phys, n, id))
}

func bin(name string, rep parquet.Repetition) schema.Node {
	return leafNode(name, rep, parquet.Types.ByteArray, nil, -1)
}

func group(name string, rep parquet.Repetition, lt schema.LogicalType, id int32, fields ...schema.Node) schema.Node {
	return schema.MustGroup(schema.NewGroupNodeLogical(name, rep, fields, lt, id))
}

func variantGroup(id int32, fields ...schema.Node) schema.Node {
	return group("doc", pqOpt, schema.VariantLogicalType{}, id, fields...)
}

// shreddedField is a shredded object field or array element: optional
// value and typed_value.
func shreddedField(name string, rep parquet.Repetition, typed schema.Node) schema.Node {
	return group(name, rep, nil, -1, bin("value", pqOpt), typed)
}

func shreddedList(elem schema.Node) schema.Node {
	return group("typed_value", pqOpt, schema.NewListLogicalType(), -1, group("list", pqRep, nil, -1, elem))
}

// checkNodes runs the import check of a file with the given top-level
// fields against table.
func checkNodes(table *iceberg.Schema, props iceberg.Properties, fields ...schema.Node) (string, []v3Column) {
	return checkNodesKV(table, props, nil, fields...)
}

// checkNodesKV is checkNodes for a file with key-value metadata kv.
func checkNodesKV(table *iceberg.Schema, props iceberg.Properties, kv metadata.KeyValueMetadata, fields ...schema.Node) (string, []v3Column) {
	root := schema.MustGroup(schema.NewGroupNode("schema", pqReq, fields, -1))
	_, problems, _, v3 := checkImportSchema(schema.NewSchema(root), kv, table, table.NameMapping(), props)
	var out []string
	for _, p := range problems {
		out = append(out, p.Column+": "+p.Message)
	}
	return strings.Join(out, "; "), v3
}

func variantTable() *iceberg.Schema {
	return iceberg.NewSchema(0,
		iceberg.NestedField{ID: 1, Name: "id", Type: iceberg.PrimitiveTypes.Int64, Required: true},
		iceberg.NestedField{ID: 2, Name: "doc", Type: iceberg.VariantType{}},
	)
}

// TestImportVariantLayouts: VARIANT groups against VariantEncoding.md and
// VariantShredding.md, and how their field ids count.
func TestImportVariantLayouts(t *testing.T) {
	tbl := variantTable()
	id := leafNode("id", pqReq, parquet.Types.Int64, nil, 1)
	i64 := func(name string) schema.Node { return leafNode(name, pqOpt, parquet.Types.Int64, nil, -1) }
	str := leafNode("typed_value", pqOpt, parquet.Types.ByteArray, schema.StringLogicalType{}, -1)
	ok := map[string]schema.Node{
		"unshredded":          variantGroup(2, bin("metadata", pqReq), bin("value", pqReq)),
		"fields in any order": variantGroup(2, bin("value", pqReq), bin("metadata", pqReq)),
		"shredded primitive":  variantGroup(2, bin("metadata", pqReq), bin("value", pqOpt), i64("typed_value")),
		"typed_value alone":   variantGroup(2, bin("metadata", pqReq), str),
		"shredded object": variantGroup(2, bin("metadata", pqReq), bin("value", pqOpt),
			group("typed_value", pqOpt, nil, -1,
				shreddedField("a", pqReq, i64("typed_value")),
				group("b", pqReq, nil, -1, bin("value", pqOpt)),
				group("c", pqReq, nil, -1, str))),
		"shredded array of objects": variantGroup(2, bin("metadata", pqReq), bin("value", pqOpt),
			shreddedList(shreddedField("element", pqReq,
				group("typed_value", pqOpt, nil, -1, shreddedField("ts", pqReq,
					leafNode("typed_value", pqOpt, parquet.Types.Int64, schema.NewTimestampLogicalType(true, schema.TimeUnitNanos), -1)))))),
		"every primitive": variantGroup(2, bin("metadata", pqReq), bin("value", pqOpt),
			group("typed_value", pqOpt, nil, -1,
				shreddedField("bool", pqReq, leafNode("typed_value", pqOpt, parquet.Types.Boolean, nil, -1)),
				shreddedField("i8", pqReq, leafNode("typed_value", pqOpt, parquet.Types.Int32, schema.NewIntLogicalType(8, true), -1)),
				shreddedField("i16", pqReq, leafNode("typed_value", pqOpt, parquet.Types.Int32, schema.NewIntLogicalType(16, true), -1)),
				shreddedField("i32", pqReq, leafNode("typed_value", pqOpt, parquet.Types.Int32, nil, -1)),
				shreddedField("f", pqReq, leafNode("typed_value", pqOpt, parquet.Types.Float, nil, -1)),
				shreddedField("d", pqReq, leafNode("typed_value", pqOpt, parquet.Types.Double, nil, -1)),
				shreddedField("dec4", pqReq, leafNode("typed_value", pqOpt, parquet.Types.Int32, schema.NewDecimalLogicalType(9, 2), -1)),
				shreddedField("dec8", pqReq, leafNode("typed_value", pqOpt, parquet.Types.Int64, schema.NewDecimalLogicalType(18, 2), -1)),
				shreddedField("dec16", pqReq, leafNode("typed_value", pqOpt, parquet.Types.FixedLenByteArray, schema.NewDecimalLogicalType(38, 2), -1)),
				shreddedField("date", pqReq, leafNode("typed_value", pqOpt, parquet.Types.Int32, schema.DateLogicalType{}, -1)),
				shreddedField("time", pqReq, leafNode("typed_value", pqOpt, parquet.Types.Int64, schema.NewTimeLogicalType(false, schema.TimeUnitMicros), -1)),
				shreddedField("ts", pqReq, leafNode("typed_value", pqOpt, parquet.Types.Int64, schema.NewTimestampLogicalType(false, schema.TimeUnitMicros), -1)),
				shreddedField("bin", pqReq, bin("typed_value", pqOpt)),
				shreddedField("uuid", pqReq, leafNode("typed_value", pqOpt, parquet.Types.FixedLenByteArray, schema.UUIDLogicalType{}, -1)))),
	}
	for name, doc := range ok {
		t.Run(name, func(t *testing.T) {
			probs, v3 := checkNodes(tbl, nil, id, doc)
			if probs != "" {
				t.Fatal(probs)
			}
			if len(v3) != 1 || v3[0].id != 2 || v3[0].kind != v3Variant || v3[0].path.String() != "doc" {
				t.Fatalf("v3 columns: %+v", v3)
			}
		})
	}

	bad := []struct {
		name string
		doc  schema.Node
		want string
	}{
		{"string", leafNode("doc", pqOpt, parquet.Types.ByteArray, schema.StringLogicalType{}, 2),
			"doc: is BYTE_ARRAY STRING in the file, which a variant column cannot read without rewriting the file; a variant column reads a VARIANT group (metadata and value); Load data reads JSON text"},
		{"no metadata", variantGroup(2, bin("value", pqReq)), "doc: is a variant group without its metadata field"},
		{"metadata optional", variantGroup(2, bin("metadata", pqOpt), bin("value", pqReq)),
			"doc.metadata: is an optional BYTE_ARRAY in the file; a variant's metadata must be a required BYTE_ARRAY"},
		{"metadata string", variantGroup(2, leafNode("metadata", pqReq, parquet.Types.ByteArray, schema.StringLogicalType{}, -1), bin("value", pqReq)),
			"doc.metadata: is a required BYTE_ARRAY STRING"},
		{"metadata alone", variantGroup(2, bin("metadata", pqReq)), "doc: is a variant group with neither value nor typed_value"},
		{"extra field", variantGroup(2, bin("metadata", pqReq), bin("value", pqReq), bin("extra", pqOpt)),
			"doc.extra: is not a field a variant may have here (only metadata, value, typed_value"},
		{"duplicate", variantGroup(2, bin("metadata", pqReq), bin("value", pqReq), bin("value", pqReq)), "doc.value: appears twice"},
		{"value int", variantGroup(2, bin("metadata", pqReq), leafNode("value", pqReq, parquet.Types.Int64, nil, -1)),
			"doc.value: is INT64 in the file; a variant's value must be a BYTE_ARRAY"},
		// VariantEncoding.md: value is required for unshredded values.
		{"value optional when unshredded", variantGroup(2, bin("metadata", pqReq), bin("value", pqOpt)),
			"doc.value: is optional, but an unshredded variant's value (no typed_value) must be required (Parquet Variant spec)"},
		{"value required when shredded", variantGroup(2, bin("metadata", pqReq), bin("value", pqReq), i64("typed_value")),
			"doc.value: is required, but a shredded variant's value must be optional"},
		{"typed_value required", variantGroup(2, bin("metadata", pqReq), bin("value", pqOpt), leafNode("typed_value", pqReq, parquet.Types.Int64, nil, -1)),
			"doc.typed_value: is required; a shredded variant's typed_value must be optional"},
		{"unsigned", variantGroup(2, bin("metadata", pqReq), bin("value", pqOpt), leafNode("typed_value", pqOpt, parquet.Types.Int32, schema.NewIntLogicalType(32, false), -1)),
			"doc.typed_value: is INT32 INT(32, unsigned), which is not a type a variant may be shredded as"},
		{"int96", variantGroup(2, bin("metadata", pqReq), bin("value", pqOpt), leafNode("typed_value", pqOpt, parquet.Types.Int96, nil, -1)),
			"doc.typed_value: is INT96, which is not a type"},
		{"time millis", variantGroup(2, bin("metadata", pqReq), bin("value", pqOpt), leafNode("typed_value", pqOpt, parquet.Types.Int32, schema.NewTimeLogicalType(false, schema.TimeUnitMillis), -1)),
			"doc.typed_value: is INT32 TIME(MILLIS), which is not a type"},
		{"timestamp millis", variantGroup(2, bin("metadata", pqReq), bin("value", pqOpt), leafNode("typed_value", pqOpt, parquet.Types.Int64, schema.NewTimestampLogicalType(true, schema.TimeUnitMillis), -1)),
			"doc.typed_value: is INT64 TIMESTAMP(MILLIS, UTC), which is not a type"},
		{"json", variantGroup(2, bin("metadata", pqReq), bin("value", pqOpt), leafNode("typed_value", pqOpt, parquet.Types.ByteArray, schema.JSONLogicalType{}, -1)),
			"doc.typed_value: is BYTE_ARRAY JSON, which is not a type"},
		{"object field optional", variantGroup(2, bin("metadata", pqReq), bin("value", pqOpt),
			group("typed_value", pqOpt, nil, -1, shreddedField("a", pqOpt, i64("typed_value")))),
			"doc.typed_value.a: is an optional group (struct); each field of a shredded object must be a required group of value and typed_value"},
		{"object field primitive", variantGroup(2, bin("metadata", pqReq), bin("value", pqOpt),
			group("typed_value", pqOpt, nil, -1, leafNode("a", pqReq, parquet.Types.Int64, nil, -1))),
			"doc.typed_value.a: is a required INT64; each field of a shredded object must be a required group"},
		{"object field extra", variantGroup(2, bin("metadata", pqReq), bin("value", pqOpt),
			group("typed_value", pqOpt, nil, -1, group("a", pqReq, nil, -1, bin("value", pqOpt), i64("typed_value"), bin("other", pqOpt)))),
			"doc.typed_value.a.other: is not a field a variant may have here (only value, typed_value"},
		{"object field empty value", variantGroup(2, bin("metadata", pqReq), bin("value", pqOpt),
			group("typed_value", pqOpt, nil, -1, group("a", pqReq, nil, -1, bin("value", pqReq)))),
			"doc.typed_value.a.value: is a required BYTE_ARRAY; a shredded field's value must be an optional BYTE_ARRAY"},
		{"object field duplicate", variantGroup(2, bin("metadata", pqReq), bin("value", pqOpt),
			group("typed_value", pqOpt, nil, -1, shreddedField("a", pqReq, i64("typed_value")), shreddedField("a", pqReq, i64("typed_value")))),
			"doc.typed_value.a: appears twice in the shredded object"},
		{"nested bad type", variantGroup(2, bin("metadata", pqReq), bin("value", pqOpt),
			group("typed_value", pqOpt, nil, -1, shreddedField("a", pqReq, leafNode("typed_value", pqOpt, parquet.Types.Int32, schema.NewIntLogicalType(8, false), -1)))),
			"doc.typed_value.a.typed_value: is INT32 INT(8, unsigned), which is not a type"},
		{"map", variantGroup(2, bin("metadata", pqReq), bin("value", pqOpt),
			group("typed_value", pqOpt, schema.MapLogicalType{}, -1, group("key_value", pqRep, nil, -1, bin("key", pqReq), bin("value", pqOpt)))),
			"doc.typed_value: is a map; a variant's typed_value may be a primitive, a LIST (array) or a group without annotation (object)"},
		{"two-level list", variantGroup(2, bin("metadata", pqReq), bin("value", pqOpt),
			group("typed_value", pqOpt, schema.NewListLogicalType(), -1, group("array", pqRep, nil, -1, bin("value", pqOpt), i64("typed_value")))),
			"doc.typed_value: uses a LIST layout other than the standard 3-level one"},
		{"list element optional", variantGroup(2, bin("metadata", pqReq), bin("value", pqOpt), shreddedList(shreddedField("element", pqOpt, i64("typed_value")))),
			"doc.typed_value.list.element: is an optional group (struct); a shredded array's element must be a required group of value and typed_value"},
		{"list element primitive", variantGroup(2, bin("metadata", pqReq), bin("value", pqOpt), shreddedList(leafNode("element", pqReq, parquet.Types.Int64, nil, -1))),
			"doc.typed_value.list.element: is a required INT64; a shredded array's element must be a required group"},
		{"list element neither", variantGroup(2, bin("metadata", pqReq), bin("value", pqOpt), shreddedList(group("element", pqReq, nil, -1, bin("x", pqOpt)))),
			"doc.typed_value.list.element.x: is not a field a variant may have here"},
	}
	for _, c := range bad {
		t.Run(c.name, func(t *testing.T) {
			probs, v3 := checkNodes(tbl, nil, id, c.doc)
			if !strings.Contains(probs, c.want) {
				t.Fatalf("problems:\n%s\nwant:\n%s", probs, c.want)
			}
			if v3 != nil {
				t.Fatalf("v3 columns of a refused file: %+v", v3)
			}
		})
	}

	// Field ids: the variant group carries one, its fields none. Ids
	// inside the group are not counted either way.
	withInner := variantGroup(2, leafNode("metadata", pqReq, parquet.Types.ByteArray, nil, 7), bin("value", pqReq))
	if probs, _ := checkNodes(tbl, nil, id, withInner); probs != "" {
		t.Errorf("ids inside the variant: %s", probs)
	}
	if probs, _ := checkNodes(tbl, nil, id, variantGroup(-1, bin("metadata", pqReq), bin("value", pqReq))); !strings.Contains(probs, "ids on 1 of its 2 fields") {
		t.Errorf("variant without id: %s", probs)
	}
	byName, _ := checkNodes(tbl, nil, leafNode("id", pqReq, parquet.Types.Int64, nil, -1), variantGroup(-1, bin("metadata", pqReq), bin("value", pqReq)))
	if byName != "" {
		t.Errorf("by name: %s", byName)
	}
	// A group of metadata and value without the annotation is a struct
	// (its fields count as fields for ids): matched by name, it is refused.
	noAnn, _ := checkNodes(tbl, nil, leafNode("id", pqReq, parquet.Types.Int64, nil, -1), group("doc", pqOpt, nil, -1, bin("metadata", pqReq), bin("value", pqReq)))
	if !strings.Contains(noAnn, "doc: is a group of metadata and value without the VARIANT annotation, which readers do not read as a variant") {
		t.Errorf("no annotation: %s", noAnn)
	}
	// A variant where the table has a struct, and the other way round.
	st := iceberg.NewSchema(0, iceberg.NestedField{ID: 1, Name: "id", Type: iceberg.PrimitiveTypes.Int64, Required: true},
		iceberg.NestedField{ID: 2, Name: "doc", Type: &iceberg.StructType{FieldList: []iceberg.NestedField{{ID: 3, Name: "metadata", Type: iceberg.PrimitiveTypes.Binary}}}})
	if probs, _ := checkNodes(st, nil, id, variantGroup(2, bin("metadata", pqReq), bin("value", pqReq))); !strings.Contains(probs, "doc: is a VARIANT group in the file, which a struct column cannot read without rewriting the file; it needs a variant column (format version 3)") {
		t.Errorf("variant into struct: %s", probs)
	}
	strTable := iceberg.NewSchema(0, iceberg.NestedField{ID: 1, Name: "id", Type: iceberg.PrimitiveTypes.Int64, Required: true},
		iceberg.NestedField{ID: 2, Name: "doc", Type: iceberg.PrimitiveTypes.String})
	if probs, _ := checkNodes(strTable, nil, id, variantGroup(2, bin("metadata", pqReq), bin("value", pqReq))); probs != "doc: is a VARIANT group in the file, which a string column cannot read without rewriting the file; it needs a variant column (format version 3)" {
		t.Errorf("variant into string: %s", probs)
	}

	// Variant layout problems end with one hint per file, however many
	// variant columns have them.
	two := iceberg.NewSchema(0, iceberg.NestedField{ID: 1, Name: "id", Type: iceberg.PrimitiveTypes.Int64, Required: true},
		iceberg.NestedField{ID: 2, Name: "doc", Type: iceberg.VariantType{}}, iceberg.NestedField{ID: 3, Name: "doc2", Type: iceberg.VariantType{}})
	probs, _ := checkNodes(two, nil, id, variantGroup(2, bin("metadata", pqOpt), bin("value", pqReq)),
		group("doc2", pqOpt, schema.VariantLogicalType{}, 3, bin("metadata", pqReq), bin("value", pqReq), bin("extra", pqOpt)))
	const hint = ": The file's writer produced a variant layout the Parquet spec does not allow. Fix the writer, or try Load data, which reads the values and writes a new file when it can read them."
	if strings.Count(probs, hint) != 1 || !strings.HasSuffix(probs, hint) || !strings.Contains(probs, "doc.metadata:") || !strings.Contains(probs, "doc2.extra:") {
		t.Errorf("hint: %s", probs)
	}
	if probs, _ := checkNodes(tbl, nil, id, variantGroup(2, bin("metadata", pqReq), bin("value", pqReq))); strings.Contains(probs, hint) || probs != "" {
		t.Errorf("sound variant: %s", probs)
	}
}

// TestImportGeoTypes: GEOMETRY and GEOGRAPHY columns against the table's
// type, CRS and edges, with the CRS spellings writers use.
func TestImportGeoTypes(t *testing.T) {
	geog := func(crs, alg string) iceberg.Type {
		g, err := iceberg.GeographyTypeOf(crs, alg)
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	geom := func(crs string) iceberg.Type {
		g, err := iceberg.GeometryTypeOf(crs)
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	projjson := `{"type": "ProjectedCRS", "name": "WGS 84 / Pseudo-Mercator", "id": {"authority": "EPSG", "code": 3857}}`
	props := iceberg.Properties{"mercator": projjson}
	gm := func(crs string) schema.LogicalType { return schema.GeometryLogicalType{Crs: crs} }
	gg := func(crs string, alg schema.GeographyEdgeInterpolationAlgorithm) schema.LogicalType {
		return schema.GeographyLogicalType{Crs: crs, Algorithm: alg}
	}
	cases := []struct {
		name  string
		table iceberg.Type
		file  schema.Node
		want  string // "" fits
	}{
		{"default, no CRS", iceberg.GeometryType{}, leafNode("g", pqOpt, parquet.Types.ByteArray, gm(""), 2), ""},
		{"default spelled out", iceberg.GeometryType{}, leafNode("g", pqOpt, parquet.Types.ByteArray, gm("OGC:CRS84"), 2), ""},
		{"srid", geom("srid:4326"), leafNode("g", pqOpt, parquet.Types.ByteArray, gm("srid:4326"), 2), ""},
		{"authority code", geom("EPSG:3857"), leafNode("g", pqOpt, parquet.Types.ByteArray, gm("EPSG:3857"), 2), ""},
		// iceberg-go writes EPSG:4326 as the default; Iceberg's Java writer
		// writes the column's CRS as it is.
		{"EPSG:4326 as written by iceberg-go", geom("EPSG:4326"), leafNode("g", pqOpt, parquet.Types.ByteArray, gm(""), 2), ""},
		{"EPSG:4326 as is", geom("EPSG:4326"), leafNode("g", pqOpt, parquet.Types.ByteArray, gm("EPSG:4326"), 2), ""},
		{"projjson inline", geom("projjson:mercator"), leafNode("g", pqOpt, parquet.Types.ByteArray,
			gm(`{"type":"ProjectedCRS","name":"WGS 84 / Pseudo-Mercator","id":{"authority":"EPSG","code":3857}}`), 2), ""},
		// A "projjson:<key>" CRS in a file names the file's key-value
		// metadata entry holding the document (kv below).
		{"projjson in the file's metadata", geom("projjson:mercator"), leafNode("g", pqOpt, parquet.Types.ByteArray, gm("projjson:crs_doc"), 2), ""},
		{"geography defaults", iceberg.GeographyType{}, leafNode("g", pqOpt, parquet.Types.ByteArray, gg("", ""), 2), ""},
		{"geography spherical spelled out", iceberg.GeographyType{}, leafNode("g", pqOpt, parquet.Types.ByteArray, gg("OGC:CRS84", schema.GeographyEdgeSpherical), 2), ""},
		{"geography karney", geog("srid:4326", "karney"), leafNode("g", pqOpt, parquet.Types.ByteArray, gg("srid:4326", schema.GeographyEdgeKarney), 2), ""},

		{"plain binary", iceberg.GeometryType{}, bin("g", pqOpt),
			"g: is BYTE_ARRAY in the file without the GEOMETRY annotation, so readers do not read its bytes as geometry values"},
		{"plain binary geography", iceberg.GeographyType{}, bin("g", pqOpt), "without the GEOGRAPHY annotation"},
		{"string", iceberg.GeometryType{}, leafNode("g", pqOpt, parquet.Types.ByteArray, schema.StringLogicalType{}, 2),
			"g: is BYTE_ARRAY STRING in the file, which a geometry column cannot read without rewriting the file; Load data reads WKT"},
		{"other CRS", iceberg.GeometryType{}, leafNode("g", pqOpt, parquet.Types.ByteArray, gm("srid:3857"), 2),
			"g: has CRS srid:3857 in the file, but the table column is geometry and expects no CRS (OGC:CRS84, the default). " +
				"Values are not reprojected, so readers would place them in the wrong coordinate system. Reproject the data first, or add the file to a table whose column has this CRS."},
		{"other srid", geom("srid:3857"), leafNode("g", pqOpt, parquet.Types.ByteArray, gm("srid:4326"), 2),
			"g: has CRS srid:4326 in the file, but the table column is geometry(srid:3857) and expects CRS srid:3857. Values are not reprojected"},
		// WGS 84 under another identifier gets its own explanation.
		{"EPSG:4326 is not CRS84", iceberg.GeometryType{}, leafNode("g", pqOpt, parquet.Types.ByteArray, gm("EPSG:4326"), 2),
			"g: has CRS EPSG:4326 in the file, but the table column is geometry with the default CRS, OGC:CRS84. Both are WGS 84, but they are different CRS identifiers (axis order can differ), " +
				"and this check does not treat them as equal. Add the file to a table whose column is geometry(EPSG:4326), or rewrite the file without a CRS if its coordinates are longitude, latitude."},
		{"srid:4326 is not CRS84", iceberg.GeometryType{}, leafNode("g", pqOpt, parquet.Types.ByteArray, gm("srid:4326"), 2),
			"g: has CRS srid:4326 in the file, but the table column is geometry with the default CRS, OGC:CRS84. Both are WGS 84"},
		{"srid:4326 is not CRS84 (geography)", geog("OGC:CRS84", "karney"), leafNode("g", pqOpt, parquet.Types.ByteArray, gg("srid:4326", schema.GeographyEdgeKarney), 2),
			"g: has CRS srid:4326 in the file, but the table column is geography with the default CRS, OGC:CRS84. Both are WGS 84, but they are different CRS identifiers (axis order can differ), " +
				"and this check does not treat them as equal. Add the file to a table whose column is geography(srid:4326, karney), or rewrite"},
		// The suggested column takes the file's edges, not the table's.
		{"srid:4326 spherical file in a karney default column", geog("OGC:CRS84", "karney"), leafNode("g", pqOpt, parquet.Types.ByteArray, gg("srid:4326", schema.GeographyEdgeSpherical), 2),
			"Add the file to a table whose column is geography(srid:4326), or rewrite"},
		{"default where srid", geom("srid:4326"), leafNode("g", pqOpt, parquet.Types.ByteArray, gm(""), 2),
			"g: has no CRS (OGC:CRS84, the default) in the file, but the table column is geometry(srid:4326) and expects CRS srid:4326. Values are not reprojected"},
		{"other projjson", geom("projjson:mercator"), leafNode("g", pqOpt, parquet.Types.ByteArray, gm(`{"id": {"authority": "EPSG", "code": 2180}}`), 2),
			"has an inline PROJJSON CRS"},
		// Iceberg Java writes the column's own "projjson:<property>" without
		// a key-value entry; Iceberg readers resolve it from the table.
		{"projjson as Iceberg Java writes it", geom("projjson:mercator"), leafNode("g", pqOpt, parquet.Types.ByteArray, gm("projjson:mercator"), 2), ""},
		{"projjson entry missing", geom("projjson:mercator"), leafNode("g", pqOpt, parquet.Types.ByteArray, gm("projjson:nowhere"), 2),
			`g: has CRS projjson:nowhere in the file, which refers to the file's key-value metadata entry "nowhere", but the file has no such entry`},
		{"projjson keys in another order", geom("projjson:mercator"), leafNode("g", pqOpt, parquet.Types.ByteArray,
			gm(`{"id": {"code": 3857, "authority": "EPSG"}, "name": "WGS 84 / Pseudo-Mercator", "type": "ProjectedCRS"}`), 2), ""},
		{"authority case", geom("srid:4326"), leafNode("g", pqOpt, parquet.Types.ByteArray, gm("SRID:4326"), 2), ""},
		{"projjson entry differs", geom("projjson:mercator"), leafNode("g", pqOpt, parquet.Types.ByteArray, gm("projjson:other_doc"), 2),
			`g: has CRS projjson:other_doc in the file, whose PROJJSON document (key-value metadata "other_doc") is not the table column's: geometry(projjson:mercator) expects an inline PROJJSON CRS`},
		{"projjson entry where no projjson", geom("EPSG:3857"), leafNode("g", pqOpt, parquet.Types.ByteArray, gm("projjson:crs_doc"), 2),
			`g: has CRS projjson:crs_doc in the file, whose PROJJSON document (key-value metadata "crs_doc") is not the table column's: geometry(EPSG:3857) expects CRS EPSG:3857. Values are not reprojected`},
		{"geometry into geography", iceberg.GeographyType{}, leafNode("g", pqOpt, parquet.Types.ByteArray, gm(""), 2),
			"g: is BYTE_ARRAY GEOMETRY in the file, which a geography column cannot read: Iceberg keeps geometry (planar edges) and geography apart; add the file to a table with a geometry column"},
		{"geography into geometry", iceberg.GeometryType{}, leafNode("g", pqOpt, parquet.Types.ByteArray, gg("", ""), 2),
			"keeps geometry (planar edges) and geography apart; add the file to a table with a geography column"},
		{"edges", geog("srid:4326", "karney"), leafNode("g", pqOpt, parquet.Types.ByteArray, gg("srid:4326", ""), 2),
			"g: has spherical edges in the file, but the table column is geography(srid:4326, karney), whose edges are karney; readers would interpolate the edges differently; add the file to a table whose column uses spherical edges"},
		{"logical type in upper case", iceberg.PrimitiveTypes.String, leafNode("g", pqOpt, parquet.Types.ByteArray, gg("srid:4326", schema.GeographyEdgeKarney), 2),
			"g: is BYTE_ARRAY GEOGRAPHY(crs=srid:4326, algorithm=karney) in the file, which a string column cannot read"},
	}
	kv := metadata.NewKeyValueMetadata()
	if err := kv.Append("crs_doc", "{\n  \"type\": \"ProjectedCRS\",\n  \"name\": \"WGS 84 / Pseudo-Mercator\",\n  \"id\": {\"authority\": \"EPSG\", \"code\": 3857}\n}"); err != nil {
		t.Fatal(err)
	}
	if err := kv.Append("other_doc", `{"id": {"authority": "EPSG", "code": 2180}}`); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tbl := iceberg.NewSchema(0, iceberg.NestedField{ID: 2, Name: "g", Type: c.table})
			probs, v3 := checkNodesKV(tbl, props, kv, c.file)
			switch {
			case c.want == "" && probs != "":
				t.Fatal(probs)
			case c.want == "" && (len(v3) != 1 || v3[0].id != 2 || v3[0].path.String() != "g"):
				t.Fatalf("v3 columns: %+v", v3)
			case c.want != "" && !strings.Contains(probs, c.want):
				t.Fatalf("problems:\n%s\nwant:\n%s", probs, c.want)
			}
		})
	}

	// A GEOMETRY column where the table has binary (a v2 table).
	tbl := iceberg.NewSchema(0, iceberg.NestedField{ID: 2, Name: "g", Type: iceberg.PrimitiveTypes.Binary})
	if probs, _ := checkNodes(tbl, nil, leafNode("g", pqOpt, parquet.Types.ByteArray, gm(""), 2)); !strings.Contains(probs, "it needs a geometry or geography column (format version 3)") {
		t.Errorf("geometry into binary: %s", probs)
	}
}

// ---------------------------------------------------------------- bounds

func wkbOf(t *testing.T, text string) []byte {
	t.Helper()
	g, err := wkt.Unmarshal(text)
	if err != nil {
		t.Fatal(err)
	}
	b, err := wkb.Marshal(g, wkb.NDR, wkbcommon.WKBOptionEmptyPointHandling(wkbcommon.EmptyPointHandlingNaN))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// geoFile writes one GEOMETRY column ("" is null) in row groups of
// rowGroup rows and returns its footer.
func geoFile(t *testing.T, rowGroup int64, values ...string) *file.Reader {
	t.Helper()
	sc := arrow.NewSchema([]arrow.Field{{Name: "g", Type: geoarrow.NewWKBType(geoarrow.WKBWithBinaryStorage()), Nullable: true}}, nil)
	b := array.NewRecordBuilder(memory.DefaultAllocator, sc)
	defer b.Release()
	for _, v := range values {
		if v == "" {
			b.Field(0).AppendNull()
			continue
		}
		b.Field(0).(*geoarrow.WKBBuilder).Append(wkbOf(t, v))
	}
	rec := b.NewRecordBatch()
	defer rec.Release()
	var buf bytes.Buffer
	w, err := pqarrow.NewFileWriter(sc, &buf, parquet.NewWriterProperties(parquet.WithMaxRowGroupLength(rowGroup)), pqarrow.DefaultWriterProps())
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Write(rec); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	r, err := file.NewParquetReader(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// TestImportGeoBounds: geometry bounds from the chunks' bounding boxes, as
// the spec's single-value points.
func TestImportGeoBounds(t *testing.T) {
	nan := math.NaN()
	cases := []struct {
		name     string
		rowGroup int64
		values   []string
		lo, hi   []byte // nil: no bounds
		nulls    int64
	}{
		{"points over row groups", 2, []string{"POINT (1 2)", "POINT (-3 5)", "", "LINESTRING (10 -1, 4 4)", "POINT (0 0)"},
			le64(-3, -1), le64(10, 5), 1},
		{"a row group of nulls", 2, []string{"", "", "POINT (1 1)", "POINT (2 3)"}, le64(1, 1), le64(2, 3), 2},
		{"only nulls", 2, []string{"", ""}, nil, nil, 2},
		{"xyz", 10, []string{"POINT Z (1 2 3)", "LINESTRING Z (0 0 -1, 5 5 7)"}, le64(0, 0, -1), le64(5, 5, 7), 0},
		{"xym", 10, []string{"POINT M (1 2 3)", "POINT M (0 4 9)"}, le64(0, 2, nan, 3), le64(1, 4, nan, 9), 0},
		{"xyzm", 10, []string{"POINT ZM (1 2 3 4)"}, le64(1, 2, 3, 4), le64(1, 2, 3, 4), 0},
		// Z only where every geometry has it: a row group without Z drops it.
		{"mixed dimensions", 1, []string{"POINT Z (1 2 3)", "POINT (5 6)"}, le64(1, 2), le64(5, 6), 0},
		{"mixed in one row group", 10, []string{"POINT Z (1 2 3)", "POINT (5 6)"}, le64(1, 2), le64(5, 6), 0},
		// An empty geometry has no coordinates, so no box.
		{"only empty", 10, []string{"POINT EMPTY"}, nil, nil, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := geoFile(t, c.rowGroup, c.values...)
			fm := r.MetaData()
			lo, hi, ok := geoBounds(fm, 0)
			if ok != (c.lo != nil) || !bytes.Equal(lo, c.lo) || !bytes.Equal(hi, c.hi) {
				t.Fatalf("bounds %x .. %x (%v), want %x .. %x", lo, hi, ok, c.lo, c.hi)
			}
			if n, ok := chunkNulls(fm, 0); !ok || n != c.nulls {
				t.Fatalf("nulls %d %v, want %d", n, ok, c.nulls)
			}
		})
	}
}

// TestColumnMetrics: metrics modes resolved as iceberg-go's statistics
// plan resolves them.
func TestColumnMetrics(t *testing.T) {
	sc := iceberg.NewSchema(0,
		iceberg.NestedField{ID: 1, Name: "g", Type: iceberg.GeometryType{}},
		iceberg.NestedField{ID: 2, Name: "s", Type: &iceberg.StructType{FieldList: []iceberg.NestedField{{ID: 3, Name: "g", Type: iceberg.GeometryType{}}}}},
		iceberg.NestedField{ID: 4, Name: "a.b", Type: iceberg.GeometryType{}},
		iceberg.NestedField{ID: 5, Name: "v", Type: iceberg.VariantType{}},
	)
	cases := []struct {
		props   iceberg.Properties
		id      int
		variant bool
		want    metricsMode
		err     bool
	}{
		{nil, 1, false, metricsBounds, false}, // default truncate(16): full for geometry
		{nil, 3, false, metricsCounts, false}, // nested: counts at most
		{nil, 4, false, metricsCounts, false}, // a dotted top-level name counts as nested
		{nil, 5, true, metricsBounds, false},
		{iceberg.Properties{"write.metadata.metrics.default": " COUNTS "}, 1, false, metricsCounts, false},
		{iceberg.Properties{"write.metadata.metrics.default": "counts", "write.metadata.metrics.column.g": "full"}, 1, false, metricsBounds, false},
		{iceberg.Properties{"write.metadata.metrics.column.s.g": "none"}, 3, false, metricsNone, false},
		{iceberg.Properties{"write.metadata.metrics.column.v": "none"}, 5, true, metricsNone, false},
		{iceberg.Properties{"write.metadata.metrics.default": "truncate(0)"}, 1, false, 0, true},
		{iceberg.Properties{"write.metadata.metrics.column.g": "some"}, 1, false, 0, true},
	}
	for i, c := range cases {
		got, err := columnMetrics(sc, c.props, c.id, c.variant)
		if (err != nil) != c.err || (err == nil && got != c.want) {
			t.Errorf("case %d: %v %v, want %v (error %v)", i, got, err, c.want, c.err)
		}
	}
}
