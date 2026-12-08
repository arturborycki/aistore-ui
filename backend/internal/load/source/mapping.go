package source

import (
	"fmt"
	"strings"

	"github.com/apache/iceberg-go"
)

// conversion says how values of one type load into another.
type conversion struct {
	ok   bool   // false: impossible (blocking)
	note string // set for lossy or checked-per-value conversions
	// hint: the note only says how values are read (text as JSON, WKT,
	// GeoJSON...) into a variant or geometry column, which is the point of
	// such a mapping, not a problem (Warning.Hint).
	hint bool
}

var okConv = conversion{ok: true}

func noConv(format string, a ...any) conversion {
	return conversion{note: fmt.Sprintf(format, a...)}
}

func lossy(format string, a ...any) conversion {
	return conversion{ok: true, note: fmt.Sprintf(format, a...)}
}

// readAs is a conversion into a v3 type whose note says how values are read.
func readAs(format string, a ...any) conversion {
	return conversion{ok: true, note: fmt.Sprintf(format, a...), hint: true}
}

func isTimestamp(t iceberg.Type) (tz, nanos, ok bool) {
	switch t.(type) {
	case iceberg.TimestampType:
		return false, false, true
	case iceberg.TimestampTzType:
		return true, false, true
	case iceberg.TimestampNsType:
		return false, true, true
	case iceberg.TimestampTzNsType:
		return true, true, true
	}
	return false, false, false
}

func isNested(t iceberg.Type) bool {
	switch t.(type) {
	case *iceberg.StructType, *iceberg.ListType, *iceberg.MapType:
		return true
	}
	return false
}

// loadable reports whether the loader can write the target type at all.
func loadable(t iceberg.Type) bool {
	switch t := t.(type) {
	case iceberg.BooleanType, iceberg.Int32Type, iceberg.Int64Type, iceberg.Float32Type, iceberg.Float64Type,
		iceberg.DecimalType, iceberg.DateType, iceberg.TimeType, iceberg.TimestampType, iceberg.TimestampTzType,
		iceberg.TimestampNsType, iceberg.TimestampTzNsType, iceberg.StringType, iceberg.UUIDType,
		iceberg.BinaryType, iceberg.FixedType, iceberg.UnknownType,
		iceberg.VariantType, iceberg.GeometryType, iceberg.GeographyType:
		return true
	case *iceberg.StructType:
		for _, f := range t.FieldList {
			if !loadable(f.Type) {
				return false
			}
		}
		return true
	case *iceberg.ListType:
		return loadable(t.Element)
	case *iceberg.MapType:
		return loadable(t.KeyType) && loadable(t.ValueType)
	}
	return false
}

// convertible classifies loading values of type from into a column of type
// to. The same rules drive CheckMapping and the readers.
func convertible(from, to iceberg.Type) conversion {
	if !loadable(to) {
		return noConv("%s columns cannot be loaded yet", to)
	}
	if _, ok := to.(iceberg.UnknownType); ok {
		return noConv("the table column's type is unknown; retype it before loading data")
	}
	if from.Equals(to) && !isNested(to) {
		return okConv
	}
	switch to.(type) {
	case iceberg.VariantType:
		return toVariant(from)
	case iceberg.GeometryType, iceberg.GeographyType:
		return toGeo(from, to)
	}
	switch from.(type) {
	case iceberg.VariantType, iceberg.GeometryType, iceberg.GeographyType:
		return noConv("%s values cannot be loaded into a %s column", from, to)
	}
	switch f := from.(type) {
	case *iceberg.StructType, *iceberg.ListType, *iceberg.MapType:
		return convertibleNested(from, to)
	case iceberg.UnknownType:
		if _, ok := to.(iceberg.StringType); ok {
			return okConv
		}
		if isNested(to) {
			return noConv("a %s column cannot be loaded from text", to)
		}
		return lossy("the sample has no values; values are read as %s and ones that do not parse fail the load", to)
	case iceberg.StringType:
		if isNested(to) {
			return noConv("a %s column cannot be loaded from text", to)
		}
		if _, ok := to.(iceberg.StringType); ok {
			return okConv
		}
		return lossy("text is read as %s; values that do not parse fail the load", to)
	case iceberg.DecimalType:
		return fromDecimal(f, to)
	}
	if _, ok := to.(iceberg.StringType); ok {
		if _, isBin := from.(iceberg.BinaryType); isBin {
			return lossy("bytes are loaded as text; values that are not UTF-8 fail the load")
		}
		if _, isFix := from.(iceberg.FixedType); isFix {
			return lossy("bytes are loaded as text; values that are not UTF-8 fail the load")
		}
		return okConv
	}
	if _, ok := to.(iceberg.BooleanType); ok {
		switch from.(type) {
		case iceberg.Int32Type, iceberg.Int64Type:
			return lossy("only 0 and 1 load as booleans; other values fail the load")
		}
	}
	switch from.(type) {
	case iceberg.Int32Type:
		switch t := to.(type) {
		case iceberg.Int64Type, iceberg.Float64Type:
			return okConv
		case iceberg.Float32Type:
			return lossy("int values above 2^24 lose precision as float")
		case iceberg.DecimalType:
			if t.Precision()-t.Scale() >= 10 {
				return okConv
			}
			return lossy("values that do not fit %s fail the load", t)
		}
	case iceberg.Int64Type:
		switch t := to.(type) {
		case iceberg.Int32Type:
			return lossy("values outside the int range fail the load")
		case iceberg.Float64Type:
			return lossy("long values above 2^53 lose precision as double")
		case iceberg.Float32Type:
			return lossy("long values above 2^24 lose precision as float")
		case iceberg.DecimalType:
			if t.Precision()-t.Scale() >= 19 {
				return okConv
			}
			return lossy("values that do not fit %s fail the load", t)
		}
	case iceberg.Float32Type:
		switch t := to.(type) {
		case iceberg.Float64Type:
			return okConv
		case iceberg.DecimalType:
			return lossy("values that do not fit %s exactly fail the load", t)
		}
	case iceberg.Float64Type:
		switch t := to.(type) {
		case iceberg.Float32Type:
			return lossy("double values lose precision as float; values beyond its range fail the load")
		case iceberg.DecimalType:
			return lossy("values that do not fit %s exactly fail the load", t)
		}
	case iceberg.DateType:
		if _, _, ok := isTimestamp(to); ok {
			return lossy("dates load as midnight")
		}
	case iceberg.TimestampType, iceberg.TimestampTzType, iceberg.TimestampNsType, iceberg.TimestampTzNsType:
		ftz, fns, _ := isTimestamp(from)
		ttz, tns, ok := isTimestamp(to)
		if !ok {
			break
		}
		var notes []string
		if fns && !tns {
			notes = append(notes, "nanoseconds are truncated to microseconds")
		}
		if ftz && !ttz {
			notes = append(notes, "values are converted to UTC and the time zone is dropped")
		} else if !ftz && ttz {
			notes = append(notes, "values without a time zone are read as UTC")
		}
		if len(notes) == 0 {
			return okConv
		}
		return lossy("%s", strings.Join(notes, "; "))
	case iceberg.FixedType:
		switch to.(type) {
		case iceberg.BinaryType:
			return okConv
		}
	case iceberg.BinaryType:
		if t, ok := to.(iceberg.FixedType); ok {
			return lossy("values that are not exactly %d bytes fail the load", t.Len())
		}
	}
	return noConv("%s values cannot be loaded into a %s column", from, to)
}

// Notes for the text conversions into v3 types.
const (
	jsonTextNote = "text is read as JSON; values that are not valid JSON fail the load (text values must be quoted, e.g. \"abc\")"
	geoTextNote  = "text is read as WKT, hexadecimal WKB or GeoJSON; values that do not parse fail the load"
)

// toVariant classifies loading a column of type from into a variant column:
// a variant column, or JSON text.
func toVariant(from iceberg.Type) conversion {
	switch from.(type) {
	case iceberg.VariantType:
		return okConv
	case iceberg.StringType, iceberg.UnknownType:
		return readAs(jsonTextNote)
	}
	return noConv("%s values cannot be loaded into a variant column; only variant columns and JSON text can", from)
}

// toGeo classifies loading a column of type from into a geometry or
// geography column: the same type with the same parameters, WKB bytes, or
// text.
func toGeo(from, to iceberg.Type) conversion {
	switch from.(type) {
	case iceberg.GeometryType, iceberg.GeographyType:
		if fmt.Sprintf("%T", from) != fmt.Sprintf("%T", to) {
			return noConv("%s values cannot be loaded into a %s column (Iceberg keeps geometry and geography apart)", from, to)
		}
		return noConv("the file's %s differs from the column's %s; values are not reprojected", from, to)
	case iceberg.BinaryType:
		return readAs("bytes are read as WKB; values that are not WKB fail the load")
	case iceberg.StringType, iceberg.UnknownType:
		return readAs(geoTextNote)
	}
	return noConv("%s values cannot be loaded into a %s column; only WKB bytes and WKT, hex WKB or GeoJSON text can", from, to)
}

// textConvertible is convertible for CSV and Excel input, whose values are
// text whatever type the preview inferred: a variant column reads them as
// JSON (a number or true is JSON already), a geometry column as WKT, hex
// WKB or GeoJSON.
func textConvertible(from, to iceberg.Type) conversion {
	switch to.(type) {
	case iceberg.VariantType, iceberg.GeometryType, iceberg.GeographyType:
		if isNested(from) {
			break
		}
		return convertible(iceberg.PrimitiveTypes.String, to)
	}
	return convertible(from, to)
}

func fromDecimal(f iceberg.DecimalType, to iceberg.Type) conversion {
	switch t := to.(type) {
	case iceberg.DecimalType:
		if t.Scale() >= f.Scale() && t.Precision()-t.Scale() >= f.Precision()-f.Scale() {
			return okConv
		}
		return lossy("values that do not fit %s exactly fail the load", t)
	case iceberg.Float64Type, iceberg.Float32Type:
		return lossy("decimal values lose precision as %s", t)
	case iceberg.Int32Type, iceberg.Int64Type:
		if f.Scale() == 0 {
			return lossy("values outside the %s range fail the load", t)
		}
	case iceberg.StringType:
		return okConv
	}
	return noConv("%s values cannot be loaded into a %s column", f, to)
}

func convertibleNested(from, to iceberg.Type) conversion {
	var notes []string
	child := func(name string, c conversion) bool {
		if c.note != "" {
			notes = append(notes, name+": "+c.note)
		}
		return c.ok
	}
	switch f := from.(type) {
	case *iceberg.StructType:
		t, ok := to.(*iceberg.StructType)
		if !ok {
			break
		}
		for _, tf := range t.FieldList {
			ff, found := findField(f.FieldList, tf.Name)
			if !found {
				if tf.Required {
					return noConv("required field %q has no match in the file", tf.Name)
				}
				continue
			}
			if !child(tf.Name, convertible(ff.Type, tf.Type)) {
				return noConv("field %q: %s", tf.Name, convertible(ff.Type, tf.Type).note)
			}
		}
		return finish(notes)
	case *iceberg.ListType:
		t, ok := to.(*iceberg.ListType)
		if !ok {
			break
		}
		c := convertible(f.Element, t.Element)
		if !child("element", c) {
			return noConv("list element: %s", c.note)
		}
		return finish(notes)
	case *iceberg.MapType:
		t, ok := to.(*iceberg.MapType)
		if !ok {
			break
		}
		k := convertible(f.KeyType, t.KeyType)
		if !child("key", k) {
			return noConv("map key: %s", k.note)
		}
		v := convertible(f.ValueType, t.ValueType)
		if !child("value", v) {
			return noConv("map value: %s", v.note)
		}
		return finish(notes)
	}
	return noConv("%s values cannot be loaded into a %s column", from, to)
}

func finish(notes []string) conversion {
	if len(notes) == 0 {
		return okConv
	}
	return lossy("%s", strings.Join(notes, "; "))
}

// findField matches a field name exactly, else case-insensitively.
func findField(fields []iceberg.NestedField, name string) (iceberg.NestedField, bool) {
	for _, f := range fields {
		if f.Name == name {
			return f, true
		}
	}
	for _, f := range fields {
		if strings.EqualFold(f.Name, name) {
			return f, true
		}
	}
	return iceberg.NestedField{}, false
}

func checkMapping(target, fileTypes *iceberg.Schema, fileColumns []string, mapping []ColumnMapping) []Warning {
	return checkMappingWith(target, fileTypes, fileColumns, mapping, convertible)
}

// jsonConvertible is convertible for NDJSON input, where an object or an
// array also loads into a string column, as JSON text.
func jsonConvertible(from, to iceberg.Type) conversion {
	if _, ok := to.(iceberg.StringType); ok && isNested(from) {
		return lossy("objects and arrays are loaded as JSON text")
	}
	switch to.(type) {
	case iceberg.VariantType:
		// Every JSON value is a variant value (strings stay strings).
		return okConv
	case iceberg.GeometryType, iceberg.GeographyType:
		switch from.(type) {
		case iceberg.GeometryType, iceberg.GeographyType:
			// No preview schema: the table's own types stand for the file's.
			return convertible(from, to)
		case *iceberg.StructType:
			return readAs("objects are read as GeoJSON geometries; a row whose object is not a geometry fails the load")
		case iceberg.StringType, iceberg.UnknownType:
			return readAs("text is read as WKT or hexadecimal WKB; values that do not parse fail the load")
		}
		return noConv("%s values cannot be loaded into a %s column; only WKT or hex WKB text and GeoJSON objects can", from, to)
	}
	return convertible(from, to)
}

func checkMappingWith(target, fileTypes *iceberg.Schema, fileColumns []string, mapping []ColumnMapping, convertible func(from, to iceberg.Type) conversion) []Warning {
	var out []Warning
	block := func(col, format string, a ...any) {
		out = append(out, Warning{Column: col, Message: fmt.Sprintf(format, a...), Blocking: true})
	}
	note := func(col, format string, a ...any) {
		out = append(out, Warning{Column: col, Message: fmt.Sprintf(format, a...)})
	}
	if target == nil {
		block("", "the table has no schema")
		return out
	}
	fileType := map[string]iceberg.Type{}
	if fileTypes != nil {
		for _, f := range fileTypes.Fields() {
			fileType[f.Name] = f.Type
		}
	}
	known := map[string]bool{}
	for _, c := range fileColumns {
		known[c] = true
	}
	for name := range fileType {
		known[name] = true
	}

	byTable := map[string]string{}
	usedFile := map[string]bool{}
	for _, m := range mapping {
		if _, ok := byTable[m.Table]; ok {
			block(m.Table, "table column `%s` is mapped more than once", m.Table)
			continue
		}
		if !hasExact(target.Fields(), m.Table) {
			block(m.Table, "the table has no column `%s`", m.Table)
			continue
		}
		// Without file types (no preview), file names cannot be checked.
		if m.File != "" && len(known) > 0 && !known[m.File] {
			block(m.Table, "the file has no column `%s`", m.File)
			continue
		}
		if m.Encoding != "" {
			f, _ := target.FindFieldByName(m.Table)
			switch f.Type.(type) {
			case iceberg.GeometryType, iceberg.GeographyType:
				if !ValidGeoEncoding(m.Encoding) {
					block(m.Table, "column `%s`: unknown geometry encoding %q (use wkt, wkb or geojson)", m.Table, m.Encoding)
					continue
				}
			default:
				block(m.Table, "column `%s`: an encoding applies to geometry and geography columns only", m.Table)
				continue
			}
		}
		byTable[m.Table] = m.File
		if m.File != "" {
			usedFile[m.File] = true
		}
	}
	if len(usedFile) == 0 && len(target.Fields()) > 0 {
		block("", "no file column is mapped to a table column")
	}
	for _, f := range target.Fields() {
		src := byTable[f.Name]
		if src == "" {
			if f.Required {
				block(f.Name, "required table column `%s` has no file column", f.Name)
			} else if !isUnknown(f.Type) {
				note(f.Name, "table column `%s` has no file column; it is loaded as null", f.Name)
			}
			continue
		}
		ft, ok := fileType[src]
		if !ok {
			ft = iceberg.PrimitiveTypes.String
		}
		c := convertible(ft, f.Type)
		switch {
		case !c.ok:
			block(f.Name, "column `%s` (from `%s`): %s", f.Name, src, c.note)
		case c.note != "":
			note(f.Name, "column `%s` (from `%s`): %s", f.Name, src, c.note)
			out[len(out)-1].Hint = c.hint
		}
	}
	cols := fileColumns
	if len(cols) == 0 && fileTypes != nil {
		for _, f := range fileTypes.Fields() {
			cols = append(cols, f.Name)
		}
	}
	for _, c := range cols {
		if !usedFile[c] {
			note("", "file column `%s` is not loaded (no table column)", c)
		}
	}
	return out
}

func hasExact(fields []iceberg.NestedField, name string) bool {
	for _, f := range fields {
		if f.Name == name {
			return true
		}
	}
	return false
}

func isUnknown(t iceberg.Type) bool {
	_, ok := t.(iceberg.UnknownType)
	return ok
}

func defaultMapping(target *iceberg.Schema, fileColumns []string) []ColumnMapping {
	if target == nil {
		return nil
	}
	out := make([]ColumnMapping, 0, len(target.Fields()))
	used := map[string]bool{}
	for _, f := range target.Fields() {
		m := ColumnMapping{Table: f.Name}
		for _, c := range fileColumns {
			if c == f.Name && !used[c] {
				m.File = c
				break
			}
		}
		if m.File == "" {
			for _, c := range fileColumns {
				if strings.EqualFold(c, f.Name) && !used[c] {
					m.File = c
					break
				}
			}
		}
		if m.File != "" {
			used[m.File] = true
		}
		out = append(out, m)
	}
	return out
}
