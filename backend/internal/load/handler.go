package load

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/table"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/arturborycki/aistore-ui/backend/internal/aistor"
	"github.com/arturborycki/aistore-ui/backend/internal/apierr"
	"github.com/arturborycki/aistore-ui/backend/internal/catalog"
	"github.com/arturborycki/aistore-ui/backend/internal/config"
	"github.com/arturborycki/aistore-ui/backend/internal/load/source"
	"github.com/arturborycki/aistore-ui/backend/internal/session"
)

const (
	// SummaryLoadID is the snapshot summary property naming the load (§6.1).
	SummaryLoadID = "aistor-ui.load-id"
	// SummarySkippedRows is the snapshot summary property counting the rows a
	// load left out with Plan.SkipBadRows (absent when none were).
	SummarySkippedRows = "aistor-ui.skipped-rows"

	maxOptionsBytes   = 64 << 10
	maxPlanBytes      = 64 << 10
	maxCSVSample      = 4 << 20
	maxParquetSample  = 16 << 20
	multipartOverhead = 64 << 10
	maxFieldBytes     = 1 << 20
	maxNestedDepth    = 32
	maxInflatedBytes  = 4 << 30
	rowGroupLimit     = 65536
	// maxCommitAttempts bounds the commits of one load: the first and up to
	// 3 retries after a conflict or an outcome that turned out not to land.
	maxCommitAttempts = 4
	// cleanupTimeout bounds aborting uploads and deleting objects after a
	// failure (the request context may be gone by then).
	cleanupTimeout = 60 * time.Second
)

// Source is the file reader. It is a field of Handler so tests can feed
// record batches without the real CSV/Parquet reader.
type Source struct {
	Infer        func(ctx context.Context, opts source.Options, sample []byte, fileSize int64, lim source.Limits) (*source.Preview, error)
	Open         func(ctx context.Context, opts source.Options, in source.Input, target *iceberg.Schema, mapping []source.ColumnMapping, mem memory.Allocator, lim source.Limits, batchRows int) (array.RecordReader, error)
	CheckMapping func(target *iceberg.Schema, fileTypes *iceberg.Schema, mapping []source.ColumnMapping, formatVersion int) []source.Warning
	// CheckMappingFormat, when set, is used instead of CheckMapping: it knows
	// the file format (NDJSON may load a struct or list as JSON text).
	CheckMappingFormat func(f source.Format, target *iceberg.Schema, fileTypes *iceberg.Schema, mapping []source.ColumnMapping, formatVersion int) []source.Warning
	DefaultMapping     func(target *iceberg.Schema, fileColumns []string) []source.ColumnMapping
}

// RealSource is the source package's reader.
func RealSource() Source {
	return Source{Infer: source.Infer, Open: source.Open, CheckMapping: source.CheckMapping, CheckMappingFormat: source.CheckMappingFormat, DefaultMapping: source.DefaultMapping}
}

// Handler serves the load routes under /c/{cluster}.
type Handler struct {
	Deps   *catalog.Deps
	Config config.DataLoad
	// User identifies the caller for the per-user limits (the session subject).
	User   func(*http.Request) string
	Source Source
	// IdleTimeout fails a load when the upload sends nothing for this long.
	IdleTimeout time.Duration
	Log         *slog.Logger

	lim *limiter
}

// New returns a handler with the real source reader.
func New(d *catalog.Deps, cfg config.DataLoad, user func(*http.Request) string) *Handler {
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	return &Handler{Deps: d, Config: cfg, User: user, Source: RealSource(), IdleTimeout: 60 * time.Second, Log: log,
		lim: newLimiter(cfg.Concurrency, cfg.PerUserPerHour)}
}

// Mount registers the routes (relative to /c/{cluster}). They exist when
// loading is off too, and answer 404 LoadDisabled.
func (h *Handler) Mount(r chi.Router) {
	r.Post("/wh/{wh}/ns/{ns}/load/preview", h.preview)
	r.Post("/wh/{wh}/ns/{ns}/t/{table}/data", h.data)
	r.Post("/wh/{wh}/ns/{ns}/load/create", h.createAndLoad)
	r.Get("/wh/{wh}/ns/{ns}/t/{table}/import/list", h.importList)
	r.Post("/wh/{wh}/ns/{ns}/t/{table}/import/check", h.importCheck)
	r.Post("/wh/{wh}/ns/{ns}/t/{table}/import", h.importFiles)
}

// Capabilities reports the feature to the UI (/auth/me features.load).
func (h *Handler) Capabilities() Capabilities { return CapabilitiesFor(h.Config) }

// CapabilitiesFor reports the feature for a configuration.
func CapabilitiesFor(cfg config.DataLoad) Capabilities {
	if !cfg.Enabled {
		return Capabilities{Enabled: false, Formats: []string{}}
	}
	return Capabilities{Enabled: true, MaxBytes: cfg.MaxBytes, Formats: []string{string(source.CSV), string(source.Parquet), string(source.NDJSON), string(source.XLSX)},
		Features: enabledFeatures()}
}

// Phase 2 features (Capabilities.Features), named as in api.go.
const (
	FeatureSkipBadRows    = "skipBadRows"
	FeatureBucketTruncate = "bucketTruncate"
	FeatureSortOrder      = "sortOrder"
	FeatureReplace        = "replace"
	FeatureAddColumns     = "addColumns"
	FeatureCreateAndLoad  = "createAndLoad"
	// FeatureImportParquet (Phase 3): add existing Parquet files (import routes).
	FeatureImportParquet = "importParquet"
	// FeatureVariant (Phase 3): load JSON into variant columns of v3 tables.
	FeatureVariant = "variant"
	// FeatureGeo (Phase 3): load WKT, WKB and GeoJSON into geometry and
	// geography columns of v3 tables.
	FeatureGeo = "geo"
	// FeatureVariantShredding (Phase 3): Plan.ShredVariants.
	FeatureVariantShredding = "variantShredding"
)

// enabledFeatures lists the Phase 2 and 3 features this server supports;
// add a feature here when its code path is enabled.
func enabledFeatures() []string {
	return []string{FeatureSkipBadRows, FeatureBucketTruncate, FeatureSortOrder, FeatureReplace, FeatureAddColumns, FeatureCreateAndLoad, FeatureImportParquet, FeatureVariant, FeatureGeo, FeatureVariantShredding}
}

// checkMappingFormat is the source's type check of a mapping for a file
// format: Source.CheckMappingFormat when set (NDJSON allows struct/list ->
// string as JSON text), else Source.CheckMapping.
func (h *Handler) checkMappingFormat(f source.Format, target, fileTypes *iceberg.Schema, mapping []source.ColumnMapping, formatVersion int) []source.Warning {
	if h.Source.CheckMappingFormat != nil {
		return h.Source.CheckMappingFormat(f, target, fileTypes, mapping, formatVersion)
	}
	return h.Source.CheckMapping(target, fileTypes, mapping, formatVersion)
}

// streamedFormat reports whether f is read from the request stream (CSV,
// NDJSON; gzip allowed) rather than staged for random access (Parquet).
func streamedFormat(f source.Format) bool { return f == source.CSV || f == source.NDJSON }

// formatName names a format in messages.
func formatName(f source.Format) string {
	switch f {
	case source.Parquet:
		return "Parquet"
	case source.XLSX:
		return "Excel"
	}
	return strings.ToUpper(string(f))
}

// stagedFormat reports whether f needs random access, so the upload is
// staged as an object and read back with ranged GETs (§6.1 step 4):
// Parquet (footer at the end) and Excel (zip directory at the end).
func stagedFormat(f source.Format) bool { return f == source.Parquet || f == source.XLSX }

func (h *Handler) sourceLimits() source.Limits {
	return source.Limits{MaxColumns: h.Config.MaxColumns, MaxFieldBytes: maxFieldBytes,
		MaxInflated: min(h.Config.MaxBytes*10, maxInflatedBytes), MaxNestedDepth: maxNestedDepth}
}

// ---------------------------------------------------------------- errors

// loadError is an API error with an optional details object.
type loadError struct {
	status  int
	typ     string
	msg     string
	details any
	// op and action name the AIStor step that refused (403).
	op, action string
}

func (e *loadError) Error() string { return e.typ + ": " + e.msg }

func newErr(status int, typ, format string, a ...any) *loadError {
	return &loadError{status: status, typ: typ, msg: fmt.Sprintf(format, a...)}
}

func (e *loadError) write(w http.ResponseWriter) {
	if e.op != "" {
		w.Header().Set("X-Aistor-Operation", e.op)
	}
	if e.action != "" {
		w.Header().Set("X-Aistor-Action", e.action)
	}
	if e.details != nil {
		apierr.WriteDetails(w, e.status, e.typ, e.msg, e.details)
		return
	}
	apierr.Write(w, e.status, e.typ, e.msg)
}

// opLabels describes the AIStor operations a load performs, for messages.
var opLabels = map[string]string{
	"GetTable":                "loading the table",
	"CreateTable":             "creating the table",
	"CommitTable":             "committing the new snapshot",
	"PutObject":               "writing a data or metadata file",
	"CreateMultipartUpload":   "writing a data file",
	"UploadPart":              "writing a data file",
	"CompleteMultipartUpload": "writing a data file",
	"GetObject":               "reading the table's manifests",
	"HeadObject":              "reading the table's manifests",
	"DeleteObject":            "removing a file",
	// Adding existing Parquet files (Phase 3).
	"ListObjectsV2":   "listing the bucket",
	"GetSourceObject": "reading a Parquet file to add",
	"CopyObject":      "copying a Parquet file into the table",
}

// classify maps any error of a load to the API error the user sees.
func classify(err error) *loadError {
	var le *loadError
	var rowErrs *source.RowErrors
	var ue *upstreamError
	var mbe *http.MaxBytesError
	switch {
	case errors.As(err, &le):
		return le
	case errors.As(err, &rowErrs):
		errs := rowErrs.Errors
		if errs == nil {
			errs = []source.RowError{}
		}
		return &loadError{status: http.StatusUnprocessableEntity, typ: "LoadRejected", msg: rowErrs.Error() + "; nothing was loaded", details: RowErrorsBody{Errors: errs}}
	case errors.Is(err, errTooManyPartitions):
		return newErr(http.StatusUnprocessableEntity, "LoadRejected", "%s; nothing was loaded. Load fewer partitions at a time, or use Spark, Trino or PyIceberg", cleanMsg(err))
	case errors.Is(err, source.ErrLimit), errors.Is(err, source.ErrFormat):
		return newErr(http.StatusUnprocessableEntity, "LoadRejected", "%s; nothing was loaded", cleanMsg(err))
	case errors.Is(err, errors.ErrUnsupported):
		return newErr(http.StatusNotImplemented, "NotImplemented", "reading this file is not supported by this server yet")
	case errors.As(err, &mbe):
		return newErr(http.StatusRequestEntityTooLarge, "TooLarge", "the upload is larger than the %d bytes this server accepts; use Spark, Trino or PyIceberg for larger loads", mbe.Limit)
	case errors.As(err, &ue):
		what := opLabels[ue.Op]
		if what == "" {
			what = ue.Op
		}
		switch {
		case ue.Status == http.StatusForbidden || ue.Status == http.StatusUnauthorized:
			msg := fmt.Sprintf("AIStor refused %s (%s, needs %s): %s", what, ue.Op, ue.Action, ue.Msg)
			return &loadError{status: ue.Status, typ: ue.Type, msg: msg, op: ue.Op, action: ue.Action}
		case ue.Status == http.StatusNotFound && ue.Op == "GetTable":
			return &loadError{status: http.StatusNotFound, typ: ue.Type, msg: ue.Msg, op: ue.Op}
		}
		return &loadError{status: http.StatusBadGateway, typ: "UpstreamError", msg: fmt.Sprintf("%s failed: HTTP %d %s: %s", what, ue.Status, ue.Type, ue.Msg), op: ue.Op}
	case errors.Is(err, catalog.ErrReauthenticate), errors.Is(err, catalog.ErrCredentialsExpired), errors.Is(err, catalog.ErrClusterUnavailable):
		status, code, msg := catalog.ClassifyTransportErr(err)
		return &loadError{status: status, typ: code, msg: msg}
	case errors.Is(err, os.ErrDeadlineExceeded):
		return newErr(http.StatusRequestTimeout, "LoadTimeout", "the upload stalled (no data received in time); nothing was loaded")
	case errors.Is(err, context.DeadlineExceeded):
		return newErr(http.StatusRequestTimeout, "LoadTimeout", "the load took longer than this server allows; nothing was loaded")
	case errors.Is(err, context.Canceled):
		return newErr(499, "ClientClosedRequest", "the load was cancelled; nothing was loaded")
	}
	var se *aistor.STSError
	if errors.As(err, &se) {
		status, code, msg := catalog.ClassifyTransportErr(err)
		return &loadError{status: status, typ: code, msg: msg}
	}
	return newErr(http.StatusBadGateway, "LoadFailed", "%s", cleanMsg(err))
}

// cleanMsg shortens an error message for the user.
func cleanMsg(err error) string {
	s := err.Error()
	if len(s) > 1000 {
		s = s[:1000] + "…"
	}
	return s
}

// ---------------------------------------------------------------- request plumbing

// target is the validated path of a request.
type target struct {
	cluster string
	client  *aistor.Client
	params  *catalog.Params
}

func (h *Handler) target(r *http.Request, withTable bool) (*target, *loadError) {
	cluster := chi.URLParam(r, "cluster")
	client, ok := h.Deps.Clients[cluster]
	if !ok {
		return nil, newErr(http.StatusNotFound, "NoSuchCluster", "unknown cluster")
	}
	wh, err := url.PathUnescape(chi.URLParam(r, "wh"))
	if err != nil || catalog.ValidWarehouse(wh) != nil {
		return nil, newErr(http.StatusBadRequest, "ValidationError", "invalid warehouse")
	}
	ns, err := catalog.ParseNamespace(chi.URLParam(r, "ns"))
	if err != nil {
		return nil, newErr(http.StatusBadRequest, "ValidationError", "invalid namespace")
	}
	p := &catalog.Params{Warehouse: wh, Namespace: ns}
	if withTable {
		name, err := url.PathUnescape(chi.URLParam(r, "table"))
		if err != nil || catalog.ValidName("table", name) != nil {
			return nil, newErr(http.StatusBadRequest, "ValidationError", "invalid table name")
		}
		p.Name = name
	}
	return &target{cluster: cluster, client: client, params: p}, nil
}

// sender returns the sendFunc for the caller's credentials on cluster.
func (h *Handler) sender(r *http.Request, cluster string) sendFunc {
	return func(ctx context.Context, send func(*session.Credentials) (*http.Response, error)) (*http.Response, error) {
		return h.Deps.Upstream(r.WithContext(ctx), cluster, send)
	}
}

func (h *Handler) requestID(r *http.Request) string {
	if h.Deps.RequestID == nil {
		return ""
	}
	return h.Deps.RequestID(r)
}

func (h *Handler) catalogFor(r *http.Request, t *target, oio *objectIO, tune bool) *tableCatalog {
	return &tableCatalog{client: t.client, send: h.sender(r, t.cluster), requestID: h.requestID(r), params: t.params, io: oio, tune: tune}
}

// multipartBody checks the Content-Type and returns a part reader.
func multipartBody(r *http.Request, body io.Reader) (*multipart.Reader, *loadError) {
	mt, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "multipart/form-data" || params["boundary"] == "" {
		return nil, newErr(http.StatusUnsupportedMediaType, "UnsupportedMediaType", "the request body must be multipart/form-data")
	}
	return multipart.NewReader(body, params["boundary"]), nil
}

// nextPart returns the next part, which must be called name.
func nextPart(mr *multipart.Reader, name string) (*multipart.Part, error) {
	p, err := mr.NextPart()
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) || errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, context.Canceled) {
			return nil, err
		}
		return nil, newErr(http.StatusBadRequest, "BadRequest", "missing the %q part of the request", name)
	}
	if p.FormName() != name {
		p.Close()
		return nil, newErr(http.StatusBadRequest, "BadRequest", "expected the %q part, got %q (the %q part must come first)", name, p.FormName(), "plan")
	}
	return p, nil
}

// readPart reads a part of at most max bytes.
func readPart(p *multipart.Part, max int64, what string) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(p, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, newErr(http.StatusRequestEntityTooLarge, "TooLarge", "the %s part is larger than %d bytes", what, max)
	}
	return data, nil
}

func decodeJSON(data []byte, v any, what string) *loadError {
	if err := json.Unmarshal(data, v); err != nil {
		return newErr(http.StatusBadRequest, "BadRequest", "invalid %s: %v", what, err)
	}
	return nil
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(v)
}

func earlier(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// deadlineReader extends the connection's read deadline as upload bytes
// arrive (idle timeout), never past the load's overall deadline (§8).
type deadlineReader struct {
	r    io.ReadCloser
	rc   *http.ResponseController
	idle time.Duration
	end  time.Time
	last time.Time
}

func (d *deadlineReader) Read(p []byte) (int, error) {
	if now := time.Now(); now.Sub(d.last) >= time.Second {
		_ = d.rc.SetReadDeadline(earlier(now.Add(d.idle), d.end))
		d.last = now
	}
	return d.r.Read(p)
}

func (d *deadlineReader) Close() error { return d.r.Close() }

// countingReader counts the bytes read through it.
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// drain reads what is left of the request body so the browser, which is
// still uploading, receives the error response instead of a reset.
func drain(r *http.Request, body io.Reader) {
	if body == nil || r.Context().Err() != nil {
		return
	}
	_, _ = io.Copy(io.Discard, body)
}

// tableARN names the table for audit records.
func tableARN(p *catalog.Params, uuid string) string {
	if uuid == "" {
		uuid = "*"
	}
	return "arn:aws:s3tables:::bucket/" + p.Warehouse + "/table/" + uuid
}

func (h *Handler) audit(r *http.Request, t *target, ev *catalog.AuditEvent, start time.Time, status int, errMsg string) {
	if h.Deps.Audit == nil {
		return
	}
	ev.Cluster = t.cluster
	ev.Resource = strings.Join([]string{t.cluster, t.params.Warehouse, t.params.NamespaceString(), t.params.Name}, "/")
	ev.Status = status
	ev.Error = errMsg
	ev.DurationMs = time.Since(start).Milliseconds()
	switch {
	case status >= 200 && status < 300:
		ev.Outcome = "success"
	case status == http.StatusForbidden || status == http.StatusUnauthorized:
		ev.Outcome = "denied"
	default:
		ev.Outcome = "failure"
	}
	h.Deps.Audit(r, *ev)
}

// ---------------------------------------------------------------- preview

func (h *Handler) preview(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !h.Config.Enabled {
		newErr(http.StatusNotFound, "LoadDisabled", "loading data is turned off on this server").write(w)
		return
	}
	t, le := h.target(r, false)
	if le != nil {
		le.write(w)
		return
	}
	body := http.MaxBytesReader(w, r.Body, maxOptionsBytes+max(maxParquetSample, source.MaxXLSXSample)+multipartOverhead)
	res, err := h.runPreview(r, t, body)
	if err != nil {
		e := classify(err)
		if e.status != http.StatusRequestEntityTooLarge {
			drain(r, body)
		}
		e.write(w)
		return
	}
	writeJSON(w, res)
}

func (h *Handler) runPreview(r *http.Request, t *target, body io.Reader) (*PreviewResponse, error) {
	mr, le := multipartBody(r, body)
	if le != nil {
		return nil, le
	}
	p, err := nextPart(mr, "options")
	if err != nil {
		return nil, err
	}
	raw, err := readPart(p, maxOptionsBytes, "options")
	if err != nil {
		return nil, err
	}
	var opts PreviewOptions
	if le := decodeJSON(raw, &opts, "options"); le != nil {
		return nil, le
	}
	limit := int64(maxCSVSample)
	switch opts.Format {
	case source.CSV, source.NDJSON:
	case source.Parquet:
		limit = maxParquetSample
		if opts.FileSize <= 0 {
			return nil, newErr(http.StatusBadRequest, "BadRequest", "fileSize is required for Parquet")
		}
	case source.XLSX:
		limit = source.MaxXLSXSample
		if opts.FileSize <= 0 {
			return nil, newErr(http.StatusBadRequest, "BadRequest", "fileSize is required for Excel")
		}
	default:
		return nil, newErr(http.StatusBadRequest, "BadRequest", "format must be csv, parquet, ndjson or xlsx")
	}
	if len(opts.Ranges) > 0 && opts.Format != source.XLSX {
		return nil, newErr(http.StatusBadRequest, "BadRequest", "ranges are only used for Excel samples")
	}
	if opts.FileSize < 0 {
		return nil, newErr(http.StatusBadRequest, "BadRequest", "fileSize must not be negative")
	}
	fv := opts.FormatVersion
	if fv == 0 {
		fv = 2
	}
	if fv < 1 || fv > 3 {
		return nil, newErr(http.StatusBadRequest, "BadRequest", "formatVersion must be 1, 2 or 3")
	}

	// For an append, the table decides the format version, so load it first.
	var meta table.Metadata
	if opts.Table != "" {
		if catalog.ValidName("table", opts.Table) != nil {
			return nil, newErr(http.StatusBadRequest, "BadRequest", "invalid table name")
		}
		tp := *t.params
		tp.Name = opts.Table
		tt := *t
		tt.params = &tp
		data, err := h.catalogFor(r, &tt, nil, false).loadRaw(r.Context())
		if err != nil {
			return nil, err
		}
		if meta, _, err = parseMetadata(data, false); err != nil {
			return nil, err
		}
		fv = meta.FormatVersion()
	}

	sp, err := nextPart(mr, "sample")
	if err != nil {
		return nil, err
	}
	sample, err := readPart(sp, limit, "sample")
	if err != nil {
		return nil, err
	}
	pv, err := h.Source.Infer(r.Context(), source.Options{Format: opts.Format, CSV: opts.CSV, XLSX: opts.XLSX, SampleRanges: opts.Ranges, FormatVersion: fv},
		sample, opts.FileSize, h.sourceLimits())
	if err != nil {
		return nil, err
	}
	res := &PreviewResponse{Columns: pv.Columns, Rows: pv.Rows, RowCount: pv.RowCount, Warnings: pv.Warnings, Sheets: pv.Sheets, Sheet: pv.Sheet}
	if res.Columns == nil {
		res.Columns = []string{}
	}
	if res.Rows == nil {
		res.Rows = [][]*string{}
	}
	if res.Warnings == nil {
		res.Warnings = []source.Warning{}
	}
	if pv.Schema != nil {
		if res.Schema, err = json.Marshal(pv.Schema); err != nil {
			return nil, err
		}
	} else {
		res.Schema = json.RawMessage(`null`)
	}
	if meta != nil {
		sc := meta.CurrentSchema()
		if res.TableSchema, err = json.Marshal(sc); err != nil {
			return nil, err
		}
		id := sc.ID
		res.SchemaID = &id
		res.FormatVersion = meta.FormatVersion()
		if opts.Mapping != nil {
			res.Mapping = opts.Mapping
		} else {
			res.Mapping = h.Source.DefaultMapping(sc, pv.Columns)
		}
		if res.Mapping == nil {
			res.Mapping = []source.ColumnMapping{}
		}
		fileTypes := pv.Schema
		if fileTypes == nil {
			fileTypes = iceberg.NewSchema(0)
		}
		res.Problems = append(checkMapping(sc, res.Mapping, h.Config.MaxColumns), h.checkMappingFormat(opts.Format, sc, fileTypes, res.Mapping, res.FormatVersion)...)
		if res.Problems == nil {
			res.Problems = []source.Warning{}
		}
		if res.ExtraColumns, err = extraColumns(sc, pv.Schema, res.Mapping); err != nil {
			return nil, err
		}
	}
	return res, nil
}

// checkMapping is the BFF's own check of a mapping: known table columns,
// none twice, required columns fed from the file. source.CheckMapping adds
// the type checks.
func checkMapping(target *iceberg.Schema, mapping []source.ColumnMapping, maxColumns int) []source.Warning {
	var out []source.Warning
	if len(mapping) > maxColumns {
		return []source.Warning{{Message: fmt.Sprintf("the mapping has more than %d columns", maxColumns), Blocking: true}}
	}
	seen := map[string]bool{}
	for _, m := range mapping {
		if _, ok := target.FindFieldByName(m.Table); !ok || strings.Contains(m.Table, ".") {
			out = append(out, source.Warning{Column: m.Table, Message: "the table has no column " + strconv.Quote(m.Table), Blocking: true})
			continue
		}
		if seen[m.Table] {
			out = append(out, source.Warning{Column: m.Table, Message: "column " + strconv.Quote(m.Table) + " is mapped twice", Blocking: true})
		}
		seen[m.Table] = true
	}
	for _, f := range target.Fields() {
		if !f.Required {
			continue
		}
		mapped := false
		for _, m := range mapping {
			mapped = mapped || (m.Table == f.Name && m.File != "")
		}
		if !mapped {
			out = append(out, source.Warning{Column: f.Name, Message: "required column " + strconv.Quote(f.Name) + " has no file column", Blocking: true})
		}
	}
	return out
}

// ---------------------------------------------------------------- data

func (h *Handler) data(w http.ResponseWriter, r *http.Request) { h.serveLoad(w, r, false) }

// createAndLoad creates a table and loads a file into it in one commit
// (a staged create, Phase 2).
func (h *Handler) createAndLoad(w http.ResponseWriter, r *http.Request) { h.serveLoad(w, r, true) }

func (h *Handler) serveLoad(w http.ResponseWriter, r *http.Request, create bool) {
	start := time.Now()
	w.Header().Set("Cache-Control", "no-store")
	if !h.Config.Enabled {
		newErr(http.StatusNotFound, "LoadDisabled", "loading data is turned off on this server").write(w)
		return
	}
	t, le := h.target(r, !create)
	if le != nil {
		le.write(w)
		return
	}
	ev := &catalog.AuditEvent{Operation: "LoadTableData", Action: "s3tables:UpdateTable", ARN: tableARN(t.params, "")}
	extra := int64(0)
	if create {
		ev.Operation, ev.Action, extra = "CreateTableFromFile", "s3tables:CreateTable", maxCreateBytes
	}
	user := ""
	if h.User != nil {
		user = h.User(r)
	}
	release, le := h.lim.acquire(user, time.Now())
	if le != nil {
		h.audit(r, t, ev, start, le.status, le.msg)
		le.write(w)
		return
	}
	released := false
	releaseOnce := func() {
		if !released {
			released = true
			release()
		}
	}
	defer releaseOnce()

	deadline := start.Add(h.Config.Timeout)
	ctx, cancel := context.WithDeadline(r.Context(), deadline)
	defer cancel()
	rc := http.NewResponseController(w)
	idle := h.IdleTimeout
	if idle <= 0 {
		idle = 60 * time.Second
	}
	_ = rc.SetReadDeadline(earlier(start.Add(idle), deadline))
	_ = rc.SetWriteDeadline(deadline.Add(time.Minute))
	body := http.MaxBytesReader(w, &deadlineReader{r: r.Body, rc: rc, idle: idle, end: deadline}, h.Config.MaxBytes+maxPlanBytes+multipartOverhead+extra)

	j := &job{h: h, r: r.WithContext(ctx), t: t, ev: ev}
	j.create = create
	res, err := j.run(ctx, body)
	if err != nil {
		e := classify(err)
		if j.remaining > 0 {
			e.msg += fmt.Sprintf(". %d file(s) already written could not be removed (deleting needs s3:DeleteObject); no snapshot references them, and AIStor's unreferenced-file removal will delete them", j.remaining)
		}
		if j.unknown {
			e.msg += ". The commit's outcome is unknown: check the table's snapshots for load id " + j.loadID + " before loading again"
		}
		h.audit(r, t, ev, start, e.status, e.msg)
		releaseOnce()
		if e.status != http.StatusRequestEntityTooLarge && !j.bodyDone {
			drain(r, body)
		}
		if ctx.Err() != nil && r.Context().Err() == nil {
			// The overall deadline passed while reading: give the response its own time.
			_ = rc.SetWriteDeadline(time.Now().Add(30 * time.Second))
		}
		e.write(w)
		return
	}
	h.audit(r, t, ev, start, http.StatusOK, "")
	releaseOnce()
	drain(r, body)
	writeJSON(w, res)
}

// job is one data load.
type job struct {
	h  *Handler
	r  *http.Request
	t  *target
	ev *catalog.AuditEvent

	loadID   string
	io       *objectIO
	cat      *tableCatalog
	bodyDone bool
	// remaining counts objects left behind after a failure; unknown marks a
	// commit whose outcome could not be established.
	remaining int
	unknown   bool
	// summary holds snapshot summary properties added by the write (e.g.
	// SummarySkippedRows), next to the load id.
	summary map[string]string

	phase2

	// nameMapping (imports of files without field ids) lets the append set
	// schema.name-mapping.default when the table lacks it.
	nameMapping bool
	// precommit, when set, checks the table before every commit attempt
	// (the first and each retry), e.g. that the name mapping an import was
	// checked against is still the table's.
	precommit func(table.Metadata) error

	// shredColumns (Plan.ShredVariants on a v3 table): the top-level variant
	// columns the load feeds; when set, iceberg-go's variant shredding is on
	// for the write.
	shredColumns []string
}

// summaryProps are the snapshot summary properties of this load's commit.
func (j *job) summaryProps() iceberg.Properties {
	props := iceberg.Properties{SummaryLoadID: j.loadID}
	for k, v := range j.summary {
		props[k] = v
	}
	return props
}

func (j *job) param(k, v string) {
	if j.ev.Params == nil {
		j.ev.Params = map[string]string{}
	}
	j.ev.Params[k] = v
}

func (j *job) run(ctx context.Context, body io.Reader) (*Result, error) {
	h := j.h
	mr, le := multipartBody(j.r, body)
	if le != nil {
		return nil, le
	}
	var create []byte
	if j.create {
		var err error
		if create, err = j.readCreate(mr); err != nil {
			return nil, err
		}
	}
	pp, err := nextPart(mr, "plan")
	if err != nil {
		return nil, err
	}
	raw, err := readPart(pp, maxPlanBytes, "plan")
	if err != nil {
		return nil, err
	}
	var plan Plan
	if le := decodeJSON(raw, &plan, "plan"); le != nil {
		return nil, le
	}
	if !streamedFormat(plan.Format) && !stagedFormat(plan.Format) {
		return nil, newErr(http.StatusBadRequest, "BadRequest", "format must be csv, parquet, ndjson or xlsx")
	}
	if plan.MaxSkippedRows < 0 {
		return nil, newErr(http.StatusBadRequest, "BadRequest", "maxSkippedRows must not be negative")
	}
	loadUUID, err := uuid.Parse(plan.LoadID)
	if err != nil || plan.LoadID == "" {
		return nil, newErr(http.StatusBadRequest, "BadRequest", "loadId must be a UUID")
	}
	j.loadID = loadUUID.String()
	j.param("loadId", j.loadID)
	j.param("format", string(plan.Format))
	if plan.FileSize > h.Config.MaxBytes {
		return nil, newErr(http.StatusRequestEntityTooLarge, "TooLarge", "the file is larger than the %d bytes this server accepts; use Spark, Trino or PyIceberg for larger loads", h.Config.MaxBytes)
	}
	if le := j.checkMode(&plan); le != nil {
		return nil, le
	}
	addCols, le := parseAddColumns(plan, h.Config.MaxColumns)
	if le != nil {
		return nil, le
	}

	// 1. Load the table with the caller's credentials (or stage-create it).
	j.io = newObjectIO(j.t.client, h.sender(j.r, j.t.cluster), h.requestID(j.r), h.Config.MaxPartitions)
	j.cat = h.catalogFor(j.r, j.t, j.io, true)
	var tbl *table.Table
	if j.create {
		var res *Result
		if tbl, res, err = j.stageCreate(ctx, create, plan); res != nil || err != nil {
			return res, err
		}
	} else if tbl, err = j.cat.LoadTable(ctx, nil); err != nil {
		return nil, err
	}
	meta := tbl.Metadata()
	j.ev.ARN = tableARN(j.t.params, meta.TableUUID().String())

	// Asked before: answer from the snapshot (a retry after a lost response).
	if s := findLoad(meta, j.loadID); s != nil {
		return j.replayResult(s, plan), nil
	}

	// 2. Validate the plan against the table (a new table's schema is the
	// create's, so there is no schema id to compare).
	sc := meta.CurrentSchema()
	if !j.create && plan.SchemaID != sc.ID {
		return nil, newErr(http.StatusConflict, "SchemaChanged", "the table's schema changed since the preview (schema %d, now %d); review the mapping and load again", plan.SchemaID, sc.ID)
	}
	if err := checkTableWritable(meta); err != nil {
		return nil, err
	}
	location := strings.TrimSuffix(meta.Location(), "/")
	dataPath := strings.TrimSuffix(meta.Properties().Get(table.WriteDataPathKey, location+"/data"), "/")
	if !under(location, dataPath+"/x") {
		return nil, newErr(http.StatusUnprocessableEntity, "LoadRejected", "the table writes data outside its location (write.data.path); loading into it is not supported")
	}
	j.io.dataPath = dataPath
	fv := meta.FormatVersion()
	fileTypes, le := fileSchema(plan, sc)
	if le != nil {
		return nil, le
	}
	wtbl := tbl
	if len(addCols) > 0 {
		// The data files are written with the evolved schema; the mapping
		// gains the new columns, each fed from its file column.
		haveFileSchema := len(plan.FileSchema) > 0 && string(plan.FileSchema) != "null"
		if wtbl, err = j.evolve(tbl, addCols, fileTypes, haveFileSchema); err != nil {
			return nil, err
		}
		sc = wtbl.Schema()
		plan.Mapping = append(slices.Clone(plan.Mapping), addedMappings(addCols)...)
	}
	problems := checkMapping(sc, plan.Mapping, h.Config.MaxColumns)
	problems = append(problems, h.checkMappingFormat(plan.Format, sc, fileTypes, plan.Mapping, fv)...)
	var blocking []source.Warning
	for _, p := range problems {
		if p.Blocking {
			blocking = append(blocking, p)
		}
	}
	if len(blocking) > 0 {
		return nil, &loadError{status: http.StatusUnprocessableEntity, typ: "LoadRejected",
			msg: "the column mapping cannot be loaded: " + blocking[0].Message, details: MappingProblemsBody{Problems: blocking}}
	}
	schemaID, specID := meta.CurrentSchema().ID, meta.DefaultPartitionSpec()
	j.cat.schemaID, j.cat.specID = &schemaID, &specID

	// 3. The file.
	fp, err := nextPart(mr, "file")
	if err != nil {
		return nil, err
	}
	file := &countingReader{r: fp}
	opts := source.Options{Format: plan.Format, CSV: plan.CSV, XLSX: plan.XLSX, FormatVersion: fv, SkipBadRows: plan.SkipBadRows, MaxSkippedRows: plan.MaxSkippedRows,
		TableProperties: wtbl.Metadata().Properties()}
	if plan.SkipBadRows {
		j.param("skipBadRows", "true")
	}
	if plan.ShredVariants && fv >= 3 {
		if j.shredColumns = shredColumns(sc, plan.Mapping); len(j.shredColumns) > 0 {
			j.param("shredVariants", "true")
		}
	}
	res, err := j.write(ctx, wtbl, opts, plan, file, loadUUID)
	j.param("bytesIn", strconv.FormatInt(file.n, 10))
	if err != nil {
		return nil, err
	}
	res.BytesRead = file.n
	j.finish(res, plan)
	return res, nil
}

// fileSchema returns the file's column types for CheckMapping: the plan's
// fileSchema (the preview's inferred schema) when sent, else the mapped
// table columns' own types (so only names and required columns are checked).
func fileSchema(plan Plan, target *iceberg.Schema) (*iceberg.Schema, *loadError) {
	if len(plan.FileSchema) > 0 && string(plan.FileSchema) != "null" {
		var s iceberg.Schema
		if err := json.Unmarshal(plan.FileSchema, &s); err != nil {
			return nil, newErr(http.StatusBadRequest, "BadRequest", "invalid fileSchema: %v", err)
		}
		return &s, nil
	}
	var fields []iceberg.NestedField
	seen := map[string]bool{}
	for _, m := range plan.Mapping {
		f, ok := target.FindFieldByName(m.Table)
		if m.File == "" || !ok || seen[m.File] {
			continue
		}
		seen[m.File] = true
		fields = append(fields, iceberg.NestedField{ID: len(fields) + 1, Name: m.File, Type: f.Type})
	}
	return iceberg.NewSchema(0, fields...), nil
}

// checkTableWritable refuses tables the loader cannot write (§6.1 step 7).
func checkTableWritable(meta table.Metadata) error {
	if f := meta.Properties().Get(table.WriteFormatDefaultKey, "parquet"); !strings.EqualFold(f, "parquet") {
		return newErr(http.StatusUnprocessableEntity, "LoadRejected", "the table writes %s files; only Parquet is supported", f)
	}
	spec := meta.PartitionSpec()
	sc := meta.CurrentSchema()
	for _, f := range spec.Fields() {
		switch f.Transform.(type) {
		case iceberg.IdentityTransform, iceberg.YearTransform, iceberg.MonthTransform, iceberg.DayTransform, iceberg.HourTransform, iceberg.VoidTransform:
		case iceberg.BucketTransform, iceberg.TruncateTransform:
			src, ok := sc.FindFieldByID(f.FirstSourceID())
			if len(f.SourceIDs) != 1 || !ok {
				return newErr(http.StatusUnprocessableEntity, "LoadRejected", "partition field %q has no single source column in the current schema; loading into it is not supported", f.Name)
			}
			if !loadableTransform(f.Transform, src.Type) {
				return newErr(http.StatusUnprocessableEntity, "LoadRejected", "partition field %q uses the %s transform on a %s column, which loading does not support", f.Name, f.Transform, src.Type)
			}
		default:
			return newErr(http.StatusUnprocessableEntity, "LoadRejected", "partition field %q uses the %s transform, which loading does not support (identity, year, month, day, hour, bucket and truncate are supported)", f.Name, f.Transform)
		}
	}
	return nil
}

// loadableTransform reports whether the loader writes bucket or truncate
// partition values for a source column of type t. iceberg-go v0.8.0's
// partitioned writer computes them; transforms_test.go checks every type
// listed here against the spec's reference hashes and truncate rules
// through that writer (bucket: Murmur3 x86_32 of the spec's byte forms,
// with nanosecond timestamps hashed as microseconds; truncate: floor to a
// multiple of W for integers and decimal unscaled values, the first W code
// points of a string, the first W bytes of binary). The spec allows no
// other source types for these transforms.
func loadableTransform(tr iceberg.Transform, t iceberg.Type) bool {
	switch tr.(type) {
	case iceberg.BucketTransform:
		switch t.(type) {
		case iceberg.Int32Type, iceberg.Int64Type, iceberg.DecimalType, iceberg.DateType, iceberg.TimeType,
			iceberg.TimestampType, iceberg.TimestampTzType, iceberg.TimestampNsType, iceberg.TimestampTzNsType,
			iceberg.StringType, iceberg.UUIDType, iceberg.FixedType, iceberg.BinaryType:
			return true
		}
	case iceberg.TruncateTransform:
		switch t.(type) {
		case iceberg.Int32Type, iceberg.Int64Type, iceberg.DecimalType, iceberg.StringType, iceberg.BinaryType:
			return true
		}
	}
	return false
}

// findLoad returns the snapshot a load with this id committed, if any.
func findLoad(meta table.Metadata, loadID string) *table.Snapshot {
	snaps := meta.Snapshots()
	for i := len(snaps) - 1; i >= 0; i-- {
		s := snaps[i]
		if s.Summary != nil && s.Summary.Properties[SummaryLoadID] == loadID {
			return &s
		}
	}
	return nil
}

func replayed(s *table.Snapshot, loadID string) *Result {
	res := &Result{SnapshotID: s.SnapshotID, LoadID: loadID, Replayed: true, Warnings: []source.Warning{
		{Message: "this load was already committed (snapshot " + strconv.FormatInt(s.SnapshotID, 10) + "); the file was not loaded again"}}}
	if s.Summary != nil {
		res.Rows, _ = strconv.ParseInt(s.Summary.Properties["added-records"], 10, 64)
		n, _ := strconv.Atoi(s.Summary.Properties["added-data-files"])
		res.DataFiles = n
		res.BytesWritten, _ = strconv.ParseInt(s.Summary.Properties["added-files-size"], 10, 64)
		res.SkippedRows, _ = strconv.ParseInt(s.Summary.Properties[SummarySkippedRows], 10, 64)
		if s.Summary.Properties[SummaryShredVariants] == "true" {
			// The report (Result.Variants) comes from the write, not the summary.
			res.Warnings = append(res.Warnings, source.Warning{Message: "the variant columns were written shredded; what was shredded is reported only by the load that wrote the files, not by a repeated one"})
		}
	}
	return res
}

// write reads the file, writes data files and commits. On failure it aborts
// uploads and removes what it wrote, unless the commit may have landed.
func (j *job) write(ctx context.Context, tbl *table.Table, opts source.Options, plan Plan, file *countingReader, loadUUID uuid.UUID) (res *Result, err error) {
	h := j.h
	cleanCtx := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	}
	staging := ""
	defer func() {
		cctx, cancel := cleanCtx()
		defer cancel()
		switch {
		case err != nil && !j.unknown:
			j.remaining = j.io.cleanup(cctx)
		case err != nil:
			j.io.abortOpen(cctx)
		case staging != "":
			// Committed: only the staging object is left to remove.
			if rerr := j.io.Remove(cctx, staging); rerr != nil {
				res.Warnings = append(res.Warnings, source.Warning{Message: "the uploaded " + formatName(plan.Format) + " file could not be removed from " + staging + "; AIStor's unreferenced-file removal will delete it"})
			}
		}
	}()

	wctx, cancelWrite := context.WithCancel(ctx)
	defer cancelWrite()
	in := source.Input{Reader: file}
	if stagedFormat(plan.Format) {
		// Parquet and Excel need random access: stage the upload, then read
		// it back with ranged GETs (§6.1 step 4).
		staging = j.io.dataPath + "/_staging/" + j.loadID + "." + string(plan.Format)
		w, err := j.io.Create(wctx, staging)
		if err != nil {
			return nil, err
		}
		if _, err := io.Copy(w, file); err != nil {
			if mw, ok := w.(*multipartWriter); ok {
				mw.fail()
			}
			return nil, err
		}
		j.bodyDone = true
		if err := w.Close(); err != nil {
			return nil, err
		}
		f, err := j.io.Open(wctx, staging)
		if err != nil {
			return nil, err
		}
		rf := f.(*remoteFile)
		in = source.Input{ReaderAt: rf, Size: rf.size}
	}

	rdr, err := h.Source.Open(wctx, opts, in, tbl.Schema(), plan.Mapping, memory.DefaultAllocator, h.sourceLimits(), 0)
	if err != nil {
		return nil, err
	}
	defer rdr.Release()

	out, err := j.writeData(wctx, cancelWrite, tbl, rdr, opts, loadUUID)
	if err != nil {
		return nil, err
	}
	dfs, rows, size := out.files, out.rows, out.bytes
	j.bodyDone = true
	j.param("rows", strconv.FormatInt(rows, 10))
	j.param("dataFiles", strconv.Itoa(len(dfs)))
	if (rows == 0 || len(dfs) == 0) && out.skipped > 0 {
		return nil, &loadError{status: http.StatusUnprocessableEntity, typ: "LoadRejected",
			msg: fmt.Sprintf("every row of the file was skipped (%d bad rows); nothing was loaded", out.skipped), details: RowErrorsBody{Errors: out.sample}}
	}
	if rows == 0 || len(dfs) == 0 {
		return nil, newErr(http.StatusUnprocessableEntity, "LoadRejected", "the file has no data rows; nothing was loaded")
	}

	snap, err := j.commit(ctx, tbl, dfs)
	if err != nil {
		return nil, err
	}
	j.param("snapshotId", strconv.FormatInt(snap.SnapshotID, 10))
	warnings := out.warnings
	if warnings == nil {
		warnings = []source.Warning{}
	}
	return &Result{SnapshotID: snap.SnapshotID, Rows: rows, DataFiles: len(dfs), BytesWritten: size, LoadID: j.loadID, Warnings: warnings,
		SkippedRows: out.skipped, Skipped: out.sample, Variants: out.variants}, nil
}

// commit adds the data files in one append snapshot (§6.1 steps 8-10).
//
// Retries are ours, not iceberg-go's (its commit.retry.num-retries is 0 for
// loads): a conflict (409), or an unknown outcome (5xx, lost response) that
// turns out not to have landed, reloads the table and commits the same data
// files again with a new manifest and manifest list, up to
// maxCommitAttempts times with jitter. Data files are never rewritten. An
// unknown outcome is first resolved by looking for the load id (§7).
func (j *job) commit(ctx context.Context, tbl *table.Table, dfs []iceberg.DataFile) (*table.Snapshot, error) {
	if j.base != nil {
		// write() was given the table with the evolved schema (add
		// columns); the commit starts from the table as loaded and stages
		// the schema change itself (stageChanges).
		tbl = j.base
	}
	props := j.summaryProps()
	for attempt := 1; ; attempt++ {
		meta := tbl.Metadata()
		if j.precommit != nil {
			if err := j.precommit(meta); err != nil {
				return nil, err
			}
		}
		if meta.FormatVersion() >= 3 {
			// iceberg-go's AddDataFiles wants explicit row ids on v3: number
			// the rows from the table's current next-row-id, again on every
			// attempt, so the ids match the snapshot's first-row-id.
			if err := assignRowIDs(dfs, meta.NextRowID()); err != nil {
				return nil, err
			}
		}
		txn := tbl.NewTransaction()
		if err := j.stageChanges(ctx, txn, tbl, dfs, props); err != nil {
			return nil, err
		}
		committed, err := txn.Commit(ctx)
		if err == nil {
			if s := findLoad(committed.Metadata(), j.loadID); s != nil {
				return s, nil
			}
			if s := committed.CurrentSnapshot(); s != nil {
				return s, nil
			}
			return nil, errors.New("the commit succeeded but the new snapshot is missing")
		}
		conflict := errors.Is(err, table.ErrCommitFailed)
		var ue *upstreamError
		switch {
		case errors.Is(err, table.ErrTransactionUnusable):
			return nil, j.conflict(ctx, err)
		case conflict:
		case errors.Is(err, table.ErrCommitRejected) || (errors.As(err, &ue) && ue.Status < 500):
			return nil, err
		}

		// Reload. For an unknown outcome, look for our snapshot first:
		// AIStor also answers a generic 500 when it rejects a commit as
		// invalid, so a 500 alone proves nothing.
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		data, lerr := j.cat.loadRaw(cctx)
		cancel()
		var nf *upstreamError
		if j.create && errors.As(lerr, &nf) && nf.Status == http.StatusNotFound {
			// The staged table was not finalized: nothing was committed,
			// so the same commit may be sent again.
			if ctx.Err() != nil || attempt >= maxCommitAttempts {
				return nil, err
			}
			if werr := commitWait(ctx, attempt); werr != nil {
				return nil, werr
			}
			continue
		}
		var cur table.Metadata
		if lerr == nil {
			cur, _, lerr = parseMetadata(data, true)
		}
		if lerr != nil {
			if !conflict {
				j.unknown = true
			}
			return nil, err
		}
		if s := findLoad(cur, j.loadID); s != nil {
			return s, nil
		}
		if j.create {
			return nil, newErr(http.StatusConflict, "AlreadyExists", "a table named %q was created while the file was loading; nothing was loaded", j.t.params.Name)
		}
		if cur.CurrentSchema().ID != *j.cat.schemaID || cur.DefaultPartitionSpec() != *j.cat.specID {
			return nil, newErr(http.StatusConflict, "SchemaChanged", "the table's schema or partitioning changed during the load; nothing was loaded, load again")
		}
		if ctx.Err() != nil || attempt >= maxCommitAttempts {
			if conflict {
				return nil, &loadError{status: http.StatusConflict, typ: "CommitConflict", msg: "the table kept changing while the load was committing; nothing was loaded, load again (" + cleanMsg(err) + ")"}
			}
			return nil, err
		}
		if tbl, err = j.cat.toTable(data); err != nil {
			return nil, err
		}
		if err := commitWait(ctx, attempt); err != nil {
			return nil, err
		}
	}
}

// commitWait waits before another commit attempt (jitter).
func commitWait(ctx context.Context, attempt int) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(time.Duration(50+rand.IntN(200)*attempt) * time.Millisecond):
		return nil
	}
}

// assignRowIDs sets explicit v3 first_row_ids on the data files, numbering
// their rows from next. iceberg-go v0.8.0 offers no setter on a built
// DataFile, so this sets the exported field of its data file type by
// reflection; TestAppendV3RowLineage and TestConflictRetry guard it.
func assignRowIDs(dfs []iceberg.DataFile, next int64) error {
	for _, df := range dfs {
		v := reflect.ValueOf(df)
		if v.Kind() != reflect.Pointer || v.Elem().Kind() != reflect.Struct {
			return fmt.Errorf("cannot assign row ids to data file type %T", df)
		}
		f := v.Elem().FieldByName("FirstRowIDField")
		if !f.IsValid() || !f.CanSet() || f.Type() != reflect.TypeFor[*int64]() {
			return fmt.Errorf("cannot assign row ids to data file type %T", df)
		}
		id := next
		f.Set(reflect.ValueOf(&id))
		if got := df.FirstRowID(); got == nil || *got != id {
			return fmt.Errorf("cannot assign row ids to data file type %T", df)
		}
		next += df.Count()
	}
	return nil
}

// conflict explains a commit that lost to concurrent changes.
func (j *job) conflict(ctx context.Context, err error) error {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if data, lerr := j.cat.loadRaw(cctx); lerr == nil {
		if meta, _, perr := parseMetadata(data, false); perr == nil &&
			(meta.CurrentSchema().ID != *j.cat.schemaID || meta.DefaultPartitionSpec() != *j.cat.specID) {
			return newErr(http.StatusConflict, "SchemaChanged", "the table's schema or partitioning changed during the load; nothing was loaded, load again")
		}
	}
	return &loadError{status: http.StatusConflict, typ: "CommitConflict", msg: "the table kept changing while the load was committing; nothing was loaded, load again (" + cleanMsg(err) + ")"}
}
