package load

// Adding existing Parquet files (docs/DATA_LOADING.md §3.3, Phase 3): the
// check that a file can join a table as it is. Nothing is rewritten, so
// every reader (Spark, Trino, PyIceberg, DuckDB) must read the file's
// physical and logical types as the table's types. The check is strict:
// a type passes only when it is what an Iceberg writer would have written,
// or one of the promotions the spec allows and readers apply to evolved
// tables (int -> long, float -> double, a decimal widened to more digits at
// the same scale). Variant, geometry and geography columns (format version
// 3) are checked in importv3.go.

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/apache/arrow-go/v18/parquet"
	"github.com/apache/arrow-go/v18/parquet/metadata"
	"github.com/apache/arrow-go/v18/parquet/schema"
	"github.com/apache/iceberg-go"

	"github.com/arturborycki/aistore-ui/backend/internal/load/source"
)

// reservedFieldIDs is the first field id Iceberg reserves for metadata
// columns (_file, _pos, _row_id, ...): Integer.MAX_VALUE - 200.
const reservedFieldIDs = math.MaxInt32 - 200

// Ways a file's columns are matched to the table's.
const (
	matchByID   = "id"
	matchByName = "name"
)

// schemaCheck collects the problems (blocking) and warnings of one file.
type schemaCheck struct {
	byID     bool
	table    *iceberg.Schema
	props    iceberg.Properties        // the table's, for projjson CRS references
	kv       metadata.KeyValueMetadata // the file's, for projjson CRS references
	used     map[int]string            // table field id -> file column path
	problems []source.Warning
	warnings []source.Warning
	// v3 lists the file's variant, geometry and geography columns that fit
	// the table, whose metrics the import completes (importv3.go).
	v3 []v3Column
	// badVariant: a variant group of the file has a layout the spec does
	// not allow (one closing hint per file).
	badVariant bool
}

func (c *schemaCheck) bad(path, format string, a ...any) {
	c.problems = append(c.problems, source.Warning{Column: path, Message: fmt.Sprintf(format, a...), Blocking: true})
}

func (c *schemaCheck) warn(path, format string, a ...any) {
	c.warnings = append(c.warnings, source.Warning{Column: path, Message: fmt.Sprintf(format, a...)})
}

// checkImportSchema matches a Parquet file's columns to the table schema
// and checks every matched type. Columns are matched by Iceberg field id
// when the file has them (every field), else by name through nm, the
// table's name mapping (its schema.name-mapping.default, or one derived
// from the current schema), exactly as readers will resolve them. A file
// with ids on some fields only is refused. kv is the file's key-value
// metadata and props are the table's properties (a geometry CRS may refer
// to either); v3 lists the file's variant, geometry and geography columns
// when it fits.
func checkImportSchema(fs *schema.Schema, kv metadata.KeyValueMetadata, table *iceberg.Schema, nm iceberg.NameMapping, props iceberg.Properties) (matchedBy string, problems, warnings []source.Warning, v3 []v3Column) {
	c := &schemaCheck{table: table, props: props, kv: kv, used: map[int]string{}}
	root := fs.Root()
	nodes := children(root)
	with, total := 0, 0
	for _, n := range nodes {
		countIDs(n, &with, &total)
	}
	switch {
	case total > 0 && with == total:
		c.byID, matchedBy = true, matchByID
	case with == 0:
		matchedBy = matchByName
	default:
		c.bad("", "the file has Iceberg field ids on %d of its %d fields; readers need them on every field or on none", with, total)
		return "", c.problems, nil, nil
	}
	c.matchFields(nodes, table.Fields(), []iceberg.MappedField(nm), "")
	if c.badVariant {
		c.bad("", "The file's writer produced a variant layout the Parquet spec does not allow. Fix the writer, or try Load data, which reads the values and writes a new file when it can read them.")
	}
	if len(c.problems) > 0 {
		c.v3 = nil
	}
	return matchedBy, c.problems, c.warnings, c.v3
}

func children(g *schema.GroupNode) []schema.Node {
	out := make([]schema.Node, g.NumFields())
	for i := range out {
		out[i] = g.Field(i)
	}
	return out
}

// countIDs counts the fields that carry an id in the tree of n: struct
// fields, list elements, map keys and values (not the repeated groups
// between them, which Iceberg never numbers). A variant group carries its
// column's id; its metadata, value and typed_value fields belong to the
// Variant encoding and have none (Iceberg's Parquet writers number only the
// group, and readers ignore ids inside it), so they are not counted.
func countIDs(n schema.Node, with, total *int) {
	*total++
	if n.FieldID() >= 0 {
		*with++
	}
	g, ok := n.(*schema.GroupNode)
	if !ok {
		return
	}
	switch {
	case isVariant(g):
		// metadata, value and typed_value are not counted
	case isList(g):
		if elem, why := listElement(g); why == "" {
			countIDs(elem, with, total)
		}
	case isMap(g):
		if k, v, why := mapEntry(g); why == "" {
			countIDs(k, with, total)
			countIDs(v, with, total)
		}
	default:
		for _, ch := range children(g) {
			countIDs(ch, with, total)
		}
	}
}

func isList(g *schema.GroupNode) bool {
	_, ok := g.LogicalType().(schema.ListLogicalType)
	return ok || g.ConvertedType() == schema.ConvertedTypes.List
}

func isMap(g *schema.GroupNode) bool {
	_, ok := g.LogicalType().(schema.MapLogicalType)
	return ok || g.ConvertedType() == schema.ConvertedTypes.Map || g.ConvertedType() == schema.ConvertedTypes.MapKeyValue
}

// listElement returns the element of a LIST in the standard 3-level layout
// (<list> LIST { repeated group <any> { <element> } }), the one Iceberg
// writes. Older 2-level layouts are ambiguous to readers and refused.
func listElement(g *schema.GroupNode) (schema.Node, string) {
	const why = "uses a LIST layout other than the standard 3-level one, which Iceberg readers may read differently"
	if g.NumFields() != 1 {
		return nil, why
	}
	rep, ok := g.Field(0).(*schema.GroupNode)
	if !ok || rep.RepetitionType() != parquet.Repetitions.Repeated || rep.NumFields() != 1 ||
		rep.Name() == "array" || strings.HasSuffix(rep.Name(), "_tuple") {
		return nil, why
	}
	return rep.Field(0), ""
}

// mapEntry returns the key and value of a MAP (<map> MAP { repeated group
// key_value { required <key>; <value> } }).
func mapEntry(g *schema.GroupNode) (key, value schema.Node, why string) {
	const bad = "uses a MAP layout other than the standard one (a repeated key/value group)"
	if g.NumFields() != 1 {
		return nil, nil, bad
	}
	kv, ok := g.Field(0).(*schema.GroupNode)
	if !ok || kv.RepetitionType() != parquet.Repetitions.Repeated || kv.NumFields() != 2 {
		return nil, nil, bad
	}
	return kv.Field(0), kv.Field(1), ""
}

func joinPath(path, name string) string {
	if path == "" {
		return name
	}
	return path + "." + name
}

func findField(fields []iceberg.NestedField, id int) *iceberg.NestedField {
	for i := range fields {
		if fields[i].ID == id {
			return &fields[i]
		}
	}
	return nil
}

func findMapped(fields []iceberg.MappedField, name string) *iceberg.MappedField {
	for i := range fields {
		if slices.Contains(fields[i].Names, name) {
			return &fields[i]
		}
	}
	return nil
}

// matchFields matches the file's fields at one struct level to the table's.
func (c *schemaCheck) matchFields(nodes []schema.Node, fields []iceberg.NestedField, nm []iceberg.MappedField, path string) {
	for _, n := range nodes {
		p := joinPath(path, n.Name())
		var tf *iceberg.NestedField
		var sub []iceberg.MappedField
		if c.byID {
			id := int(n.FieldID())
			if tf = findField(fields, id); tf == nil {
				switch other, ok := c.table.FindColumnName(id); {
				case id >= reservedFieldIDs:
					c.bad(p, "has field id %d, which Iceberg reserves for metadata columns", id)
				case ok:
					c.bad(p, "has field id %d, which belongs to table column %q elsewhere in the table", id, other)
				default:
					// Readers would ignore it, but iceberg-go cannot build the
					// data file's metrics for a column the table lacks.
					c.bad(p, "has field id %d, which the table does not have; a file may only have the table's columns, so add the column to the table first, or use Load data, which leaves it out", id)
				}
				continue
			}
		} else {
			mf := findMapped(nm, n.Name())
			if mf == nil || mf.FieldID == nil {
				// Java readers ignore such a column, but iceberg-go (and so
				// the BFF's own reads) refuses a file without field ids that
				// has a column the name mapping does not list.
				c.bad(p, "is not a column of the table, and a file without field ids may only have the table's columns (some readers refuse others); add the column to the table first, or use Load data, which leaves it out")
				continue
			}
			if tf = findField(fields, *mf.FieldID); tf == nil {
				c.warn(p, "maps to field id %d in the table's name mapping, which the current schema does not have here; readers ignore it", *mf.FieldID)
				continue
			}
			sub = mf.Fields
		}
		if prev, dup := c.used[tf.ID]; dup {
			c.bad(p, "and %s both match table column %q", prev, tf.Name)
			continue
		}
		c.used[tf.ID] = p
		c.compare(n, *tf, p, sub)
	}
	for _, f := range fields {
		if _, ok := c.used[f.ID]; !ok && f.Required {
			c.bad(joinPath(path, f.Name), "is required in the table but the file does not have it")
		}
	}
}

// compare checks one matched field: repetition, then its type.
func (c *schemaCheck) compare(n schema.Node, tf iceberg.NestedField, p string, nm []iceberg.MappedField) {
	if n.RepetitionType() == parquet.Repetitions.Repeated {
		c.bad(p, "is a repeated field without a LIST annotation, which Iceberg does not read")
		return
	}
	if tf.Required && n.RepetitionType() != parquet.Repetitions.Required {
		c.bad(p, "is optional in the file (it may hold nulls) but required in the table")
	}
	g, isGroup := n.(*schema.GroupNode)
	if _, variantCol := tf.Type.(iceberg.VariantType); isGroup && isVariant(g) && !variantCol {
		c.bad(p, "is a VARIANT group in the file, which a %s column cannot read without rewriting the file; it needs a variant column (format version 3)", typeName(tf.Type))
		return
	}
	switch t := tf.Type.(type) {
	case *iceberg.StructType:
		if !isGroup || isList(g) || isMap(g) || isVariant(g) {
			c.bad(p, "is %s in the file, but the table column is a struct", describeNode(n))
			return
		}
		c.matchFields(children(g), t.FieldList, nm, p)
	case *iceberg.ListType:
		if !isGroup || !isList(g) {
			c.bad(p, "is %s in the file, but the table column is a list", describeNode(n))
			return
		}
		elem, why := listElement(g)
		if why != "" {
			c.bad(p, "%s", why)
			return
		}
		c.compareChild(elem, iceberg.NestedField{ID: t.ElementID, Name: "element", Type: t.Element, Required: t.ElementRequired}, p+".element", nm)
	case *iceberg.MapType:
		if !isGroup || !isMap(g) {
			c.bad(p, "is %s in the file, but the table column is a map", describeNode(n))
			return
		}
		k, v, why := mapEntry(g)
		if why != "" {
			c.bad(p, "%s", why)
			return
		}
		c.compareChild(k, iceberg.NestedField{ID: t.KeyID, Name: "key", Type: t.KeyType, Required: true}, p+".key", nm)
		c.compareChild(v, iceberg.NestedField{ID: t.ValueID, Name: "value", Type: t.ValueType, Required: t.ValueRequired}, p+".value", nm)
	case iceberg.VariantType:
		// The group's fields are the Variant encoding, not table columns:
		// they are checked against the spec rather than matched.
		if !isGroup || !isVariant(g) {
			c.bad(p, "%s", notVariant(n))
			return
		}
		if c.checkVariant(g, p) {
			c.v3 = append(c.v3, v3Column{id: tf.ID, kind: v3Variant, path: schema.ColumnPathFromNode(g)})
		}
	case iceberg.GeometryType, iceberg.GeographyType:
		pn, ok := n.(*schema.PrimitiveNode)
		if !ok {
			c.bad(p, "is %s in the file, but the table column is %s", describeNode(n), tf.Type)
			return
		}
		if msg := geoFits(pn, tf.Type, c.props, c.kv); msg != "" {
			c.bad(p, "%s", msg)
			return
		}
		kind := v3Geometry
		if _, ok := tf.Type.(iceberg.GeographyType); ok {
			kind = v3Geography
		}
		c.v3 = append(c.v3, v3Column{id: tf.ID, kind: kind, path: schema.ColumnPathFromNode(pn)})
	default:
		pn, ok := n.(*schema.PrimitiveNode)
		if !ok {
			c.bad(p, "is %s in the file, but the table column is %s", describeNode(n), tf.Type)
			return
		}
		if msg := primitiveFits(pn, tf.Type); msg != "" {
			c.bad(p, "%s", msg)
		}
	}
}

// compareChild checks a list element or a map key or value: matched by its
// id, or by its name in the table's name mapping ("element", "key", "value").
func (c *schemaCheck) compareChild(n schema.Node, tf iceberg.NestedField, p string, nm []iceberg.MappedField) {
	var sub []iceberg.MappedField
	if c.byID {
		if int(n.FieldID()) != tf.ID {
			c.bad(p, "has field id %d, but the table's %s has id %d", n.FieldID(), tf.Name, tf.ID)
			return
		}
	} else {
		mf := findMapped(nm, n.Name())
		if mf == nil || mf.FieldID == nil || *mf.FieldID != tf.ID {
			c.bad(p, "is named %q in the file; readers find the %s through the table's name mapping, which names it %q", n.Name(), tf.Name, tf.Name)
			return
		}
		sub = mf.Fields
	}
	c.compare(n, tf, p, sub)
}

// primitiveFits reports why a Parquet primitive column cannot be read as
// the Iceberg type t without rewriting the file ("" when it can).
func primitiveFits(pn *schema.PrimitiveNode, t iceberg.Type) string {
	phys := pn.PhysicalType()
	lt := pn.LogicalType()
	none := lt == nil || isNoLogical(lt)
	signedInt := func(bits int8) bool {
		if none {
			return true
		}
		il, ok := lt.(schema.IntLogicalType)
		return ok && il.BitWidth() == bits && il.IsSigned()
	}
	tsUnit := func(unit schema.TimeUnitType, utc bool) bool {
		ts, ok := lt.(schema.TimestampLogicalType)
		return ok && phys == parquet.Types.Int64 && ts.TimeUnit() == unit && ts.IsAdjustedToUTC() == utc
	}
	ok := false
	switch tt := t.(type) {
	case iceberg.BooleanType:
		ok = phys == parquet.Types.Boolean && none
	case iceberg.Int32Type:
		ok = phys == parquet.Types.Int32 && signedInt(32)
	case iceberg.Int64Type:
		ok = phys == parquet.Types.Int64 && signedInt(64) || phys == parquet.Types.Int32 && signedInt(32)
	case iceberg.Float32Type:
		ok = phys == parquet.Types.Float && none
	case iceberg.Float64Type:
		ok = (phys == parquet.Types.Double || phys == parquet.Types.Float) && none
	case iceberg.DecimalType:
		if dl, isDec := lt.(schema.DecimalLogicalType); isDec && int(dl.Scale()) == tt.Scale() && int(dl.Precision()) <= tt.Precision() {
			p := dl.Precision()
			ok = phys == parquet.Types.Int32 && p <= 9 || phys == parquet.Types.Int64 && p <= 18 || phys == parquet.Types.FixedLenByteArray
		}
	case iceberg.DateType:
		_, isDate := lt.(schema.DateLogicalType)
		ok = phys == parquet.Types.Int32 && isDate
	case iceberg.TimeType:
		tl, isTime := lt.(schema.TimeLogicalType)
		ok = phys == parquet.Types.Int64 && isTime && tl.TimeUnit() == schema.TimeUnitMicros
	case iceberg.TimestampType:
		ok = tsUnit(schema.TimeUnitMicros, false)
	case iceberg.TimestampTzType:
		ok = tsUnit(schema.TimeUnitMicros, true)
	case iceberg.TimestampNsType:
		ok = tsUnit(schema.TimeUnitNanos, false)
	case iceberg.TimestampTzNsType:
		ok = tsUnit(schema.TimeUnitNanos, true)
	case iceberg.StringType:
		_, isStr := lt.(schema.StringLogicalType)
		ok = phys == parquet.Types.ByteArray && isStr
	case iceberg.UUIDType:
		_, isUUID := lt.(schema.UUIDLogicalType)
		ok = phys == parquet.Types.FixedLenByteArray && pn.TypeLength() == 16 && isUUID
	case iceberg.FixedType:
		ok = phys == parquet.Types.FixedLenByteArray && pn.TypeLength() == tt.Len() && none
	case iceberg.BinaryType:
		ok = phys == parquet.Types.ByteArray && none
	default:
		return fmt.Sprintf("is a %s column in the table, which existing files cannot fill; use Load data instead", t)
	}
	if ok {
		return ""
	}
	msg := fmt.Sprintf("is %s in the file, which a %s column cannot read without rewriting the file", describeNode(pn), t)
	switch {
	case phys == parquet.Types.Int96:
		msg += "; INT96 timestamps (old Spark and Impala files) must be converted, which Load data does"
	case isTimestampUnit(lt, schema.TimeUnitMillis):
		msg += "; Iceberg stores microseconds, and Load data converts the values"
	case isTimestampUnit(lt, schema.TimeUnitNanos) && (t.Equals(iceberg.PrimitiveTypes.Timestamp) || t.Equals(iceberg.PrimitiveTypes.TimestampTz)):
		msg += "; nanosecond timestamps need a timestamp_ns column (format version 3)"
	case isGeoLogical(lt):
		msg += "; it needs a geometry or geography column (format version 3)"
	}
	return msg
}

func isNoLogical(lt schema.LogicalType) bool {
	switch lt.(type) {
	case schema.NoLogicalType, *schema.NoLogicalType:
		return true
	}
	return false
}

func isTimestampUnit(lt schema.LogicalType, unit schema.TimeUnitType) bool {
	ts, ok := lt.(schema.TimestampLogicalType)
	return ok && ts.TimeUnit() == unit
}

// typeName names a table column's type for messages: "struct", "list" and
// "map" for nested types (their full type can be long), else the type.
func typeName(t iceberg.Type) string {
	switch t.(type) {
	case *iceberg.StructType:
		return "struct"
	case *iceberg.ListType:
		return "list"
	case *iceberg.MapType:
		return "map"
	}
	return t.String()
}

// describeNode names a Parquet field's type for messages, e.g.
// "INT64 TIMESTAMP(MILLIS, UTC)" or "a group (struct)".
func describeNode(n schema.Node) string {
	g, ok := n.(*schema.GroupNode)
	if ok {
		switch {
		case isList(g):
			return "a list"
		case isMap(g):
			return "a map"
		case isVariant(g):
			return "a VARIANT group"
		}
		return "a group (struct)"
	}
	pn := n.(*schema.PrimitiveNode)
	s := pn.PhysicalType().String()
	if pn.PhysicalType() == parquet.Types.FixedLenByteArray {
		s += "(" + strconv.Itoa(pn.TypeLength()) + ")"
	}
	lt := pn.LogicalType()
	unit := func(u schema.TimeUnitType) string {
		switch u {
		case schema.TimeUnitMillis:
			return "MILLIS"
		case schema.TimeUnitMicros:
			return "MICROS"
		case schema.TimeUnitNanos:
			return "NANOS"
		}
		return "?"
	}
	switch l := lt.(type) {
	case nil:
	case schema.StringLogicalType:
		s += " STRING"
	case schema.DateLogicalType:
		s += " DATE"
	case schema.UUIDLogicalType:
		s += " UUID"
	case schema.DecimalLogicalType:
		s += fmt.Sprintf(" DECIMAL(%d, %d)", l.Precision(), l.Scale())
	case schema.IntLogicalType:
		sign := "signed"
		if !l.IsSigned() {
			sign = "unsigned"
		}
		s += fmt.Sprintf(" INT(%d, %s)", l.BitWidth(), sign)
	case schema.TimestampLogicalType:
		tz := "local"
		if l.IsAdjustedToUTC() {
			tz = "UTC"
		}
		s += fmt.Sprintf(" TIMESTAMP(%s, %s)", unit(l.TimeUnit()), tz)
	case schema.TimeLogicalType:
		s += fmt.Sprintf(" TIME(%s)", unit(l.TimeUnit()))
	default:
		if !isNoLogical(lt) {
			// Parquet spells logical types in upper case (GEOMETRY(crs=…),
			// JSON, ENUM); arrow-go's names are capitalized.
			name, rest, _ := strings.Cut(lt.String(), "(")
			if rest != "" {
				rest = "(" + rest
			}
			s += " " + strings.ToUpper(name) + rest
		}
	}
	return s
}
