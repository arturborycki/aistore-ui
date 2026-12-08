package load

// The table preview the UI server reads itself (catalog.Deps.LocalRead):
// used when AIStor's own preview must not be asked (geometry and geography
// columns stop the AIStor server) or cannot read the table (a 500 from its
// reader). The rows are read with iceberg-go and the caller's credentials,
// exactly as a load reads the table, so nothing is readable here that the
// caller could not read from AIStor directly. The response has the shape of
// AIStor's (docs/DESIGN.md, PreviewTable), with values in the same JSON
// forms (decimals, dates, times and timestamps as text, maps as key/value
// lists), plus the source and the reason.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/extensions"
	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/table"
	"github.com/go-chi/chi/v5"
	"github.com/twpayne/go-geom/encoding/wkb"
	"github.com/twpayne/go-geom/encoding/wkbcommon"
	"github.com/twpayne/go-geom/encoding/wkt"

	"github.com/arturborycki/aistore-ui/backend/internal/aistor"
	"github.com/arturborycki/aistore-ui/backend/internal/apierr"
	"github.com/arturborycki/aistore-ui/backend/internal/catalog"
	"github.com/arturborycki/aistore-ui/backend/internal/load/source"
)

// PreviewSourceUI marks a preview the UI server read (TablePreview.Source).
const PreviewSourceUI = "ui-server"

const (
	// previewDefaultRows is AIStor's default when no limit is given.
	previewDefaultRows = 100
	// previewTimeout bounds one local preview: planning, manifests and the
	// first data files.
	previewTimeout = 2 * time.Minute
	// previewMaxCell bounds one text cell (long strings, WKT, base64): the
	// rest is cut and marked with "…".
	previewMaxCell = 64 << 10
	// previewMaxItems bounds the elements shown of one list or map cell.
	previewMaxItems = 1000
	// previewMaxBytes bounds the rows of one response; later rows are left
	// out and the response says so (Truncated).
	previewMaxBytes = 16 << 20
)

// TablePreview is a PreviewTable response read by the UI server.
type TablePreview struct {
	Schema   []PreviewColumn `json:"schema"`
	Rows     [][]any         `json:"rows"`
	RowCount int             `json:"row_count"`
	// Source is PreviewSourceUI; AIStor's own responses have none.
	Source string `json:"source"`
	// Reason says that the UI server read the rows, why AIStor's preview
	// was not used, and how values differ from the stored ones.
	Reason string `json:"reason"`
	// Truncated is set when rows were left out to keep the response small.
	Truncated bool `json:"truncated,omitempty"`
}

// PreviewColumn is one column of a preview: its name and Iceberg type.
type PreviewColumn struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// TablePreview answers a PreviewTable request from the table's data files
// (catalog.Deps.LocalRead).
func (h *Handler) TablePreview(w http.ResponseWriter, r *http.Request, p *catalog.Params, q url.Values, reason string) {
	cluster := chi.URLParam(r, "cluster")
	client, ok := h.Deps.Clients[cluster]
	if !ok {
		apierr.Write(w, http.StatusNotFound, "NoSuchCluster", "unknown cluster")
		return
	}
	limit := previewDefaultRows
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			apierr.Write(w, http.StatusBadRequest, "ValidationError", "invalid limit")
			return
		}
		limit = n
	}
	// The server's WriteTimeout started with the request (and the guard's
	// or AIStor's time); give the local read its own budget.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(previewTimeout + 30*time.Second))
	if !h.previewSlot(r.Context()) {
		apierr.Write(w, http.StatusServiceUnavailable, "PreviewBusy", "The UI server is busy reading other previews. Try again in a moment.")
		return
	}
	defer h.previewDone()
	ctx, cancel := context.WithTimeout(r.Context(), previewTimeout)
	defer cancel()
	t := &target{cluster: cluster, client: client, params: p}
	o := newObjectIO(client, h.sender(r, cluster), h.requestID(r), 0)
	k := h.catalogFor(r, t, o, false)
	var tbl *table.Table
	data, err := k.loadRaw(ctx)
	if err == nil {
		if data, err = withNameMapping(data); err == nil {
			tbl, err = k.toTable(data)
		}
	}
	if err == nil {
		var out *TablePreview
		if out, err = readPreview(ctx, tbl, limit); err == nil {
			out.Reason = previewNote(reason, tbl.Schema())
			w.Header().Set("X-Preview-Source", PreviewSourceUI)
			writeJSON(w, out)
			return
		}
	}
	h.Log.Warn("local table preview failed", "requestId", h.requestID(r), "table", p.Name, "err", err)
	le := previewErr(err)
	if le.typ == "PreviewFailed" || le.typ == "PreviewUnsupported" {
		// Both readers failed: say why AIStor's was not used, and why the
		// UI server's failed (also as details, for the Preview tab).
		le.details = PreviewFailure{NotUsed: reason, ReadFailed: le.msg}
		le.msg = "AIStor's preview was not used (" + reason + "). The UI server's own read failed: " + le.msg
	}
	le.write(w)
}

// PreviewFailure details a preview neither reader could do.
type PreviewFailure struct {
	// NotUsed says why AIStor's preview was not used.
	NotUsed string `json:"notUsed"`
	// ReadFailed says why the UI server's own read failed.
	ReadFailed string `json:"readFailed"`
}

// previewNote is the note shown with rows the UI server read: that it read
// them, why AIStor's preview was not used, and the forms values are shown
// in when the table has geospatial or variant columns.
func previewNote(why string, sch *iceberg.Schema) string {
	note := "Read by this UI's server, not by AIStor: " + why + "."
	var geo, vari bool
	for _, f := range sch.Fields() {
		walkTypes(f.Type, func(t iceberg.Type) {
			switch t.(type) {
			case iceberg.GeometryType, iceberg.GeographyType:
				geo = true
			case iceberg.VariantType:
				vari = true
			}
		})
	}
	switch {
	case geo && vari:
		note += " Geometry and geography are shown as WKT, variant values as JSON."
	case geo:
		note += " Geometry and geography are shown as WKT."
	case vari:
		note += " Variant values are shown as JSON."
	}
	return note
}

// walkTypes calls fn for t and every type nested in it.
func walkTypes(t iceberg.Type, fn func(iceberg.Type)) {
	fn(t)
	switch tt := t.(type) {
	case *iceberg.StructType:
		for _, f := range tt.FieldList {
			walkTypes(f.Type, fn)
		}
	case *iceberg.ListType:
		walkTypes(tt.Element, fn)
	case *iceberg.MapType:
		walkTypes(tt.KeyType, fn)
		walkTypes(tt.ValueType, fn)
	}
}

// previewSlots bounds the local previews read at once (each plans the scan
// and decodes row groups in memory); a request waits up to previewWait.
var (
	previewSlots = make(chan struct{}, 4)
	previewWait  = 10 * time.Second
)

func (h *Handler) previewSlot(ctx context.Context) bool {
	t := time.NewTimer(previewWait)
	defer t.Stop()
	select {
	case previewSlots <- struct{}{}:
		return true
	case <-ctx.Done():
	case <-t.C:
	}
	return false
}

func (h *Handler) previewDone() { <-previewSlots }

// withNameMapping gives a LoadTable response without a name mapping
// (schema.name-mapping.default) the one derived from the current schema, so
// data files written without Iceberg field ids (some engines' CTAS, files
// added by other tools) are read by column name, as DuckDB reads them,
// instead of failing. Files with field ids are read by id either way.
func withNameMapping(data []byte) ([]byte, error) {
	meta, _, err := parseMetadata(data, false)
	if err != nil {
		return nil, err
	}
	if _, ok := meta.Properties()[catalog.NameMappingProperty]; ok {
		return data, nil
	}
	nm, err := json.Marshal(meta.CurrentSchema().NameMapping())
	if err != nil {
		return nil, err
	}
	var resp map[string]json.RawMessage
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, err
	}
	var md map[string]json.RawMessage
	if err := json.Unmarshal(resp["metadata"], &md); err != nil {
		return nil, err
	}
	props := map[string]string{}
	if raw, ok := md["properties"]; ok && string(raw) != "null" {
		if err := json.Unmarshal(raw, &props); err != nil {
			return nil, err
		}
	}
	props[catalog.NameMappingProperty] = string(nm)
	md["properties"], _ = json.Marshal(props)
	resp["metadata"], _ = json.Marshal(md)
	return json.Marshal(resp)
}

// previewErr maps a failed local preview to the error the user sees: the
// load's mapping for AIStor refusals and transport failures, else a
// preview failure (never a load's wording).
func previewErr(err error) *loadError {
	var ue *upstreamError
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return newErr(http.StatusGatewayTimeout, "PreviewTimeout", "Reading the preview took longer than %d minutes. Try 100 rows, or query the table with an engine.", int(previewTimeout/time.Minute))
	case errors.Is(err, context.Canceled):
		return newErr(499, "ClientClosedRequest", "the preview was cancelled")
	case errors.Is(err, errOutsideTable):
		return newErr(http.StatusUnprocessableEntity, "PreviewUnsupported", "the table has files outside its location, which the UI server does not read: %s", cleanMsg(err))
	case errors.Is(err, errors.ErrUnsupported):
		return newErr(http.StatusUnprocessableEntity, "PreviewUnsupported", "the UI server cannot read this table: %s", cleanMsg(err))
	case errors.As(err, &ue), errors.Is(err, catalog.ErrReauthenticate), errors.Is(err, catalog.ErrCredentialsExpired), errors.Is(err, catalog.ErrClusterUnavailable):
		return classify(err)
	}
	var se *aistor.STSError
	if errors.As(err, &se) {
		return classify(err)
	}
	return newErr(http.StatusBadGateway, "PreviewFailed", "%s", cleanMsg(err))
}

// readPreview reads the first limit rows of the table's current snapshot.
func readPreview(ctx context.Context, tbl *table.Table, limit int) (*TablePreview, error) {
	sch := tbl.Schema()
	out := &TablePreview{Rows: [][]any{}, Source: PreviewSourceUI}
	for _, f := range sch.Fields() {
		out.Schema = append(out.Schema, PreviewColumn{Name: f.Name, Type: f.Type.String()})
	}
	if tbl.CurrentSnapshot() == nil {
		return out, nil
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	_, recs, err := tbl.Scan(table.WithLimit(int64(limit))).ToArrowRecords(ctx)
	if err != nil {
		return nil, err
	}
	size := 0
	for rec, err := range recs {
		if err != nil {
			return nil, err
		}
		done, err := appendRows(out, rec, sch, limit, &size)
		rec.Release()
		if err != nil {
			return nil, err
		}
		if done {
			break
		}
	}
	out.RowCount = len(out.Rows)
	return out, nil
}

// appendRows adds the rows of rec to out until limit rows or the response
// size bound; done reports that no more rows are wanted.
func appendRows(out *TablePreview, rec arrow.RecordBatch, sch *iceberg.Schema, limit int, size *int) (done bool, err error) {
	types := make([]iceberg.Type, rec.NumCols())
	for c := range types {
		f, ok := sch.FindFieldByName(rec.Schema().Field(c).Name)
		if !ok {
			return false, fmt.Errorf("the scan returned column %q, which the table schema does not have", rec.Schema().Field(c).Name)
		}
		types[c] = f.Type
	}
	for i := 0; i < int(rec.NumRows()); i++ {
		if len(out.Rows) >= limit {
			return true, nil
		}
		row := make([]any, rec.NumCols())
		for c := range row {
			if row[c], err = previewValue(rec.Column(c), i, types[c]); err != nil {
				return false, fmt.Errorf("column %q, row %d: %w", rec.Schema().Field(c).Name, len(out.Rows)+1, err)
			}
		}
		b, err := json.Marshal(row)
		if err != nil {
			return false, err
		}
		if *size += len(b); *size > previewMaxBytes && len(out.Rows) > 0 {
			out.Truncated = true
			return true, nil
		}
		out.Rows = append(out.Rows, row)
	}
	return len(out.Rows) >= limit, nil
}

// orderedObject is a struct value: its fields in schema order (a Go map
// would sort them).
type orderedObject struct {
	keys []string
	vals []any
}

func (o orderedObject) MarshalJSON() ([]byte, error) {
	b := []byte{'{'}
	for i, k := range o.keys {
		if i > 0 {
			b = append(b, ',')
		}
		kb, _ := json.Marshal(k)
		vb, err := json.Marshal(o.vals[i])
		if err != nil {
			return nil, err
		}
		b = append(append(append(b, kb...), ':'), vb...)
	}
	return append(b, '}'), nil
}

// previewValue converts value i of arr (whose Iceberg type is t) to the JSON
// form AIStor's preview uses.
func previewValue(arr arrow.Array, i int, t iceberg.Type) (any, error) {
	if arr.IsNull(i) {
		return nil, nil
	}
	switch tt := t.(type) {
	case iceberg.GeometryType, iceberg.GeographyType:
		return geoText(storageBytes(arr, i)), nil
	case iceberg.VariantType:
		va, ok := arr.(*extensions.VariantArray)
		if !ok {
			return nil, fmt.Errorf("variant column read as %s", arr.DataType())
		}
		v, err := va.Value(i)
		if err != nil {
			return nil, err
		}
		b, err := source.VariantJSON(v)
		if err != nil {
			return nil, err
		}
		if len(b) > previewMaxCell {
			return cut(string(b)), nil // too large to show whole: its JSON text, cut
		}
		return json.RawMessage(b), nil
	case iceberg.UUIDType:
		if b := storageBytes(arr, i); len(b) == 16 {
			return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
		}
		return arr.ValueStr(i), nil
	case *iceberg.StructType:
		s, ok := arr.(*array.Struct)
		if !ok {
			return nil, fmt.Errorf("struct column read as %s", arr.DataType())
		}
		o := orderedObject{}
		for k, f := range tt.FieldList {
			col := structField(s, f.Name, k)
			if col == nil {
				continue
			}
			v, err := previewValue(col, i, f.Type)
			if err != nil {
				return nil, err
			}
			o.keys, o.vals = append(o.keys, f.Name), append(o.vals, v)
		}
		return o, nil
	case *iceberg.ListType:
		l, ok := arr.(array.ListLike)
		if !ok {
			return nil, fmt.Errorf("list column read as %s", arr.DataType())
		}
		start, end := l.ValueOffsets(i)
		vals := l.ListValues()
		out := make([]any, 0, min(end-start, previewMaxItems+1))
		for j := start; j < end; j++ {
			if len(out) == previewMaxItems {
				out = append(out, fmt.Sprintf("… %d more", end-j))
				break
			}
			v, err := previewValue(vals, int(j), tt.Element)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, nil
	case *iceberg.MapType:
		m, ok := arr.(*array.Map)
		if !ok {
			return nil, fmt.Errorf("map column read as %s", arr.DataType())
		}
		start, end := m.ValueOffsets(i)
		out := make([]any, 0, min(end-start, previewMaxItems+1))
		for j := start; j < end; j++ {
			if len(out) == previewMaxItems {
				out = append(out, fmt.Sprintf("… %d more", end-j))
				break
			}
			k, err := previewValue(m.Keys(), int(j), tt.KeyType)
			if err != nil {
				return nil, err
			}
			v, err := previewValue(m.Items(), int(j), tt.ValueType)
			if err != nil {
				return nil, err
			}
			out = append(out, orderedObject{keys: []string{"key", "value"}, vals: []any{k, v}})
		}
		return out, nil
	}
	return primitiveValue(arr, i)
}

// structField finds a struct's child by name (k, its position in the
// schema, first).
func structField(s *array.Struct, name string, k int) arrow.Array {
	st := s.DataType().(*arrow.StructType)
	if k < st.NumFields() && st.Field(k).Name == name {
		return s.Field(k)
	}
	if idx, ok := st.FieldIdx(name); ok {
		return s.Field(idx)
	}
	return nil
}

// primitiveValue converts a primitive value.
func primitiveValue(arr arrow.Array, i int) (any, error) {
	if ext, ok := arr.(array.ExtensionArray); ok {
		arr = ext.Storage()
	}
	switch a := arr.(type) {
	case *array.Boolean:
		return a.Value(i), nil
	case *array.Int8:
		return a.Value(i), nil
	case *array.Int16:
		return a.Value(i), nil
	case *array.Int32:
		return a.Value(i), nil
	case *array.Int64:
		return a.Value(i), nil
	case *array.Float32:
		// Shortest float32 text (0.1, not 0.10000000149011612).
		f := a.Value(i)
		if v := floatValue(float64(f)); v != float64(f) {
			return v, nil
		}
		return json.Number(strconv.FormatFloat(float64(f), 'g', -1, 32)), nil
	case *array.Float64:
		return floatValue(a.Value(i)), nil
	case *array.String:
		return cut(a.Value(i)), nil
	case *array.LargeString:
		return cut(a.Value(i)), nil
	case *array.StringView:
		return cut(a.Value(i)), nil
	case *array.BinaryView:
		return cut(base64.StdEncoding.EncodeToString(a.Value(i))), nil
	case *array.Binary:
		return cut(base64.StdEncoding.EncodeToString(a.Value(i))), nil
	case *array.LargeBinary:
		return cut(base64.StdEncoding.EncodeToString(a.Value(i))), nil
	case *array.FixedSizeBinary:
		return cut(base64.StdEncoding.EncodeToString(a.Value(i))), nil
	case *array.Decimal128:
		return a.Value(i).ToString(a.DataType().(*arrow.Decimal128Type).Scale), nil
	case *array.Date32:
		return a.Value(i).FormattedString(), nil
	case *array.Time64:
		unit := a.DataType().(*arrow.Time64Type).Unit
		return trimFraction(a.Value(i).ToTime(unit).Format("15:04:05.000000000")), nil
	case *array.Timestamp:
		tt := a.DataType().(*arrow.TimestampType)
		ts := a.Value(i).ToTime(tt.Unit)
		if tt.TimeZone == "" {
			return ts.Format("2006-01-02T15:04:05.999999999"), nil
		}
		return ts.UTC().Format(time.RFC3339Nano), nil
	}
	return arr.ValueStr(i), nil
}

// floatValue keeps NaN and the infinities, which JSON has no numbers for,
// as text.
func floatValue(f float64) any {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	}
	return f
}

// trimFraction drops trailing zeros of a time's fraction ("12:34:56.789").
func trimFraction(s string) string {
	if i := strings.IndexByte(s, '.'); i >= 0 {
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	}
	return s
}

// cut bounds one text cell.
func cut(s string) string {
	if len(s) <= previewMaxCell {
		return s
	}
	n := previewMaxCell
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

// storageBytes returns value i of a binary-backed column (geometry WKB,
// UUID bytes), unwrapping an extension type.
func storageBytes(arr arrow.Array, i int) []byte {
	if ext, ok := arr.(array.ExtensionArray); ok {
		arr = ext.Storage()
	}
	switch a := arr.(type) {
	case *array.Binary:
		return a.Value(i)
	case *array.LargeBinary:
		return a.Value(i)
	case *array.FixedSizeBinary:
		return a.Value(i)
	case *array.BinaryView:
		return a.Value(i)
	}
	return nil
}

// geoText shows a geometry or geography (WKB) as WKT, or as hex WKB when it
// cannot be decoded.
func geoText(b []byte) string {
	g, err := wkb.Unmarshal(b, wkbcommon.WKBOptionEmptyPointHandling(wkbcommon.EmptyPointHandlingNaN))
	if err == nil {
		if s, err := wkt.Marshal(g); err == nil {
			return cut(s)
		}
	}
	return cut(fmt.Sprintf("WKB %X", b))
}
