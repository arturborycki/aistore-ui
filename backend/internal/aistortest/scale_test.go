package aistortest

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/arturborycki/aistore-ui/backend/internal/inspect"
)

func TestSeedScale(t *testing.T) {
	c := NewCatalog()
	objs := NewObjectStore()
	if err := c.SeedScale(objs, "big", []string{"bulk"}, Scale{Tables: 1200, Views: 30, Files: 3000, Columns: 500}); err != nil {
		t.Fatal(err)
	}

	// Token-paged listing walks every table in name order.
	var names []string
	token := ""
	for pages := 0; ; pages++ {
		rec := httptest.NewRecorder()
		c.Handle(rec, httptest.NewRequest(http.MethodGet, "/_iceberg/v1/big/namespaces/bulk/tables?pageSize=500&pageToken="+token, nil))
		var resp struct {
			Identifiers []struct{ Name string } `json:"identifiers"`
			Next        string                  `json:"next-page-token"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err, rec.Body.String())
		}
		for _, id := range resp.Identifiers {
			names = append(names, id.Name)
		}
		if token = resp.Next; token == "" {
			if pages != 2 {
				t.Fatalf("pages = %d, want 3", pages+1)
			}
			break
		}
	}
	if len(names) != 1202 || names[0] != "bulk_files" || names[1] != "t00000" || names[1201] != "wide_columns" {
		t.Fatalf("got %d tables: %v … %v", len(names), names[:2], names[len(names)-1])
	}

	// Views are token-paged too.
	rec := httptest.NewRecorder()
	c.Handle(rec, httptest.NewRequest(http.MethodGet, "/_iceberg/v1/big/namespaces/bulk/views?pageSize=20&pageToken=20", nil))
	var views struct {
		Identifiers []struct{ Name string } `json:"identifiers"`
		Next        string                  `json:"next-page-token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &views); err != nil {
		t.Fatal(err)
	}
	if len(views.Identifiers) != 10 || views.Identifiers[0].Name != "v00020" || views.Next != "" {
		t.Fatalf("second page of views: %+v", views)
	}

	tbl := c.warehouses["big"].namespaces["bulk"].tbl["bulk_files"]
	raw, _ := json.Marshal(map[string]any{"metadata": tbl.metadata})
	fetch := func(_ context.Context, bucket, key string) ([]byte, error) {
		b, ok := objs.Object(bucket, key)
		if !ok {
			return nil, fmt.Errorf("no object %s/%s", bucket, key)
		}
		return b, nil
	}
	lim := inspect.DefaultLimits
	lim.MaxFiles = 10_000
	res, err := inspect.Inspect(context.Background(), raw, "", fetch, lim)
	if err != nil {
		t.Fatal(err)
	}
	if res.Summary.DataFiles < 3000 || len(res.Partitions) < 1500 || res.FilesTruncated {
		t.Fatalf("data files %d, partitions %d, truncated %v", res.Summary.DataFiles, len(res.Partitions), res.FilesTruncated)
	}

	wide := c.warehouses["big"].namespaces["bulk"].tbl["wide_columns"]
	raw, _ = json.Marshal(map[string]any{"metadata": wide.metadata})
	if res, err = inspect.Inspect(context.Background(), raw, "", fetch, inspect.DefaultLimits); err != nil {
		t.Fatal(err)
	}
	if len(res.Columns) < 500 {
		t.Fatalf("wide table: %d columns with statistics", len(res.Columns))
	}

	c.DropWarehouse("big")
	if _, ok := c.warehouses["big"]; ok {
		t.Fatal("warehouse not dropped")
	}
}
