package load

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/extensions"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/arrow-go/v18/parquet"
	"github.com/apache/arrow-go/v18/parquet/file"
	"github.com/apache/arrow-go/v18/parquet/pqarrow"
	"github.com/apache/arrow-go/v18/parquet/variant"
	"github.com/apache/iceberg-go"
	geoarrow "github.com/geoarrow/geoarrow-go"
	"github.com/google/uuid"
	"github.com/twpayne/go-geom/encoding/wkb"
	"github.com/twpayne/go-geom/encoding/wkbcommon"
	"github.com/twpayne/go-geom/encoding/wkt"

	"github.com/arturborycki/aistore-ui/backend/internal/load/source"
)

// v3Types: id long (required), doc variant, shape geometry,
// route geography(srid:4326, karney).
func v3Types(t *testing.T) *iceberg.Schema {
	geog, err := iceberg.GeographyTypeOf("srid:4326", "karney")
	if err != nil {
		t.Fatal(err)
	}
	return iceberg.NewSchema(0,
		iceberg.NestedField{ID: 1, Name: "id", Type: iceberg.PrimitiveTypes.Int64, Required: true},
		iceberg.NestedField{ID: 2, Name: "doc", Type: iceberg.VariantType{}},
		iceberg.NestedField{ID: 3, Name: "shape", Type: iceberg.GeometryType{}},
		iceberg.NestedField{ID: 4, Name: "route", Type: geog},
	)
}

func v3Mapping(enc string) []source.ColumnMapping {
	return []source.ColumnMapping{{Table: "id", File: "id"}, {Table: "doc", File: "doc"}, {Table: "shape", File: "shape", Encoding: enc}, {Table: "route", File: "route"}}
}

// geoValue renders a read-back geometry value as WKT.
func geoValue(t *testing.T, c arrow.Array, i int) string {
	t.Helper()
	if c.IsNull(i) {
		return "null"
	}
	ext, ok := c.(array.ExtensionArray)
	if !ok || ext.ExtensionType().ExtensionName() != geoarrow.ExtensionNameWKB {
		t.Fatalf("column type %s is not geoarrow.wkb", c.DataType())
	}
	g, err := wkb.Unmarshal(ext.Storage().(*array.Binary).Value(i), wkbcommon.WKBOptionEmptyPointHandling(wkbcommon.EmptyPointHandlingNaN))
	if err != nil {
		t.Fatal(err)
	}
	s, _ := wkt.Marshal(g)
	return s
}

func variantValue(t *testing.T, c arrow.Array, i int) string {
	t.Helper()
	va, ok := c.(*extensions.VariantArray)
	if !ok {
		t.Fatalf("column type %s is not a variant", c.DataType())
	}
	if va.Storage().IsNull(i) {
		return "null"
	}
	v, err := va.Value(i)
	if err != nil {
		t.Fatal(err)
	}
	j, _ := v.MarshalJSON()
	return string(j)
}

// readBack reads every data file of the table: rows as "id|doc|shape|route"
// sorted by id, and the Parquet logical type of each column of the first file.
func (e *env) readBack(name string) (rows []string, logical map[string]string, files []iceberg.DataFile) {
	t := e.t
	files = e.files(name)
	logical = map[string]string{}
	for _, df := range files {
		_, key, _ := splitS3(df.FilePath())
		data, _ := e.objs.Object("shop", key)
		pf, err := file.NewParquetReader(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		root := pf.MetaData().Schema.Root()
		for i := range root.NumFields() {
			n := root.Field(i)
			logical[n.Name()] = n.LogicalType().String()
		}
		tbl := e.readFile(df)
		cols := map[string]int{}
		for i, f := range tbl.Schema().Fields() {
			cols[f.Name] = i
		}
		rr := array.NewTableReader(tbl, 1<<20)
		for rr.Next() {
			rec := rr.RecordBatch()
			for i := range int(rec.NumRows()) {
				id := rec.Column(cols["id"]).(*array.Int64).Value(i)
				rows = append(rows, fmt.Sprintf("%d|%s|%s|%s", id, variantValue(t, rec.Column(cols["doc"]), i),
					geoValue(t, rec.Column(cols["shape"]), i), geoValue(t, rec.Column(cols["route"]), i)))
			}
		}
		rr.Release()
		tbl.Release()
	}
	slices.SortFunc(rows, func(a, b string) int {
		var x, y int
		fmt.Sscanf(a, "%d", &x)
		fmt.Sscanf(b, "%d", &y)
		return x - y
	})
	return rows, logical, files
}

func le64(vs ...float64) []byte {
	var b []byte
	for _, v := range vs {
		b = binary.LittleEndian.AppendUint64(b, math.Float64bits(v))
	}
	return b
}

// TestLoadVariantGeo: CSV and NDJSON into variant, geometry and geography
// columns through the handler, read back with arrow-go: values, Parquet
// logical types, and the manifests' metrics (geometry bounds as the spec's
// x/y single values; none for geography or variant).
func TestLoadVariantGeo(t *testing.T) {
	e := newEnv(t)
	e.h.Source = RealSource()
	e.createTable("places", 3, v3Types(t), nil)

	csvText := "id,doc,shape,route\n" +
		`1,"{""name"": ""a"", ""tags"": [1, 2]}",POINT (10 20),"LINESTRING (0 0, 1 1)"` + "\n" +
		`2,"""text""",POINT (-5 3),` + "\n" +
		"3,,,\n" +
		`4,42,"POLYGON ((0 0, 2 0, 2 30, 0 0))",0101000000000000000000F03F0000000000000040` + "\n"
	plan := Plan{Format: source.CSV, SchemaID: 0, Mapping: v3Mapping(source.GeoWKT), LoadID: uuid.NewString()}
	plan.Mapping[3].Encoding = "" // detect: hex WKB
	if r := e.load("alice", "places", plan, []byte(csvText)); r.status != 200 || r.result.Rows != 4 {
		t.Fatalf("CSV load: %s", r)
	}
	nd := `{"id": 5, "doc": {"nested": {"x": [true, null]}}, "shape": {"type": "Point", "coordinates": [100, -40]}, "route": "POINT (7 8)"}
{"id": 6, "doc": 1.25, "shape": "MULTIPOINT ((1 1), (3 3))"}
`
	plan = Plan{Format: source.NDJSON, SchemaID: 0, Mapping: v3Mapping(""), LoadID: uuid.NewString()}
	if r := e.load("alice", "places", plan, []byte(nd)); r.status != 200 || r.result.Rows != 2 {
		t.Fatalf("NDJSON load: %s", r)
	}

	rows, logical, files := e.readBack("places")
	want := []string{
		`1|{"name":"a","tags":[1,2]}|POINT (10 20)|LINESTRING (0 0, 1 1)`,
		`2|"text"|POINT (-5 3)|null`,
		`3|null|null|null`,
		`4|42|POLYGON ((0 0, 2 0, 2 30, 0 0))|POINT (1 2)`,
		`5|{"nested":{"x":[true,null]}}|POINT (100 -40)|POINT (7 8)`,
		`6|1.25|MULTIPOINT (1 1, 3 3)|null`,
	}
	if strings.Join(rows, "\n") != strings.Join(want, "\n") {
		t.Fatalf("rows:\n%s\nwant:\n%s", strings.Join(rows, "\n"), strings.Join(want, "\n"))
	}
	if logical["doc"] != "Variant" || logical["shape"] != "Geometry" || logical["route"] != "Geography(crs=srid:4326, algorithm=karney)" {
		t.Errorf("logical types: %v", logical)
	}
	if len(files) != 2 {
		t.Fatalf("data files: %d", len(files))
	}
	// Geometry bounds: [xmin, ymin] and [xmax, ymax], little-endian doubles.
	wantBounds := [][2][]byte{{le64(-5, 0), le64(10, 30)}, {le64(1, -40), le64(100, 3)}}
	for k, df := range files {
		if df.Count() == 4 {
			k = 0
		} else {
			k = 1
		}
		lo, hi := df.LowerBoundValues()[3], df.UpperBoundValues()[3]
		if !bytes.Equal(lo, wantBounds[k][0]) || !bytes.Equal(hi, wantBounds[k][1]) {
			t.Errorf("file %d shape bounds %x .. %x, want %x .. %x", k, lo, hi, wantBounds[k][0], wantBounds[k][1])
		}
		if _, ok := df.LowerBoundValues()[4]; ok {
			t.Errorf("file %d: geography bounds written (iceberg-go omits them)", k)
		}
		if _, ok := df.LowerBoundValues()[2]; ok {
			t.Errorf("file %d: variant bounds written", k)
		}
		if df.NullValueCounts()[3] != int64(1-k) || df.ValueCounts()[3] != df.Count() {
			t.Errorf("file %d shape counts: nulls %d values %d", k, df.NullValueCounts()[3], df.ValueCounts()[3])
		}
	}
	if !slices.Contains(enabledFeatures(), FeatureVariant) || !slices.Contains(enabledFeatures(), FeatureGeo) {
		t.Errorf("features: %v", enabledFeatures())
	}

	// A bad value is a row error with line and column; the table keeps
	// its rows.
	bad := "id,doc,shape,route\n7,{\"a\":1},POINT (1 1),\n8,{broken,POINT (1 1),\n9,1,POINT (1,\n"
	plan = Plan{Format: source.CSV, SchemaID: 0, Mapping: v3Mapping(""), LoadID: uuid.NewString()}
	r := e.load("alice", "places", plan, []byte(bad))
	if r.status != 422 || !strings.Contains(string(r.errBody.Error.Details), `"line":3,"row":2,"column":"doc"`) || !strings.Contains(string(r.errBody.Error.Details), `"line":4,"row":3,"column":"shape"`) {
		t.Fatalf("bad rows: %s", r)
	}
	// ... or skipped.
	plan.LoadID, plan.SkipBadRows = uuid.NewString(), true
	if r := e.load("alice", "places", plan, []byte(bad)); r.status != 200 || r.result.Rows != 1 || r.result.SkippedRows != 2 {
		t.Fatalf("skip: %s", r)
	}

	// The preview of an append notes how text is read, without blocking.
	_, pv := e.preview(PreviewOptions{Format: source.CSV, Table: "places"}, []byte(csvText))
	var notes []string
	for _, p := range pv.Problems {
		if p.Blocking {
			t.Errorf("blocking: %+v", p)
		}
		notes = append(notes, p.Column+": "+p.Message)
	}
	if got := strings.Join(notes, "\n"); !strings.Contains(got, "doc: column `doc` (from `doc`): text is read as JSON") || !strings.Contains(got, "shape: column `shape` (from `shape`): text is read as WKT") {
		t.Errorf("preview problems:\n%s", got)
	}

	// An encoding on a column that is not geometry is refused up front.
	plan = Plan{Format: source.CSV, SchemaID: 0, Mapping: v3Mapping(""), LoadID: uuid.NewString()}
	plan.Mapping[1].Encoding = source.GeoWKT
	if r := e.load("alice", "places", plan, []byte(csvText)); r.status != 422 || !strings.Contains(r.errBody.Error.Message, "geometry and geography columns only") {
		t.Fatalf("encoding on variant: %s", r)
	}
}

// TestCreateAndLoadGeoParquet: a v3 table created from a Parquet file with
// GEOMETRY, GEOGRAPHY and VARIANT columns (staged, read back with ranged
// GETs), in one commit.
func TestCreateAndLoadGeoParquet(t *testing.T) {
	e := newEnv(t)
	e.h.Source = RealSource()
	geog := geoarrow.NewWKBType(geoarrow.WKBWithBinaryStorage(), geoarrow.WKBWithMetadata(geoarrow.Metadata{CRS: []byte(`"4326"`), CRSType: geoarrow.CRSTypeSRID, Edges: geoarrow.EdgeKarney}))
	sc := arrow.NewSchema([]arrow.Field{
		{Name: "id", Type: arrow.PrimitiveTypes.Int64},
		{Name: "doc", Type: extensions.NewDefaultVariantType(), Nullable: true},
		{Name: "shape", Type: geoarrow.NewWKBType(geoarrow.WKBWithBinaryStorage()), Nullable: true},
		{Name: "route", Type: geog, Nullable: true},
	}, nil)
	b := array.NewRecordBuilder(memory.DefaultAllocator, sc)
	defer b.Release()
	for i := range 100 {
		b.Field(0).(*array.Int64Builder).Append(int64(i))
		v, err := variant.ParseJSON(fmt.Sprintf(`{"i": %d}`, i), false)
		if err != nil {
			t.Fatal(err)
		}
		b.Field(1).(*extensions.VariantBuilder).Append(v)
		p := []byte{1, 1, 0, 0, 0}
		p = append(p, le64(float64(i), float64(-i))...)
		b.Field(2).(*geoarrow.WKBBuilder).Append(p)
		b.Field(3).(*geoarrow.WKBBuilder).Append(p)
	}
	rec := b.NewRecordBatch()
	defer rec.Release()
	var buf bytes.Buffer
	tbl := array.NewTableFromRecords(sc, []arrow.RecordBatch{rec})
	defer tbl.Release()
	if err := pqarrow.WriteTable(tbl, &buf, 1024, parquet.NewWriterProperties(), pqarrow.DefaultWriterProps()); err != nil {
		t.Fatal(err)
	}
	data := buf.Bytes()

	_, pv := e.preview(PreviewOptions{Format: source.Parquet, FileSize: int64(len(data)), FormatVersion: 3}, data[len(data)-int(binary.LittleEndian.Uint32(data[len(data)-8:]))-8:])
	if !strings.Contains(string(pv.Schema), `"type":"variant"`) || !strings.Contains(string(pv.Schema), `"type":"geometry"`) || !strings.Contains(string(pv.Schema), `"type":"geography(srid:4326, karney)"`) {
		t.Fatalf("inferred: %s", pv.Schema)
	}
	create := map[string]any{"name": "routes", "schema": v3Types(t), "properties": map[string]string{"format-version": "3"}}
	plan := Plan{Format: source.Parquet, Mapping: v3Mapping(""), LoadID: uuid.NewString(), FileSchema: pv.Schema, FileSize: int64(len(data))}
	r := e.createLoad("alice", create, plan, data)
	if r.status != 200 || r.result.Rows != 100 {
		t.Fatalf("create and load: %s", r)
	}
	rows, logical, files := e.readBack("routes")
	if len(rows) != 100 || rows[7] != `7|{"i":7}|POINT (7 -7)|POINT (7 -7)` {
		t.Fatalf("rows: %d %v", len(rows), rows[:min(len(rows), 8)])
	}
	if logical["route"] != "Geography(crs=srid:4326, algorithm=karney)" || logical["doc"] != "Variant" {
		t.Errorf("logical: %v", logical)
	}
	if lo, hi := files[0].LowerBoundValues()[3], files[0].UpperBoundValues()[3]; !bytes.Equal(lo, le64(0, -99)) || !bytes.Equal(hi, le64(99, 0)) {
		t.Errorf("bounds %x .. %x", lo, hi)
	}
}

// TestVariantGeoSortedPartitioned: the sorted write (Arrow sort and take)
// and the partition fanout carry variant and geometry columns.
func TestVariantGeoSortedPartitioned(t *testing.T) {
	e := newEnv(t)
	e.h.Source = RealSource()
	body := map[string]any{"name": "sorted", "schema": v3Types(t), "properties": map[string]string{"format-version": "3"},
		"write-order":    map[string]any{"order-id": 1, "fields": []any{map[string]any{"source-id": 1, "transform": "identity", "direction": "desc", "null-order": "nulls-last"}}},
		"partition-spec": map[string]any{"spec-id": 0, "fields": []any{map[string]any{"source-id": 1, "field-id": 1000, "name": "id_bucket", "transform": "bucket[2]"}}}}
	if status, out := e.catalogDo("POST", body, "shop", "namespaces", "sales", "tables"); status != 200 {
		t.Fatalf("create: %d %v", status, out)
	}
	var b strings.Builder
	b.WriteString("id,doc,shape,route\n")
	for i := range 50 {
		fmt.Fprintf(&b, "%d,\"{\"\"i\"\": %d}\",POINT (%d %d),\n", i, i, i, 2*i)
	}
	plan := Plan{Format: source.CSV, Mapping: v3Mapping(""), LoadID: uuid.NewString()}
	if r := e.load("alice", "sorted", plan, []byte(b.String())); r.status != 200 || r.result.Rows != 50 || r.result.DataFiles != 2 {
		t.Fatalf("load: %s", r)
	}
	rows, _, files := e.readBack("sorted")
	if len(rows) != 50 || rows[49] != `49|{"i":49}|POINT (49 98)|null` {
		t.Fatalf("rows: %v", rows)
	}
	for _, df := range files {
		if df.SortOrderID() == nil || *df.SortOrderID() != 1 {
			t.Errorf("sort order id: %v", df.SortOrderID())
		}
	}
}
