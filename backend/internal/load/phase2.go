package load

// Phase 2 of loading (docs/DATA_LOADING.md §11): replace the table's
// contents, add file columns to the table, and create a table and load it in
// one commit. This file holds the plan checks and the commit side; the
// write path (job.write) is shared with appends.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/table"

	"github.com/arturborycki/aistore-ui/backend/internal/catalog"
	"github.com/arturborycki/aistore-ui/backend/internal/load/source"
)

const (
	// ModeAppend and ModeReplace are the values of Plan.Mode.
	ModeAppend  = "append"
	ModeReplace = "replace"

	// maxCreateBytes bounds the create part of a create-and-load request
	// (the proxy's limit for a CreateTable body).
	maxCreateBytes = 2 << 20
	maxDocBytes    = 2048
)

// phase2 is the state a Phase 2 load adds to a job.
type phase2 struct {
	// replace commits an overwrite that removes every current file.
	replace bool
	// removedRows and removedFiles describe what the committed overwrite
	// removed (set on every commit attempt, so they match the last one).
	removedRows  int64
	removedFiles int

	// addCols are the plan's new columns; writeSchema is the evolved schema
	// the data files were written with, and base the table as loaded (write()
	// gets a table with writeSchema as its current schema).
	addCols     []addCol
	writeSchema *iceberg.Schema
	base        *table.Table

	// create is set on the create-and-load route.
	create bool
}

// addCol is a validated Plan.AddColumns entry.
type addCol struct {
	file, name, doc string
	typ             iceberg.Type
}

// ---------------------------------------------------------------- plan checks

// checkMode validates Plan.Mode and the type-the-name confirmation. table is
// the target table's name ("" on the create route).
func (j *job) checkMode(plan *Plan) *loadError {
	switch plan.Mode {
	case "", ModeAppend:
	case ModeReplace:
		if j.create {
			return newErr(http.StatusBadRequest, "BadRequest", "mode replace does not apply when creating a table")
		}
		if plan.ConfirmTable != j.t.params.Name {
			return newErr(http.StatusBadRequest, "BadRequest", "replacing the table's contents needs confirmTable set to the table name %q", j.t.params.Name)
		}
		j.replace = true
		j.param("mode", ModeReplace)
	default:
		return newErr(http.StatusBadRequest, "BadRequest", "mode must be append or replace")
	}
	if j.create && len(plan.AddColumns) > 0 {
		return newErr(http.StatusBadRequest, "BadRequest", "addColumns does not apply when creating a table; put the columns in the new table's schema")
	}
	return nil
}

// parseAddColumns checks Plan.AddColumns on their own (names, types, no
// defaults); evolve checks them against the table and the file.
func parseAddColumns(plan Plan, maxColumns int) ([]addCol, *loadError) {
	if len(plan.AddColumns) == 0 {
		return nil, nil
	}
	if len(plan.AddColumns)+len(plan.Mapping) > maxColumns {
		return nil, newErr(http.StatusBadRequest, "BadRequest", "the plan maps more than %d columns", maxColumns)
	}
	var out []addCol
	var problems []source.Warning
	seen := map[string]bool{}
	mapped := map[string]bool{}
	for _, m := range plan.Mapping {
		if m.File != "" {
			mapped[m.File] = true
		}
	}
	for _, c := range plan.AddColumns {
		bad := func(format string, a ...any) {
			problems = append(problems, source.Warning{Column: c.Name, Message: fmt.Sprintf(format, a...), Blocking: true})
		}
		if msg := checkColumnName(c.Name); msg != "" {
			bad("%s", msg)
			continue
		}
		if key := strings.ToLower(c.Name); seen[key] {
			bad("column %q is added twice", c.Name)
			continue
		} else {
			seen[key] = true
		}
		if c.File == "" {
			bad("new column %q needs a file column", c.Name)
			continue
		}
		if mapped[c.File] {
			bad("file column %q already feeds a table column in the mapping, so it cannot also fill new column %q", c.File, c.Name)
			continue
		}
		if len(c.Doc) > maxDocBytes {
			bad("the description of column %q is longer than %d bytes", c.Name, maxDocBytes)
			continue
		}
		typ, err := parseType(c.Type)
		if err != nil {
			return nil, newErr(http.StatusBadRequest, "BadRequest", "invalid type for new column %q: %v", c.Name, err)
		}
		if msg := checkNoDefaults(typ); msg != "" {
			bad("column %q: %s", c.Name, msg)
			continue
		}
		out = append(out, addCol{file: c.File, name: c.Name, doc: c.Doc, typ: typ})
	}
	if len(problems) > 0 {
		return nil, badColumns(problems)
	}
	return out, nil
}

// badColumns is a 400 for new columns the request itself gets wrong (the
// rules the UI applies too), with the problems as details.
func badColumns(problems []source.Warning) *loadError {
	return &loadError{status: http.StatusBadRequest, typ: "BadRequest",
		msg: "the new columns cannot be added: " + problems[0].Message, details: MappingProblemsBody{Problems: problems}}
}

// mappingProblems is a 422 for new columns the table or file cannot take.
func mappingProblems(prefix string, problems []source.Warning) *loadError {
	return &loadError{status: http.StatusUnprocessableEntity, typ: "LoadRejected",
		msg: prefix + problems[0].Message, details: MappingProblemsBody{Problems: problems}}
}

// columnNameRe is the rule the UI applies to a new column's name: a
// letter or underscore, then letters, digits and underscores (no dots, so
// never ambiguous with a nested path).
var columnNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,254}$`)

func checkColumnName(name string) string {
	if name == "" {
		return "a new column needs a name"
	}
	if !columnNameRe.MatchString(name) {
		return fmt.Sprintf("%q is not a valid column name: use letters, digits and underscores, starting with a letter or underscore", name)
	}
	return ""
}

// parseType decodes an Iceberg type JSON ("long", or a struct/list/map
// object as the schema editor produces it).
func parseType(raw json.RawMessage) (iceberg.Type, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, errors.New("type is required")
	}
	var f iceberg.NestedField
	if err := json.Unmarshal([]byte(`{"id":1,"name":"c","required":false,"type":`+string(raw)+`}`), &f); err != nil {
		return nil, err
	}
	return f.Type, nil
}

// checkNoDefaults refuses default values anywhere in a type: AIStor does
// not support them (§13).
func checkNoDefaults(t iceberg.Type) string {
	var walk func(t iceberg.Type) string
	walkField := func(f iceberg.NestedField) string {
		if f.InitialDefault != nil || f.WriteDefault != nil {
			return fmt.Sprintf("field %q has a default value, which AIStor does not support", f.Name)
		}
		return walk(f.Type)
	}
	walk = func(t iceberg.Type) string {
		switch t := t.(type) {
		case *iceberg.StructType:
			for _, f := range t.FieldList {
				if msg := walkField(f); msg != "" {
					return msg
				}
			}
		case *iceberg.ListType:
			return walkField(t.ElementField())
		case *iceberg.MapType:
			if msg := walkField(t.KeyField()); msg != "" {
				return msg
			}
			return walkField(t.ValueField())
		}
		return ""
	}
	return walk(t)
}

// checkLoadableType refuses types the loader cannot write (anywhere in a
// nested type) and v3-only types on older tables.
func checkLoadableType(t iceberg.Type, fv int) string {
	var msg string
	var walk func(t iceberg.Type)
	walk = func(t iceberg.Type) {
		if msg != "" {
			return
		}
		switch t := t.(type) {
		case *iceberg.StructType:
			for _, f := range t.FieldList {
				walk(f.Type)
			}
		case *iceberg.ListType:
			walk(t.Element)
		case *iceberg.MapType:
			walk(t.KeyType)
			walk(t.ValueType)
		case iceberg.UnknownType, iceberg.VariantType, iceberg.GeometryType, iceberg.GeographyType:
			msg = fmt.Sprintf("type %s cannot be loaded", t)
		case iceberg.TimestampNsType, iceberg.TimestampTzNsType:
			if fv < 3 {
				msg = fmt.Sprintf("type %s needs a format version 3 table", t)
			}
		}
	}
	walk(t)
	return msg
}

// evolve checks the new columns against the table and the file, and
// returns the table write() must write with: the table as loaded with the
// evolved schema (new optional columns, ids from last-column-id + 1) as
// its current schema, in memory only. The same evolution is staged again
// on every commit attempt (stageChanges), which checks it yields the same
// schema, field ids included.
func (j *job) evolve(tbl *table.Table, cols []addCol, fileTypes *iceberg.Schema, haveFileSchema bool) (*table.Table, error) {
	if !haveFileSchema {
		return nil, newErr(http.StatusBadRequest, "BadRequest", "addColumns needs the plan's fileSchema (the preview's inferred schema)")
	}
	meta := tbl.Metadata()
	sc := meta.CurrentSchema()
	var problems, exist []source.Warning
	for _, c := range cols {
		bad := func(format string, a ...any) {
			problems = append(problems, source.Warning{Column: c.name, Message: fmt.Sprintf(format, a...), Blocking: true})
		}
		if f, ok := topLevel(sc, c.name, true); ok {
			exist = append(exist, source.Warning{Column: c.name, Message: fmt.Sprintf("the table already has a column %q", f.Name), Blocking: true})
			continue
		}
		if _, ok := topLevel(fileTypes, c.file, false); !ok {
			bad("the file has no column %q", c.file)
			continue
		}
		if msg := checkLoadableType(c.typ, meta.FormatVersion()); msg != "" {
			bad("column %q: %s", c.name, msg)
		}
	}
	if len(exist) > 0 {
		return nil, badColumns(exist)
	}
	if len(problems) > 0 {
		return nil, mappingProblems("the new columns cannot be added: ", problems)
	}
	j.addCols = cols
	txn := tbl.NewTransaction()
	sch, err := j.applyAddColumns(txn)
	if err != nil {
		return nil, err
	}
	st, err := txn.StagedTable()
	if err != nil {
		return nil, err
	}
	j.writeSchema = sch
	j.base = tbl
	names := make([]string, len(cols))
	for i, c := range cols {
		names[i] = c.name
	}
	j.param("addedColumns", strings.Join(names, ","))
	return st.Table, nil
}

// topLevel finds a top-level field by name (case-insensitive with fold).
func topLevel(s *iceberg.Schema, name string, fold bool) (iceberg.NestedField, bool) {
	for _, f := range s.Fields() {
		if f.Name == name || fold && strings.EqualFold(f.Name, name) {
			return f, true
		}
	}
	return iceberg.NestedField{}, false
}

// applyAddColumns stages the new columns in txn (iceberg-go's UpdateSchema:
// add-schema + set-current-schema, requirements assert-current-schema-id
// and assert-last-assigned-field-id) and returns the evolved schema.
func (j *job) applyAddColumns(txn *table.Transaction) (*iceberg.Schema, error) {
	us := txn.UpdateSchema(false, false)
	for _, c := range j.addCols {
		us.AddColumn([]string{c.name}, c.typ, c.doc, false, nil)
	}
	if err := us.Commit(); err != nil {
		return nil, newErr(http.StatusUnprocessableEntity, "LoadRejected", "the new columns cannot be added: %s", cleanMsg(err))
	}
	st, err := txn.StagedTable()
	if err != nil {
		return nil, err
	}
	return st.Schema(), nil
}

// addedMappings maps each new column from its file column.
func addedMappings(cols []addCol) []source.ColumnMapping {
	out := make([]source.ColumnMapping, len(cols))
	for i, c := range cols {
		out[i] = source.ColumnMapping{Table: c.name, File: c.file}
	}
	return out
}

// extraColumns lists the file columns that neither match a table column by
// name (case-insensitive) nor feed one in the mapping, with their inferred
// types: the columns Plan.AddColumns may add.
func extraColumns(tableSchema, fileSchema *iceberg.Schema, mapping []source.ColumnMapping) ([]ExtraColumn, error) {
	out := []ExtraColumn{}
	if fileSchema == nil {
		return out, nil
	}
	used := map[string]bool{}
	for _, m := range mapping {
		used[m.File] = true
	}
	for _, f := range fileSchema.Fields() {
		if used[f.Name] {
			continue
		}
		if _, ok := topLevel(tableSchema, f.Name, true); ok {
			continue
		}
		typ, err := typeJSON(f.Type)
		if err != nil {
			return nil, err
		}
		out = append(out, ExtraColumn{File: f.Name, Type: typ})
	}
	return out, nil
}

// typeJSON renders an Iceberg type as schema JSON does ("long", or an
// object for nested types).
func typeJSON(t iceberg.Type) (json.RawMessage, error) {
	if nt, ok := t.(iceberg.NestedType); ok {
		return json.Marshal(nt)
	}
	if t == nil {
		return nil, errors.New("no type")
	}
	return json.Marshal(t.Type())
}

// ---------------------------------------------------------------- commit

// stageChanges stages this load's changes in txn, a fresh transaction on
// tbl (the table as loaded, or as reloaded after a conflict):
//
//   - add columns: add-schema + set-current-schema first, checked to give
//     the schema the data files were written with;
//   - replace: one overwrite snapshot (iceberg-go's ReplaceFiles) that
//     removes every live data and delete file of tbl's current snapshot and
//     adds dfs. The removal is planned from tbl, so after a conflict it is
//     planned again from the new head: "replace" replaces whatever the
//     table holds when the commit lands, and assert-ref-snapshot-id main
//     makes sure nothing committed in between is lost without being
//     removed explicitly (a DELETED manifest entry);
//   - otherwise, or when there is nothing to remove, an append.
func (j *job) stageChanges(ctx context.Context, txn *table.Transaction, tbl *table.Table, dfs []iceberg.DataFile, props iceberg.Properties) error {
	if len(j.addCols) > 0 {
		sch, err := j.applyAddColumns(txn)
		if err != nil {
			return err
		}
		if !sch.Equals(j.writeSchema) {
			return newErr(http.StatusConflict, "SchemaChanged", "the table's columns changed during the load, so the new columns would get other field ids; nothing was loaded, load again")
		}
	}
	if j.replace {
		data, deletes, rows, err := liveFiles(ctx, tbl, j.io)
		if err != nil {
			return err
		}
		j.removedRows, j.removedFiles = rows, len(data)+len(deletes)
		if j.removedFiles > 0 {
			return txn.ReplaceFiles(ctx, data, dfs, deletes, props, table.WithoutAutoNameMapping())
		}
	}
	if j.nameMapping {
		// An import of files without field ids: iceberg-go sets
		// schema.name-mapping.default from the current schema when the table
		// has none (set-properties in the same commit).
		return txn.AddDataFiles(ctx, dfs, props, table.WithoutDuplicateCheck())
	}
	return txn.AddDataFiles(ctx, dfs, props, table.WithoutAutoNameMapping(), table.WithoutDuplicateCheck())
}

// liveFiles lists the live (added or existing) data and delete files of the
// table's current snapshot, and the rows in its data files.
func liveFiles(ctx context.Context, tbl *table.Table, fs *objectIO) (data, deletes []iceberg.DataFile, rows int64, err error) {
	snap := tbl.CurrentSnapshot()
	if snap == nil {
		return nil, nil, 0, nil
	}
	manifests, err := snap.Manifests(ctx, fs)
	if err != nil {
		return nil, nil, 0, err
	}
	for _, m := range manifests {
		for e, err := range m.Entries(ctx, fs, true) {
			if err != nil {
				return nil, nil, 0, err
			}
			df := e.DataFile()
			if df.ContentType() == iceberg.EntryContentData {
				data = append(data, df)
				rows += df.Count()
			} else {
				deletes = append(deletes, df)
			}
		}
	}
	return data, deletes, rows, nil
}

// finish adds the Phase 2 outcome to a load's result.
func (j *job) finish(res *Result, plan Plan) {
	if res.Warnings == nil {
		res.Warnings = []source.Warning{}
	}
	for _, c := range j.addCols {
		res.AddedColumns = append(res.AddedColumns, c.name)
	}
	if j.replace {
		res.Replaced, res.RemovedRows, res.RemovedFiles = true, j.removedRows, j.removedFiles
		j.param("removedRows", strconv.FormatInt(j.removedRows, 10))
		j.param("removedFiles", strconv.Itoa(j.removedFiles))
		if j.removedFiles > 0 {
			res.Warnings = append(res.Warnings, source.Warning{Message: fmt.Sprintf(
				"the %d replaced file(s) are no longer part of the table but stay in storage, where older snapshots still use them, until snapshot expiry (table maintenance) removes them", j.removedFiles)})
		}
	}
	if j.create {
		res.Created = true
		j.param("created", "true")
	}
}

// replayResult answers a load id that was already committed.
func (j *job) replayResult(s *table.Snapshot, plan Plan) *Result {
	res := replayed(s, j.loadID)
	if s.Summary != nil && s.Summary.Operation == table.OpOverwrite {
		p := s.Summary.Properties
		res.Replaced = true
		res.RemovedRows, _ = strconv.ParseInt(p["deleted-records"], 10, 64)
		dataFiles, _ := strconv.Atoi(p["deleted-data-files"])
		deleteFiles, _ := strconv.Atoi(p["removed-delete-files"])
		res.RemovedFiles = dataFiles + deleteFiles
	} else if plan.Mode == ModeReplace && s.Summary != nil {
		// Replacing an empty table commits an append.
		res.Replaced = true
	}
	for _, c := range plan.AddColumns {
		res.AddedColumns = append(res.AddedColumns, c.Name)
	}
	res.Created = j.create
	return res
}

// ---------------------------------------------------------------- create and load

// stagedCreate is a table created with stage-create: true, which exists
// only once a commit with assert-create finalizes it.
type stagedCreate struct {
	staged catalog.StagedTable
	// changes are the updates that create the table, from the stage-create
	// response (as Java's RESTSessionCatalog.createChanges, PyIceberg and
	// iceberg-go's REST catalog send them).
	changes []table.Update
}

// createChanges lists the updates that create a table with meta, in the
// order and form of iceberg-go's REST commitStagedCreate (Java's
// createChanges).
func createChanges(meta table.Metadata) []table.Update {
	out := []table.Update{
		table.NewAssignUUIDUpdate(meta.TableUUID()),
		table.NewUpgradeFormatVersionUpdate(meta.FormatVersion()),
		table.NewAddSchemaUpdate(meta.CurrentSchema()),
		table.NewSetCurrentSchemaUpdate(-1),
	}
	spec := meta.PartitionSpec()
	out = append(out, table.NewAddPartitionSpecUpdate(&spec, true), table.NewSetDefaultSpecUpdate(-1))
	order := meta.SortOrder()
	if order.IsUnsorted() {
		order = table.UnsortedSortOrder
	}
	out = append(out, table.NewAddSortOrderUpdate(&order), table.NewSetDefaultSortOrderUpdate(-1))
	out = append(out, table.NewSetLocationUpdate(meta.Location()))
	if props := meta.Properties(); len(props) > 0 {
		out = append(out, table.NewSetPropertiesUpdate(props))
	}
	return out
}

// commitStagedCreate sends the commit that finalizes a staged create: the
// only requirement is assert-create (the table must not exist yet), and the
// updates are the creating ones followed by iceberg-go's add-snapshot and
// set-snapshot-ref. iceberg-go's own requirements (assert-table-uuid,
// assert-ref-snapshot-id) are dropped: they refer to a table that does not
// exist yet, which assert-create covers.
func (k *tableCatalog) commitStagedCreate(ctx context.Context, id table.Identifier, updates []table.Update) (table.Metadata, string, error) {
	body := map[string]any{
		"identifier":   map[string]any{"namespace": id[:len(id)-1], "name": id[len(id)-1]},
		"requirements": []table.Requirement{table.AssertCreate()},
		"updates":      append(slices.Clone(k.create.changes), updates...),
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, "", errors.Join(table.ErrCommitRejected, err)
	}
	if err := catalog.ValidateStagedCreateCommit(k.params, raw, k.create.staged); err != nil {
		return nil, "", errors.Join(table.ErrCommitRejected, fmt.Errorf("commit refused by the BFF's validation: %w", err))
	}
	return k.sendCommit(ctx, raw)
}

// readCreate reads the create part (an Iceberg CreateTableRequest), checks
// it as the proxy checks a create from the browser, and names the target.
func (j *job) readCreate(mr *multipart.Reader) ([]byte, error) {
	cp, err := nextPart(mr, "create")
	if err != nil {
		return nil, err
	}
	raw, err := readPart(cp, maxCreateBytes, "create")
	if err != nil {
		return nil, err
	}
	var head struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &head); err != nil {
		return nil, newErr(http.StatusBadRequest, "BadRequest", "invalid create: %v", err)
	}
	j.t.params.Name = head.Name
	if err := catalog.ValidateCreateTable(j.t.params, raw); err != nil {
		return nil, newErr(http.StatusBadRequest, "ValidationError", "invalid create: %s", err.Error())
	}
	return raw, nil
}

// stageCreate creates the table with stage-create: true (it stays invisible
// until the load's commit) and returns it. A table that already exists
// is a 409, unless it holds this load (a retry after a lost response):
// then replay is the earlier result.
func (j *job) stageCreate(ctx context.Context, raw []byte, plan Plan) (tbl *table.Table, replay *Result, err error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, nil, newErr(http.StatusBadRequest, "BadRequest", "invalid create: %v", err)
	}
	m["stage-create"] = json.RawMessage("true")
	body, err := json.Marshal(m)
	if err != nil {
		return nil, nil, err
	}
	p := j.t.params
	segs := []string{p.Warehouse, "namespaces", strings.Join(p.Namespace, "\x1f"), "tables"}
	data, err := j.cat.doAt(ctx, segs, http.MethodPost, body, "CreateTable", "s3tables:CreateTable")
	if err != nil {
		var ue *upstreamError
		if errors.As(err, &ue) && ue.Status == http.StatusConflict {
			if cur, lerr := j.cat.loadRaw(ctx); lerr == nil {
				if meta, _, perr := parseMetadata(cur, false); perr == nil {
					j.ev.ARN = tableARN(p, meta.TableUUID().String())
					if s := findLoad(meta, j.loadID); s != nil {
						return nil, j.replayResult(s, plan), nil
					}
				}
			}
			return nil, nil, newErr(http.StatusConflict, "AlreadyExists", "a table named %q already exists in this namespace; nothing was loaded", p.Name)
		}
		return nil, nil, err
	}
	meta, _, err := parseMetadata(data, false)
	if err != nil {
		return nil, nil, err
	}
	if meta.Location() == "" {
		return nil, nil, errors.New("the staged table has no location")
	}
	j.cat.create = &stagedCreate{
		staged:  catalog.StagedTable{UUID: meta.TableUUID().String(), Location: meta.Location(), Properties: meta.Properties()},
		changes: createChanges(meta),
	}
	tbl, err = j.cat.toTable(data)
	if err != nil {
		return nil, nil, err
	}
	return tbl, nil, nil
}
