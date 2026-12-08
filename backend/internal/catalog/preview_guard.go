package catalog

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/arturborycki/aistore-ui/backend/internal/aistor"
)

// AIStor's table preview (GET …/tables/{table}/preview) stops the AIStor
// server process when the table has a geometry column: the connection is
// closed without a response and the server restarts (seen on the lab cluster,
// 2026-12-07; variant and timestamp_ns columns preview fine). Geography takes
// the same path and is refused as well. Until AIStor fixes it, the BFF reads
// the table's current schema first and refuses to forward such a preview.

// previewUnsupportedTypes are type-name prefixes AIStor's preview cannot read.
var previewUnsupportedTypes = []string{"geometry", "geography"}

// maxGuardMetadata bounds the table metadata read by the preview guard.
const maxGuardMetadata = 64 << 20

// upstreamStatusError carries an upstream error response for the client.
type upstreamStatusError struct {
	status  int
	payload []byte
	msg     string
}

func (e *upstreamStatusError) Error() string { return e.msg }

// guardPreview refuses a preview of a table whose current schema has a
// column AIStor's preview cannot read.
func guardPreview(p *Params, do func(*aistor.Request) (*http.Response, error)) error {
	resp, err := do(&aistor.Request{Method: http.MethodGet, Segments: seg(wh(p), "namespaces", ns(p), "tables", p.Name), Query: url.Values{"snapshots": {"refs"}}})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		status, payload, msg := normalizeUpstreamError(resp)
		return &upstreamStatusError{status: status, payload: payload, msg: msg}
	}
	var lt struct {
		Metadata struct {
			CurrentSchemaID int               `json:"current-schema-id"`
			Schemas         []json.RawMessage `json:"schemas"`
		} `json:"metadata"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxGuardMetadata)).Decode(&lt); err != nil {
		return &GuardError{Status: http.StatusBadGateway, Code: "UpstreamError", Msg: "the table metadata could not be read"}
	}
	for _, raw := range lt.Metadata.Schemas {
		var s struct {
			ID     int             `json:"schema-id"`
			Fields json.RawMessage `json:"fields"`
		}
		if json.Unmarshal(raw, &s) != nil || s.ID != lt.Metadata.CurrentSchemaID {
			continue
		}
		if col, typ := unsupportedPreviewColumn(s.Fields, ""); col != "" {
			return &GuardError{Status: http.StatusUnprocessableEntity, Code: "PreviewUnsupported",
				Msg: fmt.Sprintf("AIStor cannot preview tables with %s columns (column %q): its preview stops the AIStor server. Read the table with a query engine instead.", typ, col)}
		}
	}
	return nil
}

// unsupportedPreviewColumn walks Iceberg schema fields (struct fields, list
// elements, map keys and values) and returns the first column whose type
// AIStor's preview cannot read, with its type name.
func unsupportedPreviewColumn(fields json.RawMessage, prefix string) (string, string) {
	var fs []struct {
		Name string          `json:"name"`
		Type json.RawMessage `json:"type"`
	}
	if json.Unmarshal(fields, &fs) != nil {
		return "", ""
	}
	for _, f := range fs {
		if col, typ := unsupportedPreviewType(f.Type, prefix+f.Name); col != "" {
			return col, typ
		}
	}
	return "", ""
}

func unsupportedPreviewType(t json.RawMessage, path string) (string, string) {
	var name string
	if json.Unmarshal(t, &name) == nil {
		for _, u := range previewUnsupportedTypes {
			if strings.HasPrefix(strings.ToLower(strings.TrimSpace(name)), u) {
				return path, u
			}
		}
		return "", ""
	}
	var nested struct {
		Type    string          `json:"type"`
		Fields  json.RawMessage `json:"fields"`
		Element json.RawMessage `json:"element"`
		Key     json.RawMessage `json:"key"`
		Value   json.RawMessage `json:"value"`
	}
	if json.Unmarshal(t, &nested) != nil {
		return "", ""
	}
	switch nested.Type {
	case "struct":
		return unsupportedPreviewColumn(nested.Fields, path+".")
	case "list":
		return unsupportedPreviewType(nested.Element, path+".element")
	case "map":
		if col, typ := unsupportedPreviewType(nested.Key, path+".key"); col != "" {
			return col, typ
		}
		return unsupportedPreviewType(nested.Value, path+".value")
	}
	return "", ""
}
