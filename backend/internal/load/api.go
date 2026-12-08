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
	// "createAndLoad", "bucketTruncate", "sortOrder".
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
