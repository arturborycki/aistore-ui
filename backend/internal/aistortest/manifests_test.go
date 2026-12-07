package aistortest

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"testing"

	"github.com/arturborycki/aistore-ui/backend/internal/inspect"
)

// The fake's manifests agree with its snapshot summaries: delete files,
// deletion vectors and v3 row lineage, as read by the inspect package.
func TestManifestsMatchSnapshotSummaries(t *testing.T) {
	c := NewCatalog()
	c.Seed("shop", nil, map[string][3]int64{"sales": {8, 400_000, 1 << 30}})
	objs := NewObjectStore()
	if err := c.WriteManifests(objs); err != nil {
		t.Fatal(err)
	}
	fetch := func(_ context.Context, bucket, key string) ([]byte, error) {
		b, ok := objs.Object(bucket, key)
		if !ok {
			return nil, fmt.Errorf("no object %s/%s", bucket, key)
		}
		return b, nil
	}
	var seen struct{ dv, pos, eq, v3 int }
	for _, tbl := range c.warehouses["shop"].namespaces["sales"].tbl {
		raw, _ := json.Marshal(map[string]any{"metadata": tbl.metadata})
		res, err := inspect.Inspect(context.Background(), raw, "", fetch, inspect.DefaultLimits)
		if err != nil {
			t.Fatalf("%s: %v", tbl.name, err)
		}
		var md mdView
		_ = json.Unmarshal(raw[len(`{"metadata":`):len(raw)-1], &md)
		var sum map[string]string
		var first *int64
		for _, s := range md.Snapshots {
			if s.ID.String() == res.SnapshotID {
				sum, first = s.Summary, s.FirstRowID
			}
		}
		n := func(k string) int64 { v, _ := strconv.ParseInt(sum[k], 10, 64); return v }
		s := res.Summary
		if got := int64(s.PositionDeletes + s.EqualityDeletes + s.DeletionVectors); got != n("total-delete-files") {
			t.Errorf("%s: %d delete files in manifests, summary says %d", tbl.name, got, n("total-delete-files"))
		}
		if got := s.PositionDeleteRecords + s.DVRecords; got != n("total-position-deletes") {
			t.Errorf("%s: %d position deletes, summary says %d", tbl.name, got, n("total-position-deletes"))
		}
		if s.EqualityDeleteRecords != n("total-equality-deletes") || s.LiveRecordsUpperBound != (s.EqualityDeletes > 0) {
			t.Errorf("%s: equality deletes %d, summary says %d", tbl.name, s.EqualityDeleteRecords, n("total-equality-deletes"))
		}
		if s.DeletionVectors > 0 && (md.FormatVersion < 3 || s.PuffinFiles == 0 || s.PuffinFiles > s.DeletionVectors) {
			t.Errorf("%s: v%d table with %d vectors in %d Puffin files", tbl.name, md.FormatVersion, s.DeletionVectors, s.PuffinFiles)
		}
		if md.FormatVersion >= 3 && s.PositionDeletes > 0 {
			t.Errorf("%s: v3 table with position delete files", tbl.name)
		}
		if s.LiveRecords != max(0, s.Records-s.PositionDeleteRecords-s.DVRecords) {
			t.Errorf("%s: live %d from %d records", tbl.name, s.LiveRecords, s.Records)
		}
		// At most one deletion vector per data file.
		refs := map[string]bool{}
		for _, f := range res.Files {
			if f.Content == "deletion-vector" {
				if refs[f.ReferencedDataFile] || f.ContentOffset == nil || f.ContentSize == nil {
					t.Errorf("%s: bad deletion vector %+v", tbl.name, f)
				}
				refs[f.ReferencedDataFile] = true
			}
		}
		if md.FormatVersion >= 3 {
			seen.v3++
			if first == nil {
				t.Errorf("%s: v3 snapshot without first-row-id", tbl.name)
			}
			for _, m := range res.Manifests {
				if (m.Content == "data") != (m.FirstRowID != nil) {
					t.Errorf("%s: manifest %s first_row_id %v", tbl.name, m.Content, m.FirstRowID)
				}
			}
			for _, f := range res.Files {
				if (f.Content == "data") != (f.FirstRowID != nil && f.FirstRowIDInherited) {
					t.Errorf("%s: file %s first_row_id %v", tbl.name, f.Content, f.FirstRowID)
				}
			}
		}
		if s.DeletionVectors > 0 {
			seen.dv++
		}
		if s.PositionDeletes > 0 {
			seen.pos++
		}
		if s.EqualityDeletes > 0 {
			seen.eq++
		}
	}
	if seen.dv == 0 || seen.pos == 0 || seen.eq == 0 || seen.v3 == 0 {
		t.Fatalf("seeded tables do not cover every delete kind: %+v", seen)
	}
}
