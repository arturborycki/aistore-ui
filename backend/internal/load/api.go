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
	Formats  []string `json:"formats"` // "csv", "parquet"
}

// PreviewOptions is the `options` part of a preview request.
type PreviewOptions struct {
	Format source.Format     `json:"format"`
	CSV    source.CSVOptions `json:"csv"`
	// FileSize is the whole file's size; required for Parquet (the sample
	// is the footer).
	FileSize int64 `json:"fileSize"`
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
}

// Plan is the `plan` part of a data request; the `file` part follows it.
type Plan struct {
	Format source.Format     `json:"format"`
	CSV    source.CSVOptions `json:"csv"`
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
