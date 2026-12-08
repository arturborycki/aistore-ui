package catalog

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/arturborycki/aistore-ui/backend/internal/aistor"
)

// The guard hands a geo table to the local reader, with the refusal a server
// without one answers.
func TestGuardPreviewHandsGeoToLocalRead(t *testing.T) {
	meta := func(fields string) func(*aistor.Request) (*http.Response, error) {
		return func(*aistor.Request) (*http.Response, error) {
			body := `{"metadata":{"current-schema-id":1,"schemas":[` +
				`{"schema-id":0,"fields":[{"id":1,"name":"old","type":"geometry","required":false}]},` +
				`{"schema-id":1,"fields":[` + fields + `]}]}}`
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
		}
	}
	p := &Params{Warehouse: "w", Namespace: []string{"n"}, Name: "t"}
	// Only the current schema counts.
	if err := guardPreview(p, meta(`{"id":2,"name":"s","type":"string","required":false}`)); err != nil {
		t.Fatalf("plain table: %v", err)
	}
	// Variant is read locally, but AIStor may answer it (no refusal).
	var lv *LocalRead
	if err := guardPreview(p, meta(`{"id":2,"name":"v","type":{"type":"list","element-id":3,"element":"variant","element-required":false},"required":false}`)); !errors.As(err, &lv) || lv.Refusal != nil || !strings.Contains(lv.Reason, `variant values exactly (column "v.element")`) {
		t.Fatalf("variant table: %v", err)
	}
	// Geometry wins over variant in the same schema.
	var lg *LocalRead
	if err := guardPreview(p, meta(`{"id":2,"name":"v","type":"variant","required":false},{"id":3,"name":"g","type":"geometry","required":false}`)); !errors.As(err, &lg) || lg.Refusal == nil {
		t.Fatalf("variant+geo table: %v", err)
	}
	err := guardPreview(p, meta(`{"id":2,"name":"m","type":{"type":"map","key-id":3,"key":"string","value-id":4,"value":"geography(srid:4326, karney)","value-required":false},"required":false}`))
	var lr *LocalRead
	if !errors.As(err, &lr) || !strings.Contains(lr.Reason, `geography columns (column "m.value")`) {
		t.Fatalf("geo table: %v", err)
	}
	if lr.Refusal == nil || lr.Refusal.Status != http.StatusUnprocessableEntity || lr.Refusal.Code != "PreviewUnsupported" {
		t.Fatalf("refusal: %+v", lr.Refusal)
	}
}

func TestPreviewFallback(t *testing.T) {
	for _, c := range []struct {
		status int
		msg    string
		want   string
	}{
		{500, "We encountered an internal error, please try again.: cause(read batch: not implemented: only parquet format is implemented, got parquet)", "could not read this table (read batch: not implemented: only parquet format is implemented, got parquet), so"},
		{500, "scan table: delete files", "could not read this table (scan table: delete files)"},
		{500, "x: cause(read batch: not implemented) request-id=abc", "could not read this table (read batch: not implemented), so"},
		{500, "disk full", ""},
		{403, "not implemented", ""},
		{404, "no such table", ""},
	} {
		got := previewFallback(c.status, c.msg)
		if c.want == "" && got != "" || c.want != "" && !strings.Contains(got, c.want) {
			t.Errorf("previewFallback(%d, %q) = %q, want %q", c.status, c.msg, got, c.want)
		}
	}
}

// When the schema cannot be checked, the preview never goes to AIStor.
func TestGuardPreviewUncheckedSchema(t *testing.T) {
	p := &Params{Warehouse: "w", Namespace: []string{"n"}, Name: "t"}
	for name, body := range map[string]string{
		"no current schema": `{"metadata":{"current-schema-id":3,"schemas":[{"schema-id":0,"fields":[]}]}}`,
		"bad fields":        `{"metadata":{"current-schema-id":0,"schemas":[{"schema-id":0,"fields":{"x":1}}]}}`,
		"not JSON":          `{"metadata":`,
	} {
		err := guardPreview(p, func(*aistor.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		var lr *LocalRead
		if !errors.As(err, &lr) || lr.Refusal == nil || lr.Refusal.Status != http.StatusBadGateway {
			t.Errorf("%s: %v", name, err)
		}
	}
}
