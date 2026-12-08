package source

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/apache/iceberg-go"
)

// jstats accumulates what the sample says about one JSON column, struct
// field or list element.
type jstats struct {
	path  string
	kinds [jArray + 1]int // non-null values by kind
	num   colStats        // number literals (the CSV number rules)
	str   colStats        // strings (the CSV date/time/uuid rules)
	// objects: fields in first-seen order
	fields map[string]*jstats
	order  []string
	folded map[string]string // lower-case name → the name kept
	// arrays: all elements merged
	elem *jstats
}

// jsonInfer holds the state of one inference.
type jsonInfer struct {
	maxFields int
	warns     []Warning
	warned    map[string]bool
}

func (in *jsonInfer) warnOnce(col, msg string) { in.warnAbout(col, msg, false) }

// warnType is warnOnce for a warning about the type inferred (Warning.Inference).
func (in *jsonInfer) warnType(col, msg string) { in.warnAbout(col, msg, true) }

func (in *jsonInfer) warnAbout(col, msg string, inference bool) {
	if in.warned == nil {
		in.warned = map[string]bool{}
	}
	if !in.warned[msg] {
		in.warned[msg] = true
		in.warns = append(in.warns, Warning{Column: col, Message: msg, Inference: inference})
	}
}

func joinPath(parent, name string) string {
	if parent == "" {
		return name
	}
	return parent + "." + name
}

// field returns the stats for key k of an object, nil for keys that are
// not loaded (empty, or a case-insensitive duplicate of an earlier key).
func (in *jsonInfer) field(s *jstats, k string) (*jstats, error) {
	if f, ok := s.fields[k]; ok {
		return f, nil
	}
	if k == "" {
		in.warnOnce(s.path, fmt.Sprintf("%san empty key is not loaded", inPath(s.path)))
		return nil, nil
	}
	if s.fields == nil {
		s.fields, s.folded = map[string]*jstats{}, map[string]string{}
	}
	low := strings.ToLower(k)
	if kept, dup := s.folded[low]; dup {
		in.warnOnce(joinPath(s.path, k), fmt.Sprintf("%skey `%s` differs from key `%s` only in case; it is not loaded", inPath(s.path), k, kept))
		return nil, nil
	}
	if len(s.order) >= in.maxFields {
		what := "keys"
		if s.path != "" {
			what = "keys in `" + s.path + "`"
		}
		return nil, fmt.Errorf("%w: the objects have more than %d distinct %s", ErrLimit, in.maxFields, what)
	}
	f := &jstats{path: joinPath(s.path, k)}
	s.fields[k], s.folded[low] = f, k
	s.order = append(s.order, k)
	return f, nil
}

func inPath(path string) string {
	if path == "" {
		return ""
	}
	return "`" + path + "`: "
}

var isoConfig = &csvConfig{}

func (in *jsonInfer) add(s *jstats, v *jval) error {
	if v.kind == jNull {
		return nil
	}
	s.kinds[v.kind]++
	switch v.kind {
	case jNumber:
		s.num.add(v.s, isoConfig)
	case jString:
		s.str.add(v.s, isoConfig)
	case jObject:
		for i, k := range v.keys {
			f, err := in.field(s, k)
			if err != nil {
				return err
			}
			if f != nil {
				if err := in.add(f, &v.vals[i]); err != nil {
					return err
				}
			}
		}
	case jArray:
		if s.elem == nil {
			s.elem = &jstats{path: s.path + ".element"}
		}
		for i := range v.vals {
			if err := in.add(s.elem, &v.vals[i]); err != nil {
				return err
			}
		}
	}
	return nil
}

// typeOf picks the Iceberg type for a column (top) or a nested value.
// Nested ids are 0 until assignIDs.
func (in *jsonInfer) typeOf(s *jstats, fv int, top bool) iceberg.Type {
	var kinds []string
	only := jNull
	for k, n := range s.kinds {
		if n > 0 {
			kinds = append(kinds, jkind(k).String())
			only = jkind(k)
		}
	}
	switch {
	case len(kinds) == 0:
		if top && fv >= 3 {
			in.warnType(s.path, fmt.Sprintf("column `%s`: no values in the sample; typed as unknown, which must be retyped before data can be loaded", s.path))
			return iceberg.PrimitiveTypes.Unknown
		}
		in.warnType(s.path, fmt.Sprintf("column `%s`: no values in the sample; typed as string", s.path))
		return iceberg.PrimitiveTypes.String
	case len(kinds) > 1:
		in.warnType(s.path, fmt.Sprintf("column `%s`: values have different JSON types (%s); typed as string, holding objects and arrays as JSON text", s.path, strings.Join(kinds, ", ")))
		return iceberg.PrimitiveTypes.String
	}
	switch only {
	case jBool:
		return iceberg.PrimitiveTypes.Bool
	case jNumber:
		t, w := s.num.infer(s.path, fv)
		if w != "" {
			in.warnType(s.path, w)
		}
		return t
	case jString:
		// JSON strings are text: "123" or "true" stay strings; only the
		// date, timestamp and UUID rules apply.
		st := s.str
		st.boolN, st.intN, st.decN, st.floatN = 0, 0, 0, 0
		t, w := st.infer(s.path, fv)
		if w != "" {
			in.warnType(s.path, w)
		}
		return t
	case jObject:
		if len(s.order) == 0 {
			in.warnType(s.path, fmt.Sprintf("column `%s`: only empty objects in the sample; typed as string (JSON text)", s.path))
			return iceberg.PrimitiveTypes.String
		}
		fields := make([]iceberg.NestedField, len(s.order))
		for i, k := range s.order {
			fields[i] = iceberg.NestedField{Name: k, Type: in.typeOf(s.fields[k], fv, false)}
		}
		return &iceberg.StructType{FieldList: fields}
	case jArray:
		if s.elem == nil {
			s.elem = &jstats{path: s.path + ".element"}
		}
		return &iceberg.ListType{Element: in.typeOf(s.elem, fv, false)}
	}
	return iceberg.PrimitiveTypes.String
}

func inferNDJSON(ctx context.Context, opts Options, sample []byte, fileSize int64, lim Limits) (*Preview, error) {
	r, gz, err := decompress(bytes.NewReader(sample), min(lim.MaxInflated, maxSampleInflated), true)
	if err != nil {
		return nil, err
	}
	sr := &sampleReader{r: r}
	truncated := fileSize <= 0 || int64(len(sample)) < fileSize
	lr := newLineReader(sr, lim.MaxFieldBytes)
	in := &jsonInfer{maxFields: lim.MaxColumns}
	root := &jstats{}

	type previewRow struct {
		keys  []string
		texts []*string
	}
	var rows []previewRow
	objects, badLines := 0, 0
	firstBad := ""
	for objects < MaxSampleRows {
		if (objects+badLines)%1024 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		line, ok, err := lr.next()
		if err != nil {
			if gz && errors.Is(err, ErrFormat) && sr.truncated {
				break
			}
			return nil, err
		}
		if !ok {
			break
		}
		if !lr.terminated && (!gz && truncated || gz && (sr.truncated || isSoftCapped(r))) {
			break // the sample ends inside this line
		}
		if err := checkText(line, lr.line); err != nil {
			return nil, err
		}
		if isBlank(line) {
			continue
		}
		v, problem, err := parseLine(line, lim.MaxNestedDepth)
		if err != nil {
			if errors.Is(err, errTooDeep) {
				return nil, fmt.Errorf("%w: line %d nests values more than %d levels deep", ErrLimit, lr.line, lim.MaxNestedDepth)
			}
			return nil, fmt.Errorf("%w: line %d: %v", ErrFormat, lr.line, err)
		}
		if problem != "" {
			if badLines < 3 {
				in.warns = append(in.warns, Warning{Message: fmt.Sprintf("line %d: %s; the load would fail there", lr.line, problem)})
			}
			if firstBad == "" {
				firstBad = fmt.Sprintf("line %d: %s", lr.line, problem)
			}
			badLines++
			continue
		}
		objects++
		if err := in.add(root, &v); err != nil {
			return nil, err
		}
		if len(rows) < MaxPreviewRows {
			pr := previewRow{keys: v.keys, texts: make([]*string, len(v.keys))}
			for i := range v.vals {
				if v.vals[i].kind != jNull {
					s := v.vals[i].text()
					pr.texts[i] = &s
				}
			}
			rows = append(rows, pr)
		}
	}
	if objects == 0 {
		if firstBad != "" {
			return nil, fmt.Errorf("%w: the sample has no JSON objects (%s)", ErrFormat, firstBad)
		}
		return nil, fmt.Errorf("%w: the sample has no rows", ErrFormat)
	}
	if badLines > 3 {
		in.warns = append(in.warns, Warning{Message: fmt.Sprintf("%d sampled lines are not JSON objects", badLines)})
	}

	p := &Preview{Columns: root.order, RowCount: -1}
	col := map[string]int{}
	for i, name := range root.order {
		col[name] = i
	}
	for _, pr := range rows {
		row := make([]*string, len(root.order))
		for i, k := range pr.keys {
			if j, ok := col[k]; ok {
				row[j] = pr.texts[i] // the last duplicate wins
			}
		}
		p.Rows = append(p.Rows, row)
	}
	fields := make([]iceberg.NestedField, len(root.order))
	for i, name := range root.order {
		fields[i] = iceberg.NestedField{ID: i + 1, Name: name, Type: in.typeOf(root.fields[name], opts.FormatVersion, true)}
	}
	next := len(fields) + 1
	for i := range fields {
		fields[i].Type = assignIDs(fields[i].Type, &next)
	}
	if len(fields) == 0 {
		return nil, fmt.Errorf("%w: the sampled objects have no keys", ErrFormat)
	}
	p.Schema = iceberg.NewSchema(0, fields...)
	p.Warnings = in.warns
	return p, nil
}
