package catalog

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/arturborycki/aistore-ui/backend/internal/aistor"
)

// AIStor's table preview (GET …/tables/{table}/preview) stops the AIStor
// server process when the table has a geometry column: the connection is
// closed without a response and the server restarts (seen on the lab cluster,
// 2026-12-07; variant and timestamp_ns columns preview fine). Geography takes
// the same path and is kept away from it as well. Until AIStor fixes it, the
// BFF reads the table's current schema first and never forwards such a
// preview: the UI server reads the rows itself (Deps.LocalRead, the load
// package), or refuses when it has no local reader.
//
// Variant columns preview without harm, but AIStor shows parts of shredded
// variant values wrongly (an empty array in a shredded field comes back as
// null; seen on the lab cluster 2026-12-08 with files the loader shreds).
// Tables with variant columns are read locally too; without a local reader
// they still go to AIStor.
//
// AIStor's preview also fails on tables it can read only partly (a 500 "read
// batch: not implemented", e.g. merge-on-read delete files, or files whose
// manifest names the format "parquet" in lower case); those previews fall
// back to the local reader too (previewFallback).

// previewUnsupportedTypes are type-name prefixes AIStor's preview cannot
// read; previewInexactTypes those it reads, but not always exactly.
var (
	previewUnsupportedTypes = []string{"geometry", "geography"}
	previewInexactTypes     = []string{"variant"}
)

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
	// When the schema cannot be checked, AIStor must not be asked (the
	// table may have a geometry column): the local reader answers, or the
	// preview is refused.
	unchecked := func(why string) error {
		return &LocalRead{
			Reason:  "The UI server read these rows because it could not check the table's columns before asking AIStor (" + why + ").",
			Refusal: &GuardError{Status: http.StatusBadGateway, Code: "UpstreamError", Msg: "the table metadata could not be read (" + why + ")"},
		}
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxGuardMetadata)).Decode(&lt); err != nil {
		return unchecked("the metadata is unreadable or larger than 64 MiB")
	}
	found := false
	for _, raw := range lt.Metadata.Schemas {
		var s struct {
			ID     int             `json:"schema-id"`
			Fields json.RawMessage `json:"fields"`
		}
		if json.Unmarshal(raw, &s) != nil || s.ID != lt.Metadata.CurrentSchemaID {
			continue
		}
		var fields []json.RawMessage
		if json.Unmarshal(s.Fields, &fields) != nil {
			return unchecked("the current schema has no readable fields")
		}
		found = true
		if col, typ := unsupportedPreviewColumn(s.Fields, "", previewUnsupportedTypes); col != "" {
			return &LocalRead{
				Reason: fmt.Sprintf("AIStor's preview cannot read %s columns (column %q), so the UI server read these rows from the table's data files.", typ, col),
				Refusal: &GuardError{Status: http.StatusUnprocessableEntity, Code: "PreviewUnsupported",
					Msg: fmt.Sprintf("AIStor cannot preview tables with %s columns (column %q): its preview stops the AIStor server. Read the table with a query engine instead.", typ, col)},
			}
		}
		if col, typ := unsupportedPreviewColumn(s.Fields, "", previewInexactTypes); col != "" {
			return &LocalRead{Reason: fmt.Sprintf("AIStor's preview does not always show %s values exactly (column %q), so the UI server read these rows from the table's data files.", typ, col)}
		}
	}
	if !found {
		return unchecked("the current schema is not in the metadata")
	}
	return nil
}

// unsupportedPreviewColumn walks Iceberg schema fields (struct fields, list
// elements, map keys and values) and returns the first column whose type
// AIStor's preview cannot read, with its type name.
func unsupportedPreviewColumn(fields json.RawMessage, prefix string, types []string) (string, string) {
	var fs []struct {
		Name string          `json:"name"`
		Type json.RawMessage `json:"type"`
	}
	if json.Unmarshal(fields, &fs) != nil {
		return "", ""
	}
	for _, f := range fs {
		if col, typ := unsupportedPreviewType(f.Type, prefix+f.Name, types); col != "" {
			return col, typ
		}
	}
	return "", ""
}

func unsupportedPreviewType(t json.RawMessage, path string, types []string) (string, string) {
	var name string
	if json.Unmarshal(t, &name) == nil {
		for _, u := range types {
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
		return unsupportedPreviewColumn(nested.Fields, path+".", types)
	case "list":
		return unsupportedPreviewType(nested.Element, path+".element", types)
	case "map":
		if col, typ := unsupportedPreviewType(nested.Key, path+".key", types); col != "" {
			return col, typ
		}
		return unsupportedPreviewType(nested.Value, path+".value", types)
	}
	return "", ""
}

// previewReaderLimit matches AIStor's preview errors for tables its reader
// cannot read (it answers 500 with the reader's cause).
var previewReaderLimit = regexp.MustCompile(`(?i)not implemented|read batch|scan table`)

// previewFallback hands a preview AIStor could not read to the local reader.
func previewFallback(status int, msg string) string {
	if status < 500 || !previewReaderLimit.MatchString(msg) {
		return ""
	}
	// "We encountered an internal error, please try again.: cause(read
	// batch: ...)": the cause is the useful part.
	if i := strings.Index(msg, "cause("); i >= 0 {
		msg = msg[i+len("cause("):]
		if j := strings.LastIndexByte(msg, ')'); j >= 0 {
			msg = msg[:j] // drop the closing parenthesis and anything after it
		}
	}
	return "AIStor's preview could not read this table (" + strings.TrimSpace(msg) + "), so the UI server read these rows from the table's data files."
}
