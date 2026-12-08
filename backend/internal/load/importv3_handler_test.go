package load

import (
	"bytes"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/extensions"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/arrow-go/v18/parquet"
	"github.com/apache/arrow-go/v18/parquet/pqarrow"
	"github.com/apache/arrow-go/v18/parquet/variant"
	geoarrow "github.com/geoarrow/geoarrow-go"
	"github.com/google/uuid"
)

type v3Row struct {
	id           int64
	doc          string // JSON; "" is null
	shape, route string // WKT; "" is null
}

// v3ImportFile writes rows with the columns of v3Types: doc as docType (a
// variant type, unshredded or shredded), shape as a GEOMETRY and route as
// a GEOGRAPHY(srid:4326, karney) column, with the table's field ids or
// none (matched by name), in row groups of rowGroup rows.
func v3ImportFile(t *testing.T, withIDs bool, docType arrow.DataType, rowGroup int64, rows ...v3Row) []byte {
	t.Helper()
	geog := geoarrow.NewWKBType(geoarrow.WKBWithBinaryStorage(), geoarrow.WKBWithMetadata(geoarrow.Metadata{CRS: []byte(`"4326"`), CRSType: geoarrow.CRSTypeSRID, Edges: geoarrow.EdgeKarney}))
	fields := []arrow.Field{
		{Name: "id", Type: arrow.PrimitiveTypes.Int64},
		{Name: "doc", Type: docType, Nullable: true},
		{Name: "shape", Type: geoarrow.NewWKBType(geoarrow.WKBWithBinaryStorage()), Nullable: true},
		{Name: "route", Type: geog, Nullable: true},
	}
	if withIDs {
		for i := range fields {
			fields[i].Name = "file_" + fields[i].Name
			fields[i].Metadata = idMeta(i + 1)
		}
	}
	sc := arrow.NewSchema(fields, nil)
	b := array.NewRecordBuilder(memory.DefaultAllocator, sc)
	defer b.Release()
	for _, r := range rows {
		b.Field(0).(*array.Int64Builder).Append(r.id)
		if r.doc == "" {
			b.Field(1).AppendNull()
		} else {
			v, err := variant.ParseJSON(r.doc, false)
			if err != nil {
				t.Fatal(err)
			}
			b.Field(1).(*extensions.VariantBuilder).Append(v)
		}
		for i, g := range []string{r.shape, r.route} {
			if g == "" {
				b.Field(2 + i).AppendNull()
			} else {
				b.Field(2 + i).(*geoarrow.WKBBuilder).Append(wkbOf(t, g))
			}
		}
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
	return buf.Bytes()
}

// scanV3 reads the table through iceberg-go: rows as "id|doc|shape|route",
// sorted by id.
func (e *env) scanV3(name string) []string {
	t := e.t
	at := e.scan(name)
	col := func(n string) []arrow.Array {
		idx := at.Schema().FieldIndices(n)
		if len(idx) != 1 {
			t.Fatalf("no column %q in %s", n, at.Schema())
		}
		return at.Column(idx[0]).Data().Chunks()
	}
	ids, docs, shapes, routes := col("id"), col("doc"), col("shape"), col("route")
	var rows []string
	for c := range ids {
		for i := range ids[c].Len() {
			rows = append(rows, fmt.Sprintf("%d|%s|%s|%s", ids[c].(*array.Int64).Value(i), variantValue(t, docs[c], i), geoValue(t, shapes[c], i), geoValue(t, routes[c], i)))
		}
	}
	slices.SortFunc(rows, func(a, b string) int {
		var x, y int
		fmt.Sscanf(a, "%d", &x)
		fmt.Sscanf(b, "%d", &y)
		return x - y
	})
	return rows
}

// TestImportVariantGeo: files with variant (unshredded and shredded),
// geometry and geography columns join a v3 table as they are, by id and
// by name; readers read them back, and the manifests carry the spec's
// metrics: geometry bounds as the bounding box corners, no bounds for
// geography and variant, null and value counts for all three.
func TestImportVariantGeo(t *testing.T) {
	e := newEnv(t)
	e.createTable("places", 3, v3Types(t), nil)
	shredded := extensions.NewShreddedVariantType(arrow.StructOf(arrow.Field{Name: "i", Type: arrow.PrimitiveTypes.Int64}))
	e.putLanding("v3/plain.parquet", v3ImportFile(t, true, extensions.NewDefaultVariantType(), 2,
		v3Row{1, `{"name": "a", "tags": [1, 2]}`, "POINT (10 20)", "LINESTRING (0 0, 1 1)"},
		v3Row{2, `"text"`, "POINT (-5 3)", ""},
		v3Row{3, "", "", ""},
		v3Row{4, `42`, "POLYGON ((0 0, 2 0, 2 30, 0 0))", "POINT (1 2)"}))
	e.putLanding("v3/shredded.parquet", v3ImportFile(t, true, shredded, 10,
		v3Row{5, `{"i": 7}`, "POINT Z (1 2 3)", "POINT (7 8)"},
		v3Row{6, `{"i": 8, "extra": true}`, "LINESTRING Z (-1 0 5, 4 4 -2)", ""},
		v3Row{7, `"not an object"`, "", ""}))
	e.putLanding("v3/by-name.parquet", v3ImportFile(t, false, extensions.NewDefaultVariantType(), 10,
		v3Row{8, `[1, {"a": null}]`, "MULTIPOINT ((1 1), (3 3))", "POINT (0 0)"}))
	keys := []string{"v3/plain.parquet", "v3/shredded.parquet", "v3/by-name.parquet"}

	c := e.importCheck("alice", "places", keys...)
	if !c.OK || c.FormatVersion != 3 {
		for _, f := range c.Files {
			t.Logf("%s: %s", f.Key, problemsOf(f))
		}
		t.Fatalf("check: %+v", c)
	}
	if c.Files[0].MatchedBy != "id" || c.Files[1].MatchedBy != "id" || c.Files[2].MatchedBy != "name" {
		t.Fatalf("matched by: %+v", c.Files)
	}
	r := e.importRun("alice", "places", c.SchemaID, uuid.NewString(), keys...)
	if r.status != 200 || r.result.Rows != 8 || r.result.DataFiles != 3 {
		t.Fatalf("import: %s", r)
	}
	e.checkCommits("places")

	want := []string{
		`1|{"name":"a","tags":[1,2]}|POINT (10 20)|LINESTRING (0 0, 1 1)`,
		`2|"text"|POINT (-5 3)|null`,
		`3|null|null|null`,
		`4|42|POLYGON ((0 0, 2 0, 2 30, 0 0))|POINT (1 2)`,
		`5|{"i":7}|POINT Z (1 2 3)|POINT (7 8)`,
		`6|{"extra":true,"i":8}|LINESTRING Z (-1 0 5, 4 4 -2)|null`,
		`7|"not an object"|null|null`,
		`8|[1,{"a":null}]|MULTIPOINT (1 1, 3 3)|POINT (0 0)`,
	}
	if got := e.scanV3("places"); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("rows:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	type metrics struct {
		shapeLo, shapeHi                []byte
		shapeNulls, routeNulls, docNull int64
	}
	wantMetrics := map[int64]metrics{
		4: {le64(-5, 0), le64(10, 30), 1, 2, 1},
		3: {le64(-1, 0, -2), le64(4, 4, 5), 1, 2, 0},
		1: {le64(1, 1), le64(3, 3), 0, 0, 0},
	}
	files := e.files("places")
	if len(files) != 3 {
		t.Fatalf("data files: %d", len(files))
	}
	for _, df := range files {
		w, ok := wantMetrics[df.Count()]
		if !ok {
			t.Fatalf("file with %d rows", df.Count())
		}
		lo, hi := df.LowerBoundValues(), df.UpperBoundValues()
		if !bytes.Equal(lo[3], w.shapeLo) || !bytes.Equal(hi[3], w.shapeHi) {
			t.Errorf("%d rows: shape bounds %x .. %x, want %x .. %x", df.Count(), lo[3], hi[3], w.shapeLo, w.shapeHi)
		}
		for _, id := range []int{2, 4} {
			if _, ok := lo[id]; ok {
				t.Errorf("%d rows: lower bound for field %d", df.Count(), id)
			}
			if _, ok := hi[id]; ok {
				t.Errorf("%d rows: upper bound for field %d", df.Count(), id)
			}
		}
		if lo[1] == nil || hi[1] == nil {
			t.Errorf("%d rows: no id bounds", df.Count())
		}
		nulls, values := df.NullValueCounts(), df.ValueCounts()
		if nulls[3] != w.shapeNulls || nulls[4] != w.routeNulls || nulls[2] != w.docNull {
			t.Errorf("%d rows: null counts %v", df.Count(), nulls)
		}
		for _, id := range []int{1, 2, 3, 4} {
			if values[id] != df.Count() {
				t.Errorf("%d rows: value counts %v", df.Count(), values)
			}
		}
		if df.ColumnSizes()[2] <= 0 {
			t.Errorf("%d rows: no column size for doc: %v", df.Count(), df.ColumnSizes())
		}
		if df.FirstRowID() == nil {
			t.Errorf("%d rows: no first_row_id", df.Count())
		}
	}
}

// TestImportV3Refusals: files whose v3 columns readers would not read as
// the table's are refused, with the reason; so is a table partitioned by
// a geometry column.
func TestImportV3Refusals(t *testing.T) {
	e := newEnv(t)
	e.createTable("places", 3, v3Types(t), nil)
	e.putLanding("bad/ok.parquet", v3ImportFile(t, true, extensions.NewDefaultVariantType(), 10, v3Row{1, `1`, "POINT (1 1)", "POINT (1 1)"}))
	fields := []arrow.Field{
		{Name: "id", Type: arrow.PrimitiveTypes.Int64, Metadata: idMeta(1)},
		{Name: "doc", Type: arrow.BinaryTypes.String, Nullable: true, Metadata: idMeta(2)},
		{Name: "shape", Type: arrow.BinaryTypes.Binary, Nullable: true, Metadata: idMeta(3)},
		{Name: "route", Type: geoarrow.NewWKBType(geoarrow.WKBWithBinaryStorage(), geoarrow.WKBWithMetadata(geoarrow.Metadata{CRS: []byte(`"4326"`), CRSType: geoarrow.CRSTypeSRID, Edges: geoarrow.EdgeSpherical})), Nullable: true, Metadata: idMeta(4)},
	}
	e.putLanding("bad/types.parquet", pqWriteAny(t, fields))
	c := e.importCheck("alice", "places", "bad/ok.parquet", "bad/types.parquet")
	if !c.Files[0].OK {
		t.Fatalf("ok file: %s", problemsOf(c.Files[0]))
	}
	p := problemsOf(c.Files[1])
	for _, want := range []string{
		"doc: is BYTE_ARRAY STRING in the file, which a variant column cannot read without rewriting the file",
		"shape: is BYTE_ARRAY in the file without the GEOMETRY annotation",
		"route: has spherical edges in the file, but the table column is geography(srid:4326, karney), whose edges are karney; readers would interpolate the edges differently",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("problems:\n%s\nwant: %s", p, want)
		}
	}
	if r := e.importRun("alice", "places", c.SchemaID, uuid.NewString(), "bad/types.parquet"); r.status != 422 {
		t.Fatalf("import: %s", r)
	}

	// A partition of a geometry column (which the spec does not allow) is
	// refused before any file is read, and so is a void one (iceberg-go cannot
	// write a manifest with it).
	for _, tc := range []struct {
		transform, want string
	}{{"identity", `partition field "shape_part" partitions the geometry column "shape", which the Iceberg spec does not allow`}, {"void", `partition field "shape_part" is a void field of the geometry column "shape", for which manifests cannot be written`}} {
		name := "part_" + tc.transform
		body := map[string]any{"name": name, "schema": v3Types(t), "properties": map[string]string{"format-version": "3"},
			"partition-spec": map[string]any{"spec-id": 0, "fields": []any{map[string]any{"source-id": 3, "field-id": 1000, "name": "shape_part", "transform": tc.transform}}}}
		if status, out := e.catalogDo(http.MethodPost, body, "shop", "namespaces", "sales", "tables"); status != 200 {
			t.Fatalf("%s: create: %d %v", tc.transform, status, out)
		}
		var res ImportCheckResponse
		status, _, ie := e.importDo("alice", http.MethodPost, name+"/import/check", ImportRequest{Bucket: landing, Keys: []string{"bad/ok.parquet"}}, &res)
		if status != 422 || !strings.Contains(ie.Error.Message, tc.want) {
			t.Errorf("%s: %d %+v", tc.transform, status, ie)
		}
	}
}

// TestImportGeoPartitionedCRS: geometry columns with an authority code and
// a projjson CRS (the file holding the PROJJSON document, as iceberg-go
// writes it) in a partitioned table: the data file keeps its partition
// once its metrics are completed, and readers read the values back.
func TestImportGeoPartitionedCRS(t *testing.T) {
	e := newEnv(t)
	projjson := `{"type": "ProjectedCRS", "name": "WGS 84 / Pseudo-Mercator", "id": {"authority": "EPSG", "code": 3857}}`
	body := map[string]any{"name": "crs", "properties": map[string]string{"format-version": "3", "mercator": projjson},
		"schema": map[string]any{"type": "struct", "schema-id": 0, "fields": []any{
			map[string]any{"id": 1, "name": "id", "type": "long", "required": true},
			map[string]any{"id": 2, "name": "a", "type": "geometry(EPSG:3857)", "required": false},
			map[string]any{"id": 3, "name": "b", "type": "geometry(projjson:mercator)", "required": false},
		}},
		"partition-spec": map[string]any{"spec-id": 0, "fields": []any{
			map[string]any{"source-id": 1, "field-id": 1000, "name": "id", "transform": "identity"},
		}}}
	if status, out := e.catalogDo(http.MethodPost, body, "shop", "namespaces", "sales", "tables"); status != 200 {
		t.Fatalf("create: %d %v", status, out)
	}
	a := geoarrow.NewWKBType(geoarrow.WKBWithBinaryStorage(), geoarrow.WKBWithMetadata(geoarrow.Metadata{CRS: []byte(`"EPSG:3857"`), CRSType: geoarrow.CRSTypeAuthorityCode}))
	b := geoarrow.NewWKBType(geoarrow.WKBWithBinaryStorage(), geoarrow.WKBWithMetadata(geoarrow.Metadata{CRS: []byte(projjson), CRSType: geoarrow.CRSTypePROJJSON}))
	sc := arrow.NewSchema([]arrow.Field{
		{Name: "id", Type: arrow.PrimitiveTypes.Int64, Metadata: idMeta(1)},
		{Name: "a", Type: a, Nullable: true, Metadata: idMeta(2)},
		{Name: "b", Type: b, Nullable: true, Metadata: idMeta(3)},
	}, nil)
	rb := array.NewRecordBuilder(memory.DefaultAllocator, sc)
	defer rb.Release()
	for i := range 3 {
		rb.Field(0).(*array.Int64Builder).Append(7)
		rb.Field(1).(*geoarrow.WKBBuilder).Append(wkbOf(t, fmt.Sprintf("POINT (%d 1)", 1000*i)))
		rb.Field(2).(*geoarrow.WKBBuilder).Append(wkbOf(t, fmt.Sprintf("POINT (5 %d)", -i)))
	}
	rec := rb.NewRecordBatch()
	defer rec.Release()
	var buf bytes.Buffer
	w, err := pqarrow.NewFileWriter(sc, &buf, parquet.NewWriterProperties(), pqarrow.DefaultWriterProps())
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Write(rec); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	e.putLanding("crs/7.parquet", buf.Bytes())
	c := e.importCheck("alice", "crs", "crs/7.parquet")
	if !c.OK || c.Files[0].Partition["id"] == nil || *c.Files[0].Partition["id"] != "7" {
		t.Fatalf("check: %+v %s", c, problemsOf(c.Files[0]))
	}
	if r := e.importRun("alice", "crs", c.SchemaID, uuid.NewString(), "crs/7.parquet"); r.status != 200 || r.result.Rows != 3 {
		t.Fatalf("import: %s", r)
	}
	e.checkCommits("crs")
	files := e.files("crs")
	if len(files) != 1 {
		t.Fatalf("files: %d", len(files))
	}
	df := files[0]
	if df.Partition()[1000] != int64(7) {
		t.Errorf("partition: %v", df.Partition())
	}
	if lo, hi := df.LowerBoundValues()[2], df.UpperBoundValues()[2]; !bytes.Equal(lo, le64(0, 1)) || !bytes.Equal(hi, le64(2000, 1)) {
		t.Errorf("a bounds %x .. %x", lo, hi)
	}
	if lo, hi := df.LowerBoundValues()[3], df.UpperBoundValues()[3]; !bytes.Equal(lo, le64(5, -2)) || !bytes.Equal(hi, le64(5, 0)) {
		t.Errorf("b bounds %x .. %x", lo, hi)
	}
	at := e.scan("crs")
	if got := column(t, at, "id"); strings.Join(got, ",") != "7,7,7" {
		t.Errorf("ids: %v", got)
	}
	idx := at.Schema().FieldIndices("b")
	if len(idx) != 1 || geoValue(t, at.Column(idx[0]).Data().Chunk(0), 2) != "POINT (5 -2)" {
		t.Errorf("b: %v", at.Schema())
	}
}

// TestImportV3MetricsModes: the table's metrics modes
// (write.metadata.metrics.default and .column.<name>) apply to the metrics
// the import adds: none keeps nothing for the column, counts keeps counts
// without bounds, truncate(N) (full for geometry) keeps the bounds.
func TestImportV3MetricsModes(t *testing.T) {
	e := newEnv(t)
	data := v3ImportFile(t, true, extensions.NewDefaultVariantType(), 10,
		v3Row{1, `{"a": 1}`, "POINT (1 2)", "POINT (1 1)"},
		v3Row{2, "", "", ""},
		v3Row{3, `2`, "POINT (5 -3)", ""})
	e.putLanding("modes/f.parquet", data)
	type want struct {
		counts, bounds bool // per column: counts (null, value) and bounds present
	}
	cases := []struct {
		name  string
		props map[string]string
		want  map[int]want // field id -> what the entry has
	}{
		{"default counts, route none", map[string]string{
			"write.metadata.metrics.default":      "counts",
			"write.metadata.metrics.column.route": "none",
		}, map[int]want{1: {true, false}, 2: {true, false}, 3: {true, false}, 4: {false, false}}},
		{"default none, shape truncate", map[string]string{
			"write.metadata.metrics.default":      "none",
			"write.metadata.metrics.column.shape": "truncate(8)",
			"write.metadata.metrics.column.doc":   "Full",
		}, map[int]want{1: {false, false}, 2: {true, false}, 3: {true, true}, 4: {false, false}}},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			name := fmt.Sprintf("modes%d", i)
			props := map[string]string{"format-version": "3"}
			for k, v := range c.props {
				props[k] = v
			}
			body := map[string]any{"name": name, "schema": v3Types(t), "properties": props}
			if status, out := e.catalogDo(http.MethodPost, body, "shop", "namespaces", "sales", "tables"); status != 200 {
				t.Fatalf("create: %d %v", status, out)
			}
			ch := e.importCheck("alice", name, "modes/f.parquet")
			if !ch.OK {
				t.Fatalf("check: %s", problemsOf(ch.Files[0]))
			}
			if r := e.importRun("alice", name, ch.SchemaID, uuid.NewString(), "modes/f.parquet"); r.status != 200 {
				t.Fatalf("import: %s", r)
			}
			files := e.files(name)
			if len(files) != 1 {
				t.Fatalf("files: %d", len(files))
			}
			df := files[0]
			for id, w := range c.want {
				_, hasNulls := df.NullValueCounts()[id]
				_, hasValues := df.ValueCounts()[id]
				_, hasSize := df.ColumnSizes()[id]
				_, hasLo := df.LowerBoundValues()[id]
				_, hasHi := df.UpperBoundValues()[id]
				if hasNulls != w.counts || hasValues != w.counts || hasSize != w.counts || hasLo != w.bounds || hasHi != w.bounds {
					t.Errorf("field %d: nulls %v values %v size %v bounds %v/%v, want counts %v bounds %v",
						id, hasNulls, hasValues, hasSize, hasLo, hasHi, w.counts, w.bounds)
				}
			}
			if w := c.want[3]; w.counts && df.NullValueCounts()[3] != 1 {
				t.Errorf("shape nulls: %v", df.NullValueCounts())
			}
			if w := c.want[3]; w.bounds && (!bytes.Equal(df.LowerBoundValues()[3], le64(1, -3)) || !bytes.Equal(df.UpperBoundValues()[3], le64(5, 2))) {
				t.Errorf("shape bounds %x .. %x", df.LowerBoundValues()[3], df.UpperBoundValues()[3])
			}
		})
	}
}
