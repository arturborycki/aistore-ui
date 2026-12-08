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
	if err := guardPreview(p, meta(`{"id":2,"name":"v","type":"variant","required":false}`)); err != nil {
		t.Fatalf("plain table: %v", err)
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
