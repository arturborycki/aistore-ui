package load

// Adding existing Parquet files to a table with variant, geometry or
// geography columns (format version 3; docs/DATA_LOADING.md §3.3). A file
// fits when its columns are what an Iceberg v3 writer writes for them:
//
//   - geometry(crs) and geography(crs, algorithm): BYTE_ARRAY annotated
//     GEOMETRY or GEOGRAPHY (parquet-format LogicalTypes.md, Geospatial
//     Types) with the column's CRS and, for geography, its edge
//     interpolation algorithm. A plain BYTE_ARRAY is refused: readers do not
//     read it as geometry.
//   - variant: a group annotated VARIANT holding the Variant encoding
//     (parquet-format VariantEncoding.md): required binary metadata and
//     binary value, or a shredded layout with typed_value
//     (VariantShredding.md), checked strictly against that spec.
//
// The file's metrics for these columns are completed here (v3Metrics):
// iceberg-go builds a data file from a footer without geometry null counts
// or bounds (Parquet keeps no ordinary statistics for an unordered type)
// and without variant value and null counts.

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/apache/arrow-go/v18/parquet"
	"github.com/apache/arrow-go/v18/parquet/metadata"
	"github.com/apache/arrow-go/v18/parquet/schema"
	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/table"
	geoarrow "github.com/geoarrow/geoarrow-go"
)

type v3Kind int

const (
	v3Geometry v3Kind = iota
	v3Geography
	v3Variant
)

// v3Column is a variant, geometry or geography column of a file that fits
// the table: its table field id, and the Parquet path of its leaf
// (geometry, geography) or group (variant).
type v3Column struct {
	id   int
	kind v3Kind
	path parquet.ColumnPath
}

func isVariant(g *schema.GroupNode) bool {
	switch g.LogicalType().(type) {
	case schema.VariantLogicalType, *schema.VariantLogicalType:
		return true
	}
	return false
}

func isGeoLogical(lt schema.LogicalType) bool {
	switch lt.(type) {
	case schema.GeometryLogicalType, schema.GeographyLogicalType:
		return true
	}
	return false
}

// isPlainBinary reports whether n is a BYTE_ARRAY without annotation.
func isPlainBinary(n schema.Node) bool {
	pn, ok := n.(*schema.PrimitiveNode)
	if !ok || pn.PhysicalType() != parquet.Types.ByteArray {
		return false
	}
	lt := pn.LogicalType()
	return lt == nil || isNoLogical(lt)
}

func repetition(n schema.Node) string {
	switch n.RepetitionType() {
	case parquet.Repetitions.Required:
		return "required"
	case parquet.Repetitions.Repeated:
		return "repeated"
	}
	return "optional"
}

// describeWithRepetition names a field's repetition and type for messages,
// e.g. "an optional group (struct)" or "a required BYTE_ARRAY STRING".
func describeWithRepetition(n schema.Node) string {
	article := "a "
	if n.RepetitionType() == parquet.Repetitions.Optional {
		article = "an "
	}
	return article + repetition(n) + " " + strings.TrimPrefix(describeNode(n), "a ")
}

// ---------------------------------------------------------------- geometry

// geoFits reports why a Parquet column cannot be read as the geometry or
// geography type t ("" when it can). props are the table's properties.
//
// The file's CRS must be the one the BFF's own writer (iceberg-go through
// GeoArrow, as Load data writes) puts in the logical type for t, or t's
// CRS written as it is (as Iceberg's Java writer does). Parquet writes no
// CRS for OGC:CRS84, its default; "srid:<id>" and other identifiers are
// written as they are; a "projjson:<property>" CRS is written as the
// PROJJSON document of that table property. Both spellings of the default
// (none, or "OGC:CRS84") mean the same CRS. A file CRS "projjson:<key>"
// is resolved through kv, the file's key-value metadata, and its document
// must be the table column's.
func geoFits(pn *schema.PrimitiveNode, t iceberg.Type, props iceberg.Properties, kv metadata.KeyValueMetadata) string {
	var tableCRS, tableAlg string
	geography := false
	switch tt := t.(type) {
	case iceberg.GeometryType:
		tableCRS = tt.CRS()
	case iceberg.GeographyType:
		tableCRS, tableAlg, geography = tt.CRS(), tt.Algorithm(), true
	}
	kind := "geometry"
	if geography {
		kind = "geography"
	}
	var fileCRS, fileAlg string
	fileGeography := false
	switch lt := pn.LogicalType().(type) {
	case schema.GeometryLogicalType:
		fileCRS = lt.Crs
	case schema.GeographyLogicalType:
		fileCRS, fileAlg, fileGeography = lt.Crs, string(lt.EdgeInterpolationAlgorithm()), true
	default:
		if isPlainBinary(pn) {
			return fmt.Sprintf("is BYTE_ARRAY in the file without the %s annotation, so readers do not read its bytes as %s values; "+
				"the file must be written with the annotation, or loaded with Load data, which reads WKB binary columns", strings.ToUpper(kind), kind)
		}
		return fmt.Sprintf("is %s in the file, which a %s column cannot read without rewriting the file; Load data reads WKT, hex WKB and GeoJSON text", describeNode(pn), t)
	}
	if pn.PhysicalType() != parquet.Types.ByteArray {
		return fmt.Sprintf("is %s in the file; geospatial values must be BYTE_ARRAY (WKB)", describeNode(pn))
	}
	if fileGeography != geography {
		fileKind := "geometry"
		if fileGeography {
			fileKind = "geography"
		}
		return fmt.Sprintf("is %s in the file, which a %s column cannot read: Iceberg keeps geometry (planar edges) and geography apart; add the file to a table with a %s column",
			describeNode(pn), t, fileKind)
	}
	want, err := writerGeoCRS(t, props)
	if err != nil {
		return fmt.Sprintf("is a %s column whose CRS cannot be resolved (%v)", t, err)
	}
	if key, ok := projjsonKey(fileCRS); ok {
		// Parquet (LogicalTypes.md, GEOMETRY): "projjson:<key>" names the
		// file's key-value metadata entry that holds the PROJJSON document.
		// That document, not the name, must be the table column's.
		doc := kv.FindValue(key)
		switch {
		case doc == nil && sameCRS(fileCRS, tableCRS):
			// Iceberg Java writes the column's own CRS, "projjson:<table
			// property>", without a key-value entry: Iceberg readers take
			// the type from the table, so the reference resolves there.
		case doc == nil:
			return fmt.Sprintf("has CRS %s in the file, which refers to the file's key-value metadata entry %q, but the file has no such entry, so readers cannot resolve its CRS",
				shorten(fileCRS, 80), key)
		case !sameCRS(*doc, want):
			return fmt.Sprintf("has CRS %s in the file, whose PROJJSON document (key-value metadata %q) is not the table column's: %s expects %s. %s",
				shorten(fileCRS, 80), key, t, crsText(want), notReprojected)
		}
	} else if !sameCRS(fileCRS, want) && !sameCRS(fileCRS, tableCRS) {
		if canonCRS(tableCRS) == "" && isWGS84ID(fileCRS) {
			// The common surprise: a WGS 84 file in a default-CRS column.
			// Name a column that fits the file: its CRS and its own edges.
			suggest := fmt.Sprintf("%s(%s)", kind, strings.TrimSpace(fileCRS))
			if geography && fileAlg != "" && !strings.EqualFold(fileAlg, string(schema.GeographyEdgeSpherical)) {
				suggest = fmt.Sprintf("%s(%s, %s)", kind, strings.TrimSpace(fileCRS), strings.ToLower(fileAlg))
			}
			return fmt.Sprintf("has CRS %s in the file, but the table column is %s with the default CRS, %s. "+
				"Both are WGS 84, but they are different CRS identifiers (axis order can differ), and this check does not treat them as equal. "+
				"Add the file to a table whose column is %s, or rewrite the file without a CRS if its coordinates are longitude, latitude.",
				shorten(strings.TrimSpace(fileCRS), 80), kind, iceberg.DefaultGeoCRS, suggest)
		}
		return fmt.Sprintf("has %s in the file, but the table column is %s and expects %s. %s",
			crsText(fileCRS), t, crsText(want), notReprojected)
	}
	if geography && !strings.EqualFold(fileAlg, tableAlg) {
		return fmt.Sprintf("has %s edges in the file, but the table column is %s, whose edges are %s; readers would interpolate the edges differently; add the file to a table whose column uses %s edges",
			fileAlg, t, tableAlg, fileAlg)
	}
	return ""
}

// notReprojected ends a CRS refusal with what it means and what to do.
const notReprojected = "Values are not reprojected, so readers would place them in the wrong coordinate system. " +
	"Reproject the data first, or add the file to a table whose column has this CRS."

// isWGS84ID reports whether a CRS is an identifier of WGS 84 other than
// the default OGC:CRS84: srid:4326 or EPSG:4326 (any case).
func isWGS84ID(crs string) bool {
	switch canonCRS(crs) {
	case "srid:4326", "epsg:4326":
		return true
	}
	return false
}

// writerGeoCRS is the CRS the BFF's writer puts in a Parquet file for the
// geometry or geography type t: iceberg-go maps the Iceberg type to a
// GeoArrow WKB type (resolving projjson references from props), whose
// Parquet logical type pqarrow writes ("" for the default OGC:CRS84).
func writerGeoCRS(t iceberg.Type, props iceberg.Properties) (string, error) {
	dt, err := table.TypeToArrowTypeWithOptions(t, table.ArrowSchemaOptions{TableProperties: props})
	if err != nil {
		return "", err
	}
	wkb, ok := dt.(*geoarrow.WKBType)
	if !ok {
		return "", fmt.Errorf("unexpected Arrow type %s", dt)
	}
	switch lt := wkb.ParquetLogicalType().(type) {
	case schema.GeometryLogicalType:
		return lt.Crs, nil
	case schema.GeographyLogicalType:
		return lt.Crs, nil
	}
	return "", fmt.Errorf("unexpected Parquet type for %s", t)
}

// canonCRS spells a Parquet CRS for comparison: the default (no CRS, or
// OGC:CRS84) as "", a PROJJSON document as its parsed value re-encoded
// (object keys sorted, numbers and spacing normalized), and an
// "<authority>:<code>" identifier with its authority in lower case
// (EPSG:3857 = epsg:3857, SRID:4326 = srid:4326); the code stays as is.
//
// An EPSG:4326 column also takes files with no CRS (or OGC:CRS84):
// iceberg-go writes EPSG:4326 columns that way and reads such files back
// as either, so the BFF's own files must fit (writerGeoCRS). The reverse is
// not accepted: an OGC:CRS84 column refuses EPSG:4326 files.
func canonCRS(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || strings.EqualFold(s, iceberg.DefaultGeoCRS) {
		return ""
	}
	if strings.HasPrefix(s, "{") {
		var v any
		if json.Unmarshal([]byte(s), &v) == nil {
			if b, err := json.Marshal(v); err == nil {
				return string(b)
			}
		}
		return s
	}
	if auth, code, ok := strings.Cut(s, ":"); ok {
		return strings.ToLower(auth) + ":" + code
	}
	return s
}

func sameCRS(a, b string) bool { return canonCRS(a) == canonCRS(b) }

// projjsonKey returns the key of a "projjson:<key>" CRS (the scheme in any
// case, as iceberg-go reads it).
func projjsonKey(crs string) (string, bool) {
	crs = strings.TrimSpace(crs)
	if len(crs) > len("projjson:") && strings.EqualFold(crs[:len("projjson:")], "projjson:") {
		return crs[len("projjson:"):], true
	}
	return "", false
}

// crsText names a Parquet CRS for messages.
func crsText(s string) string {
	if strings.TrimSpace(s) == "" {
		return "no CRS (OGC:CRS84, the default)"
	}
	if strings.HasPrefix(strings.TrimSpace(s), "{") {
		return "an inline PROJJSON CRS " + shorten(canonCRS(s), 80)
	}
	return "CRS " + shorten(s, 80)
}

func shorten(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

// ---------------------------------------------------------------- variant

// notVariant explains why a field that is not a VARIANT group cannot fill
// a variant column.
func notVariant(n schema.Node) string {
	if g, ok := n.(*schema.GroupNode); ok && !isList(g) && !isMap(g) {
		names := map[string]bool{}
		for _, ch := range children(g) {
			names[ch.Name()] = true
		}
		if names["metadata"] && (names["value"] || names["typed_value"]) {
			return "is a group of metadata and value without the VARIANT annotation, which readers do not read as a variant; " +
				"the file must be written with the annotation (Parquet VARIANT logical type)"
		}
	}
	msg := fmt.Sprintf("is %s in the file, which a variant column cannot read without rewriting the file; a variant column reads a VARIANT group (metadata and value)", describeNode(n))
	if pn, ok := n.(*schema.PrimitiveNode); ok && pn.PhysicalType() == parquet.Types.ByteArray {
		switch pn.LogicalType().(type) {
		case schema.StringLogicalType, schema.JSONLogicalType:
			msg += "; Load data reads JSON text into variant columns"
		}
	}
	return msg
}

// checkVariant checks a VARIANT group against the Variant encoding and,
// when it is shredded, VariantShredding.md. VariantEncoding.md, "Variant in
// Parquet": "The `metadata` field is `required`"; "The `value` field must
// be annotated as `required` for unshredded Variant values, or `optional`
// if parts of the value are shredded as typed Parquet columns".
// VariantShredding.md: "The `value` field may be omitted when shredding
// elements as a specific type. However, at least one of the two fields
// must be present." So an optional value without typed_value, and a
// required one with it, are refused; typed_value is checked as
// checkTypedValue says. p is the column's path for messages. It reports
// whether the group is sound.
func (c *schemaCheck) checkVariant(g *schema.GroupNode, p string) bool {
	before := len(c.problems)
	fields, ok := c.variantFields(g, p, "metadata", "value", "typed_value")
	if !ok {
		c.badVariant = true
		return false
	}
	metadata, value, typed := fields["metadata"], fields["value"], fields["typed_value"]
	switch {
	case metadata == nil:
		c.bad(p, "is a variant group without its metadata field")
	case !isPlainBinary(metadata) || metadata.RepetitionType() != parquet.Repetitions.Required:
		c.bad(joinPath(p, "metadata"), "is %s in the file; a variant's metadata must be a required BYTE_ARRAY without annotation", describeWithRepetition(metadata))
	}
	switch {
	case value == nil && typed == nil:
		c.bad(p, "is a variant group with neither value nor typed_value; it needs at least one")
	case value != nil && !isPlainBinary(value):
		c.bad(joinPath(p, "value"), "is %s in the file; a variant's value must be a BYTE_ARRAY without annotation", describeNode(value))
	case value != nil && typed == nil && value.RepetitionType() != parquet.Repetitions.Required:
		c.bad(joinPath(p, "value"), "is %s, but an unshredded variant's value (no typed_value) must be required (Parquet Variant spec)", repetition(value))
	case value != nil && typed != nil && value.RepetitionType() != parquet.Repetitions.Optional:
		c.bad(joinPath(p, "value"), "is %s, but a shredded variant's value must be optional (Parquet Variant shredding spec)", repetition(value))
	}
	if typed != nil {
		c.checkTypedValue(typed, joinPath(p, "typed_value"))
	}
	if len(c.problems) == before {
		return true
	}
	c.badVariant = true
	return false
}

// variantFields collects the fields of a variant group or of a shredded
// field's group by name, refusing other names and repeated names.
func (c *schemaCheck) variantFields(g *schema.GroupNode, p string, allowed ...string) (map[string]schema.Node, bool) {
	out := map[string]schema.Node{}
	ok := true
	for _, ch := range children(g) {
		name := ch.Name()
		switch {
		case !slices.Contains(allowed, name):
			c.bad(joinPath(p, name), "is not a field a variant may have here (only %s; Parquet Variant shredding spec)", strings.Join(allowed, ", "))
			ok = false
		case out[name] != nil:
			c.bad(joinPath(p, name), "appears twice in the variant group")
			ok = false
		default:
			out[name] = ch
		}
	}
	return out, ok
}

// checkTypedValue checks a shredded typed_value (VariantShredding.md): an
// optional field that is a primitive of the "Shredded Value Types" table,
// an array (a 3-level LIST whose element is a required group of value and
// typed_value), or an object (a group, without annotation, of required
// groups of value and typed_value, one per shredded object field).
func (c *schemaCheck) checkTypedValue(n schema.Node, p string) {
	if n.RepetitionType() != parquet.Repetitions.Optional {
		c.bad(p, "is %s; a shredded variant's typed_value must be optional (Parquet Variant shredding spec)", repetition(n))
		return
	}
	switch t := n.(type) {
	case *schema.PrimitiveNode:
		if !shreddedPrimitive(t) {
			c.bad(p, "is %s, which is not a type a variant may be shredded as (Parquet Variant shredding spec, shredded value types)", describeNode(t))
		}
	case *schema.GroupNode:
		switch {
		case isList(t):
			elem, why := listElement(t)
			if why != "" {
				c.bad(p, "%s", why)
				return
			}
			ep := joinPath(joinPath(p, t.Field(0).Name()), elem.Name())
			eg, ok := elem.(*schema.GroupNode)
			if !ok || isList(eg) || isMap(eg) || isVariant(eg) || elem.RepetitionType() != parquet.Repetitions.Required {
				c.bad(ep, "is %s; a shredded array's element must be a required group of value and typed_value (Parquet Variant shredding spec, arrays)", describeWithRepetition(elem))
				return
			}
			c.checkShreddedField(eg, ep)
		case isMap(t) || isVariant(t) || (t.LogicalType() != nil && !isNoLogical(t.LogicalType())):
			c.bad(p, "is %s; a variant's typed_value may be a primitive, a LIST (array) or a group without annotation (object)", describeNode(t))
		default:
			if t.NumFields() == 0 {
				c.bad(p, "is an empty group; a shredded object has at least one field")
				return
			}
			seen := map[string]bool{}
			for _, ch := range children(t) {
				fp := joinPath(p, ch.Name())
				if seen[ch.Name()] {
					c.bad(fp, "appears twice in the shredded object")
					continue
				}
				seen[ch.Name()] = true
				fg, ok := ch.(*schema.GroupNode)
				if !ok || isList(fg) || isMap(fg) || isVariant(fg) || ch.RepetitionType() != parquet.Repetitions.Required {
					c.bad(fp, "is %s; each field of a shredded object must be a required group of value and typed_value (Parquet Variant shredding spec, objects)", describeWithRepetition(ch))
					continue
				}
				c.checkShreddedField(fg, fp)
			}
		}
	}
}

// checkShreddedField checks the group of one shredded object field or array
// element: an optional binary value, an optional typed_value, or both.
func (c *schemaCheck) checkShreddedField(g *schema.GroupNode, p string) {
	fields, ok := c.variantFields(g, p, "value", "typed_value")
	if !ok {
		return
	}
	value, typed := fields["value"], fields["typed_value"]
	if value == nil && typed == nil {
		c.bad(p, "has neither value nor typed_value; a shredded field needs at least one")
		return
	}
	if value != nil && (!isPlainBinary(value) || value.RepetitionType() != parquet.Repetitions.Optional) {
		c.bad(joinPath(p, "value"), "is %s; a shredded field's value must be an optional BYTE_ARRAY without annotation", describeWithRepetition(value))
	}
	if typed != nil {
		c.checkTypedValue(typed, joinPath(p, "typed_value"))
	}
}

// shreddedPrimitive reports whether a primitive is one of the Parquet types
// a variant value may be shredded as (VariantShredding.md, Shredded Value
// Types): boolean, int8/16/32/64 (signed), float, double, decimal4/8/16,
// date, time (MICROS, not adjusted to UTC), timestamp and timestamptz
// (MICROS or NANOS), binary, string and uuid.
func shreddedPrimitive(pn *schema.PrimitiveNode) bool {
	lt := pn.LogicalType()
	none := lt == nil || isNoLogical(lt)
	signed := func(bits int8) bool {
		il, ok := lt.(schema.IntLogicalType)
		return ok && il.IsSigned() && il.BitWidth() == bits
	}
	decimal := func(maxPrecision int32) bool {
		dl, ok := lt.(schema.DecimalLogicalType)
		return ok && dl.Precision() >= 1 && dl.Precision() <= maxPrecision && dl.Scale() >= 0 && dl.Scale() <= dl.Precision()
	}
	switch pn.PhysicalType() {
	case parquet.Types.Boolean, parquet.Types.Float, parquet.Types.Double:
		return none
	case parquet.Types.Int32:
		_, isDate := lt.(schema.DateLogicalType)
		return none || signed(8) || signed(16) || signed(32) || decimal(9) || isDate
	case parquet.Types.Int64:
		switch l := lt.(type) {
		case schema.TimeLogicalType:
			return l.TimeUnit() == schema.TimeUnitMicros && !l.IsAdjustedToUTC()
		case schema.TimestampLogicalType:
			return l.TimeUnit() == schema.TimeUnitMicros || l.TimeUnit() == schema.TimeUnitNanos
		}
		return none || signed(64) || decimal(18)
	case parquet.Types.ByteArray:
		_, isString := lt.(schema.StringLogicalType)
		return none || isString || decimal(38)
	case parquet.Types.FixedLenByteArray:
		_, isUUID := lt.(schema.UUIDLogicalType)
		return isUUID && pn.TypeLength() == 16 || decimal(38)
	}
	return false
}

// ---------------------------------------------------------------- metrics

// v3Metrics completes the data file iceberg-go built from the footer fm
// for the file's variant, geometry and geography columns (Iceberg spec,
// Manifests: column metrics; Appendix D, bounds):
//
//   - geometry and geography: null counts from the column chunks'
//     statistics (Parquet writes a null_count for these columns, which
//     iceberg-go does not read because their sort order is undefined).
//     Geometry bounds are the corners of the bounding box of the
//     GeospatialStatistics of every chunk (geoBounds); geography gets none,
//     as the BFF's writer: a box over a geography's vertices may not cover
//     its edges, nor tell a box crossing the antimeridian.
//   - variant: value and null counts and the column size from the variant
//     group's metadata field (one value per row, null where the variant
//     is), and no bounds. iceberg-go would compute variant bounds from a
//     shredded file's typed_value statistics; bounds are optional, and
//     those of a file the BFF did not write are not relied on.
//
// Bounds iceberg-go computed for these columns, if any, are dropped. The
// table's metrics modes apply, as columnMetrics resolves them: none keeps
// nothing for the column (and drops what iceberg-go set), counts keeps
// counts and sizes without bounds. sc and props are the table's schema and
// properties; spec is the partition spec the data file was built with.
func v3Metrics(df iceberg.DataFile, fm *metadata.FileMetaData, cols []v3Column, sc *iceberg.Schema, spec iceberg.PartitionSpec, props iceberg.Properties) (iceberg.DataFile, error) {
	lower, upper := cloneMap(df.LowerBoundValues()), cloneMap(df.UpperBoundValues())
	nulls, values, sizes := cloneMap(df.NullValueCounts()), cloneMap(df.ValueCounts()), cloneMap(df.ColumnSizes())
	nans := cloneMap(df.NaNValueCounts())
	leaf := func(path parquet.ColumnPath) int {
		for i := range fm.Schema.NumColumns() {
			if slices.Equal(fm.Schema.Column(i).ColumnPath(), path) {
				return i
			}
		}
		return -1
	}
	for _, col := range cols {
		delete(lower, col.id)
		delete(upper, col.id)
		mode, err := columnMetrics(sc, props, col.id, col.kind == v3Variant)
		if err != nil {
			return nil, err
		}
		if mode == metricsNone {
			for _, m := range []map[int]int64{nulls, values, sizes, nans} {
				delete(m, col.id)
			}
			continue
		}
		switch col.kind {
		case v3Geometry, v3Geography:
			i := leaf(col.path)
			if i < 0 {
				return nil, fmt.Errorf("column %s is missing from the footer", col.path)
			}
			if n, ok := chunkNulls(fm, i); ok {
				nulls[col.id] = n
			}
			if col.kind == v3Geometry && mode == metricsBounds {
				if lo, hi, ok := geoBounds(fm, i); ok {
					lower[col.id], upper[col.id] = lo, hi
				}
			}
		case v3Variant:
			i := leaf(append(slices.Clone(col.path), "metadata"))
			if i < 0 {
				return nil, fmt.Errorf("column %s.metadata is missing from the footer", col.path)
			}
			var count, size int64
			for r := range fm.NumRowGroups() {
				rg := fm.RowGroup(r)
				cc, err := rg.ColumnChunk(i)
				if err != nil {
					return nil, err
				}
				count += cc.NumValues()
				for j := range rg.NumColumns() {
					if p := fm.Schema.Column(j).ColumnPath(); len(p) > len(col.path) && slices.Equal(p[:len(col.path)], col.path) {
						cj, err := rg.ColumnChunk(j)
						if err != nil {
							return nil, err
						}
						size += cj.TotalCompressedSize()
					}
				}
			}
			values[col.id], sizes[col.id] = count, size
			if n, ok := chunkNulls(fm, i); ok {
				nulls[col.id] = n
			} else {
				delete(nulls, col.id)
			}
		}
	}
	b, err := iceberg.NewDataFileBuilder(spec, df.ContentType(), df.FilePath(), df.FileFormat(), df.Partition(), nil, nil, df.Count(), df.FileSizeBytes())
	if err != nil {
		return nil, err
	}
	b.ColumnSizes(sizes).ValueCounts(values).NullValueCounts(nulls).NaNValueCounts(nans).SplitOffsets(df.SplitOffsets())
	if len(lower) > 0 {
		b.LowerBoundValues(lower)
	}
	if len(upper) > 0 {
		b.UpperBoundValues(upper)
	}
	if id := df.SortOrderID(); id != nil {
		b.SortOrderID(*id)
	}
	if k := df.KeyMetadata(); k != nil {
		b.KeyMetadata(k)
	}
	if ids := df.EqualityFieldIDs(); len(ids) > 0 {
		b.EqualityFieldIDs(ids)
	}
	return b.Build(), nil
}

// What a column's metrics mode allows in its data file entry.
type metricsMode int

const (
	metricsNone   metricsMode = iota // nothing
	metricsCounts                    // value and null counts, sizes
	metricsBounds                    // counts and bounds (truncate(N), full)
)

// truncateMode is the metrics mode truncate(N) (Iceberg's
// write.metadata.metrics.* syntax).
var truncateMode = regexp.MustCompile(`^truncate\((\d+)\)$`)

// columnMetrics resolves the metrics mode of the table column id the way
// iceberg-go's statistics plan does when it builds a data file (table
// computeStatsPlan, iceberg-go v0.8.0): write.metadata.metrics.column.<full
// column name>, else write.metadata.metrics.default (truncate(16) when
// unset); none, counts, full or truncate(N) with N > 0, any case. For a
// geometry or geography column truncate(N) means full, and a column nested
// in a struct, list or map (or a top-level one whose name has a dot) gets
// counts at most. A variant column takes its mode as it is. An invalid
// mode is an error, as it is to iceberg-go.
func columnMetrics(sc *iceberg.Schema, props iceberg.Properties, id int, isVariant bool) (metricsMode, error) {
	name, ok := sc.FindColumnName(id)
	if !ok {
		return metricsNone, fmt.Errorf("field id %d is not in the table schema", id)
	}
	raw, ok := props[table.MetricsModeColumnConfPrefix+"."+name]
	if !ok {
		raw = props.Get(table.DefaultWriteMetricsModeKey, table.DefaultWriteMetricsModeDefault)
	}
	var mode metricsMode
	switch m := strings.ToLower(strings.TrimSpace(raw)); {
	case m == "none":
		mode = metricsNone
	case m == "counts":
		mode = metricsCounts
	case m == "full":
		mode = metricsBounds
	case truncateMode.MatchString(m):
		if n, err := strconv.Atoi(truncateMode.FindStringSubmatch(m)[1]); err != nil || n <= 0 {
			return metricsNone, fmt.Errorf("the table's metrics mode %q for column %q is not valid", raw, name)
		}
		mode = metricsBounds
	default:
		return metricsNone, fmt.Errorf("the table's metrics mode %q for column %q is not valid", raw, name)
	}
	if mode == metricsBounds && !isVariant {
		nested := true
		for _, f := range sc.Fields() {
			if f.ID == id {
				nested = strings.Contains(f.Name, ".")
			}
		}
		if nested {
			mode = metricsCounts
		}
	}
	return mode, nil
}

func cloneMap[V any](m map[int]V) map[int]V {
	out := make(map[int]V, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// chunkNulls sums the null_count of leaf column i over the row groups,
// read from the footer as written: arrow-go hides the statistics of a
// column whose sort order is undefined (GEOMETRY, GEOGRAPHY), though their
// null count does not depend on an order. ok is false when a chunk has no
// null count, or a count that cannot be right.
func chunkNulls(fm *metadata.FileMetaData, i int) (n int64, ok bool) {
	for r := range fm.RowGroups {
		c, ok := chunkNullsOf(fm, r, i)
		if !ok {
			return 0, false
		}
		n += c
	}
	return n, true
}

// chunkNullsOf is the null_count of leaf column i in row group r.
func chunkNullsOf(fm *metadata.FileMetaData, r, i int) (int64, bool) {
	rg := fm.RowGroups[r]
	if rg == nil || i >= len(rg.Columns) || rg.Columns[i] == nil || rg.Columns[i].MetaData == nil {
		return 0, false
	}
	md := rg.Columns[i].MetaData
	if md.Statistics == nil || md.Statistics.NullCount == nil {
		return 0, false
	}
	if c := *md.Statistics.NullCount; c >= 0 && c <= md.NumValues {
		return c, true
	}
	return 0, false
}

// geoBounds is the bounding box of geometry leaf column i over the file:
// the union of the GeospatialStatistics bounding boxes of its chunks
// (parquet-format, Geospatial Types: bbox), as Iceberg bounds (the spec's
// x:y[:z][:m] single values, little-endian doubles, z NaN when only m is
// set; the same serialization iceberg-go writes for Load data). Every
// chunk that holds a value needs a box of finite coordinates; Z and M are
// included only when every chunk has them and its geometry types all carry
// them, so a box never claims a dimension some geometry lacks. ok is false
// when there is no usable box.
func geoBounds(fm *metadata.FileMetaData, i int) (lower, upper []byte, ok bool) {
	var lo, hi [4]float64 // x, y, z, m
	for d := range lo {
		lo[d], hi[d] = math.Inf(1), math.Inf(-1)
	}
	hasZ, hasM, boxed := true, true, false
	finite := func(a, b float64) bool {
		return !math.IsNaN(a) && !math.IsNaN(b) && !math.IsInf(a, 0) && !math.IsInf(b, 0) && a <= b
	}
	for r := range fm.NumRowGroups() {
		cc, err := fm.RowGroup(r).ColumnChunk(i)
		if err != nil {
			return nil, nil, false
		}
		if nulls, known := chunkNullsOf(fm, r, i); known && nulls == cc.NumValues() {
			continue // only nulls: nothing to bound
		}
		gs := cc.GeoStatistics()
		if gs == nil || !gs.HasBoundingBox() || !finite(gs.XMin(), gs.XMax()) || !finite(gs.YMin(), gs.YMax()) {
			return nil, nil, false
		}
		boxed = true
		lo[0], hi[0] = min(lo[0], gs.XMin()), max(hi[0], gs.XMax())
		lo[1], hi[1] = min(lo[1], gs.YMin()), max(hi[1], gs.YMax())
		types := gs.GeometryTypes()
		allDims := func(dims ...int32) bool {
			if len(types) == 0 {
				return false
			}
			for _, t := range types {
				if !slices.Contains(dims, t/1000) {
					return false
				}
			}
			return true
		}
		if hasZ = hasZ && gs.HasZ() && finite(gs.ZMin(), gs.ZMax()) && allDims(1, 3); hasZ {
			lo[2], hi[2] = min(lo[2], gs.ZMin()), max(hi[2], gs.ZMax())
		}
		if hasM = hasM && gs.HasM() && finite(gs.MMin(), gs.MMax()) && allDims(2, 3); hasM {
			lo[3], hi[3] = min(lo[3], gs.MMin()), max(hi[3], gs.MMax())
		}
	}
	if !boxed {
		return nil, nil, false
	}
	return geoPoint(lo, hasZ, hasM), geoPoint(hi, hasZ, hasM), true
}

// geoPoint serializes a bound corner: x:y, x:y:z, x:y:NaN:m or x:y:z:m.
func geoPoint(v [4]float64, hasZ, hasM bool) []byte {
	coords := v[:2]
	switch {
	case hasZ && hasM:
		coords = v[:]
	case hasZ:
		coords = v[:3]
	case hasM:
		coords = []float64{v[0], v[1], math.NaN(), v[3]}
	}
	out := make([]byte, 0, 8*len(coords))
	for _, c := range coords {
		out = binary.LittleEndian.AppendUint64(out, math.Float64bits(c))
	}
	return out
}
