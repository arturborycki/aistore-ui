// Package load implements loading a CSV or Parquet file into an Iceberg
// table as the signed-in user (docs/DATA_LOADING.md, Phase 1).
//
// This file is the HTTP contract shared by the BFF handlers and the
// frontend (frontend/src/lib/load.ts mirrors it). Fields may be added; do
// not rename or remove them without changing both sides.
package load

import (
	"encoding/json"

	"github.com/arturborycki/aistore-ui/backend/internal/load/source"
)

// Routes (registered under the authenticated, CSRF-protected API, next to
// the catalog routes):
//
//	POST /api/c/{cluster}/wh/{wh}/ns/{ns}/load/preview   multipart: options (JSON PreviewOptions), sample (bytes)
//	POST /api/c/{cluster}/wh/{wh}/ns/{ns}/t/{table}/data multipart: plan (JSON Plan), then file (streamed)
//	POST /api/c/{cluster}/wh/{wh}/ns/{ns}/load/create    multipart: create (JSON Iceberg CreateTableRequest),
//	                                                      plan (JSON Plan), then file (Phase 2: the table is
//	                                                      created and loaded in one commit, a staged create;
//	                                                      nothing exists if the load fails)
//
// Phase 3, adding existing Parquet files (feature "importParquet"; JSON
// bodies, no file upload):
//
//	GET  /api/c/{cluster}/wh/{wh}/ns/{ns}/t/{table}/import/list?bucket=&prefix=&token=
//	                                                      one level of a bucket the user can list
//	                                                      (ImportListResponse)
//	POST /api/c/{cluster}/wh/{wh}/ns/{ns}/t/{table}/import/check
//	                                                      ImportRequest (bucket, keys): reads each
//	                                                      file's footer and checks it against the
//	                                                      table (ImportCheckResponse)
//	POST /api/c/{cluster}/wh/{wh}/ns/{ns}/t/{table}/import
//	                                                      ImportRequest (bucket, keys, schemaId,
//	                                                      loadId): copies the files into the table's
//	                                                      data location (server-side CopyObject) and
//	                                                      commits them in one append (Result)
//
// Errors use the apierr shape. Codes specific to loading:
//
//	400 BadRequest      malformed options/plan, wrong part order
//	403 (AIStor's)      the user's policy refuses a step; message names it
//	                    (and X-Aistor-Operation / X-Aistor-Action headers)
//	404 LoadDisabled    load.enabled is false
//	408 LoadTimeout     the upload stalled (idle 60 s) or passed load.timeout
//	409 SchemaChanged   plan.schemaId is not the table's current schema, or
//	                    the schema/partitioning changed during the load
//	409 CommitConflict  the table kept changing while committing (retries used up)
//	413 TooLarge        upload over load.maxBytes
//	422 LoadRejected    row errors (details: RowErrorsBody), mapping problems
//	                    (details: MappingProblemsBody), a limit, an empty file
//	429 LoadBusy        no free load slot, a load of yours is running, or the
//	                    per-user hourly limit
//	501 NotImplemented  the file reader is not available
//	502 LoadFailed      anything else (message says what)
//
// Feature discovery: GET /auth/me gains `features.load` (Capabilities).

// Capabilities tells the UI whether and how loading is available.
type Capabilities struct {
	Enabled  bool     `json:"enabled"`
	MaxBytes int64    `json:"maxBytes"`
	Formats  []string `json:"formats"` // "csv", "parquet", "ndjson", "xlsx"
	// Features lists the Phase 2 options this server supports, so the UI
	// shows only those: "skipBadRows", "replace", "addColumns",
	// "createAndLoad", "bucketTruncate", "sortOrder"; Phase 3:
	// "importParquet" (add existing Parquet files, the import routes).
	Features []string `json:"features,omitempty"`
}

// PreviewOptions is the `options` part of a preview request.
type PreviewOptions struct {
	Format source.Format     `json:"format"`
	CSV    source.CSVOptions `json:"csv"`
	// FileSize is the whole file's size; required for Parquet (the sample
	// is the footer) and Excel.
	FileSize int64 `json:"fileSize"`
	// XLSX are the Excel settings (format "xlsx", Phase 3).
	XLSX source.XLSXOptions `json:"xlsx"`
	// Ranges (Excel only): the sample is these byte ranges of the file,
	// concatenated in order, rather than the whole file. A workbook's zip
	// directory is at its end, so the browser sends the directory, the small
	// parts and the start of the shared strings and worksheets (at most 16
	// MiB in all). Absent: the sample is the whole file.
	Ranges []source.ByteRange `json:"ranges,omitempty"`
	// Table, when set, previews an append to that table in this namespace:
	// the response then carries the table's schema and a proposed mapping.
	Table string `json:"table,omitempty"`
	// FormatVersion for a new table (ignored when Table is set). Default 2.
	FormatVersion int `json:"formatVersion,omitempty"`
	// Mapping, with Table, is a mapping the user edited: the response checks
	// it (CheckMapping) and returns it as `mapping` instead of the default
	// name match.
	Mapping []source.ColumnMapping `json:"mapping,omitempty"`
}

// PreviewResponse answers a preview.
type PreviewResponse struct {
	// Schema is the inferred file schema as Iceberg schema JSON.
	Schema   json.RawMessage  `json:"schema"`
	Columns  []string         `json:"columns"`
	Rows     [][]*string      `json:"rows"`
	RowCount int64            `json:"rowCount"` // -1 when unknown (CSV)
	Warnings []source.Warning `json:"warnings"`
	// For appends (PreviewOptions.Table set):
	TableSchema   json.RawMessage        `json:"tableSchema,omitempty"`
	SchemaID      *int                   `json:"schemaId,omitempty"`
	FormatVersion int                    `json:"formatVersion,omitempty"`
	Mapping       []source.ColumnMapping `json:"mapping,omitempty"`
	// Problems are CheckMapping's (plus the BFF's own name/required checks).
	// Problems[].column is always the TABLE column name ("" for a problem
	// with the mapping as a whole).
	Problems []source.Warning `json:"problems,omitempty"`
	// ExtraColumns (appends): file columns the table does not have, with
	// their inferred types, which Plan.AddColumns may add (Phase 2).
	ExtraColumns []ExtraColumn `json:"extraColumns,omitempty"`
	// Sheets (Excel): the workbook's worksheets in tab order; Sheet is the
	// one previewed (PreviewOptions.XLSX.Sheet, or the first).
	Sheets []string `json:"sheets,omitempty"`
	Sheet  string   `json:"sheet,omitempty"`
}

// Plan is the `plan` part of a data request; the `file` part follows it.
type Plan struct {
	Format source.Format     `json:"format"`
	CSV    source.CSVOptions `json:"csv"`
	// XLSX are the Excel settings (format "xlsx"): the sheet, the header
	// row, error cells as null. The file is staged like Parquet.
	XLSX source.XLSXOptions `json:"xlsx"`
	// SchemaID the mapping was made against; 409 SchemaChanged if the table
	// moved on since the preview.
	SchemaID int                    `json:"schemaId"`
	Mapping  []source.ColumnMapping `json:"mapping"`
	// LoadID is a client-generated id (UUID) recorded in the snapshot
	// summary as aistor-ui.load-id; it makes retries and lost responses
	// detectable (§7).
	LoadID string `json:"loadId"`
	// FileSize as the browser knows it, for limits and progress.
	FileSize int64 `json:"fileSize"`
	// FileSchema is optional: the preview's inferred file schema (Iceberg
	// schema JSON, PreviewResponse.Schema as edited), so the server can check
	// the mapping's conversions before reading. Without it only column names
	// and required columns are checked up front.
	FileSchema json.RawMessage `json:"fileSchema,omitempty"`

	// --- Phase 2 (all optional; zero values keep Phase 1 behaviour) ---

	// Mode is "append" (default) or "replace": replace commits one overwrite
	// snapshot that removes every current data and delete file of the table
	// and adds the new files, so readers see either the old or the new
	// contents. ConfirmTable must then equal the table name (the same
	// type-the-name confirmation as a drop).
	Mode         string `json:"mode,omitempty"`
	ConfirmTable string `json:"confirmTable,omitempty"`
	// SkipBadRows / MaxSkippedRows: see source.Options.
	SkipBadRows    bool  `json:"skipBadRows,omitempty"`
	MaxSkippedRows int64 `json:"maxSkippedRows,omitempty"`
	// AddColumns adds file columns that the table does not have, as new
	// optional top-level columns, in the same commit as the data (one
	// add-schema + set-current-schema + add-snapshot). They are mapped
	// from their file column automatically; Mapping lists only existing
	// table columns.
	AddColumns []AddColumn `json:"addColumns,omitempty"`

	// --- Phase 3 ---

	// ShredVariants (feature "variantShredding") writes the top-level
	// variant columns of a v3 table shredded (parquet-format
	// VariantShredding.md): iceberg-go infers, for each data file, a typed
	// layout from the file's first rows and stores matching values in typed
	// Parquet columns, the rest in the residual `value`. One switch for the
	// whole load, as iceberg-go shreds every top-level variant column of a
	// file or none. Off (default): written unshredded, whatever the table's
	// write.parquet.shred-variants says (docs/DATA_LOADING.md §16).
	ShredVariants bool `json:"shredVariants,omitempty"`
}

// AddColumn is a new table column filled from a file column.
type AddColumn struct {
	File string `json:"file"`
	Name string `json:"name"`
	// Type is the Iceberg type JSON (e.g. "long", or a struct/list/map
	// object), usually PreviewResponse.ExtraColumns[i].Type.
	Type json.RawMessage `json:"type"`
	Doc  string          `json:"doc,omitempty"`
}

// ExtraColumn is a file column the table does not have (PreviewResponse,
// appends only), with the type inferred for it.
type ExtraColumn struct {
	File string          `json:"file"`
	Type json.RawMessage `json:"type"`
}

// Result answers a successful load.
type Result struct {
	SnapshotID   int64            `json:"snapshotId"`
	Rows         int64            `json:"rows"`
	DataFiles    int              `json:"dataFiles"`
	BytesRead    int64            `json:"bytesRead"`
	BytesWritten int64            `json:"bytesWritten"`
	Warnings     []source.Warning `json:"warnings"`
	// LoadID is the plan's load id (as recorded in the snapshot summary).
	LoadID string `json:"loadId"`
	// Replayed is true when this load id was already committed (e.g. the
	// browser retried after a lost response): nothing was loaded again, and
	// the numbers come from the earlier snapshot's summary.
	Replayed bool `json:"replayed,omitempty"`

	// --- Phase 2 ---
	// SkippedRows / Skipped (a sample, up to 20): rows left out with SkipBadRows.
	SkippedRows int64             `json:"skippedRows,omitempty"`
	Skipped     []source.RowError `json:"skipped,omitempty"`
	// AddedColumns are the names of columns added by Plan.AddColumns.
	AddedColumns []string `json:"addedColumns,omitempty"`
	// Replaced is true for Mode "replace"; RemovedRows and RemovedFiles
	// describe what the overwrite snapshot removed.
	Replaced     bool  `json:"replaced,omitempty"`
	RemovedRows  int64 `json:"removedRows,omitempty"`
	RemovedFiles int   `json:"removedFiles,omitempty"`
	// Created is true for the create-and-load route.
	Created bool `json:"created,omitempty"`

	// --- Phase 3 ---
	// Variants (Plan.ShredVariants, when it applied): per shredded variant
	// column, what the data files hold, read back from their footers. The
	// snapshot summary then has aistor-ui.shred-variants=true.
	Variants []VariantShredding `json:"variants,omitempty"`

	// --- Phase 3 (import route) ---
	// Imported lists the copies the import committed (source key -> key of
	// the copy under the table's data location); DataFiles counts them.
	Imported []ImportedFile `json:"imported,omitempty"`
	// NameMappingSet is true when the commit added schema.name-mapping.default
	// (files without Iceberg field ids).
	NameMappingSet bool `json:"nameMappingSet,omitempty"`
}

// VariantShredding is how a load wrote one variant column with
// Plan.ShredVariants. iceberg-go picks each data file's layout from the
// file's first rows (docs/DATA_LOADING.md §16), so a column can be shredded
// in some files and not in others.
type VariantShredding struct {
	Column string `json:"column"`
	// Files is how many data files were checked, of TotalFiles (the first
	// 64 are read back); ShreddedFiles how many of the checked ones shred
	// the column. Unchecked counts files among the first 64 whose footer
	// could not be read in time.
	Files         int `json:"files"`
	TotalFiles    int `json:"totalFiles"`
	ShreddedFiles int `json:"shreddedFiles"`
	Unchecked     int `json:"unchecked,omitempty"`
	// Fields are the top-level object fields stored as typed columns, those
	// in the most files first (at most 10); MoreFields counts the others.
	Fields     []string `json:"fields,omitempty"`
	MoreFields int      `json:"moreFields,omitempty"`
	// Whole lists layouts that type the value as a whole rather than as an
	// object: "array", or a Parquet type such as "String".
	Whole []string `json:"whole,omitempty"`
}

// ImportedFile is one Parquet object added to the table.
type ImportedFile struct {
	Source string `json:"source"` // s3://bucket/key of the original (unchanged)
	Path   string `json:"path"`   // s3://... of the copy the table references
	Rows   int64  `json:"rows"`
}

// MappingProblemsBody is the `details` of a 422 LoadRejected caused by the
// column mapping (blocking problems only).
// Problems[].column is the TABLE column name, as in PreviewResponse.
type MappingProblemsBody struct {
	Problems []source.Warning `json:"problems"`
}

// RowErrorsBody is the `details` of a 422 LoadRejected, sent as
// {"error": {"message", "type": "LoadRejected", "code": 422, "details": {"errors": [...]}}}
// (apierr gains a way to add details; other errors keep the plain shape).
type RowErrorsBody struct {
	Errors []source.RowError `json:"errors"`
}

// ---------------------------------------------------------------- Phase 3: add existing Parquet files

// ImportListResponse is one level of a bucket under a prefix (ListObjectsV2
// with delimiter "/"), Parquet objects only.
type ImportListResponse struct {
	Bucket string `json:"bucket"`
	Prefix string `json:"prefix"`
	// Folders are the common prefixes one level down (each ends with "/").
	Folders []string `json:"folders"`
	// Objects are the *.parquet objects at this level.
	Objects []ImportObject `json:"objects"`
	// Other counts the objects at this level that are not *.parquet.
	Other int `json:"other"`
	// NextToken, when set, lists more of this level (pass it as token).
	NextToken string `json:"nextToken,omitempty"`
}

// ImportObject is a listed Parquet object.
type ImportObject struct {
	Key          string `json:"key"`
	Size         int64  `json:"size"`
	LastModified string `json:"lastModified,omitempty"`
}

// ImportRequest is the body of the check and import routes.
type ImportRequest struct {
	Bucket string   `json:"bucket"`
	Keys   []string `json:"keys"`
	// SchemaID (import, required) is the schema the check was made against;
	// 409 SchemaChanged if the table moved on.
	SchemaID *int `json:"schemaId,omitempty"`
	// LoadID (import, required): a client-generated UUID recorded in the
	// snapshot summary as aistor-ui.load-id; a repeated id is answered from
	// the committed snapshot (Result.Replayed), as for loads.
	LoadID string `json:"loadId,omitempty"`
}

// ImportCheckResponse answers a check.
type ImportCheckResponse struct {
	SchemaID      int  `json:"schemaId"`
	FormatVersion int  `json:"formatVersion"`
	Partitioned   bool `json:"partitioned"`
	// Files, in the order of the request's keys.
	Files []ImportFileCheck `json:"files"`
	// NameMapping: "present" when the table has schema.name-mapping.default,
	// "set" when files without field ids need it and the import will add it,
	// "" when no file needs it.
	NameMapping string `json:"nameMapping,omitempty"`
	// OK is true when every file can be imported.
	OK bool `json:"ok"`
}

// ImportFileCheck is the check of one object.
type ImportFileCheck struct {
	Key  string `json:"key"`
	Size int64  `json:"size"`
	Rows int64  `json:"rows"`
	// MatchedBy is how the file's columns were matched to the table's:
	// "id" (Iceberg field ids in the file) or "name" (through the table's
	// name mapping); "" when the footer could not be read.
	MatchedBy string `json:"matchedBy,omitempty"`
	// Partition is the file's partition (partition field name -> value as
	// text, null for a null value) on a partitioned table.
	Partition map[string]*string `json:"partition,omitempty"`
	// Problems block the import (column = the file column, or "" for the
	// file as a whole); Warnings do not.
	Problems []source.Warning `json:"problems"`
	Warnings []source.Warning `json:"warnings"`
	OK       bool             `json:"ok"`
}

// ImportProblemsBody is the `details` of a 422 LoadRejected from the import
// route: the checks of the files that cannot be imported.
type ImportProblemsBody struct {
	Files []ImportFileCheck `json:"files"`
}
