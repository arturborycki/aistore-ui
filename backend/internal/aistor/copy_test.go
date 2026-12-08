package aistor_test

import (
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/arturborycki/aistore-ui/backend/internal/aistor"
	"github.com/arturborycki/aistore-ui/backend/internal/aistortest"
	"github.com/arturborycki/aistore-ui/backend/internal/config"
)

// A server-side copy (adding existing Parquet files): the copy source
// header names a key with reserved characters, is signed with the request,
// and the copy is conditional on the source's ETag.
func TestCopyObject(t *testing.T) {
	f := aistortest.New(
		&aistortest.User{AccessKey: "alice", SecretKey: "alice-pw", Allowed: []string{"*"}},
		&aistortest.User{AccessKey: "bob", SecretKey: "bob-pw", Allowed: []string{"PUT s3://wh/*"}},
	)
	defer f.Server.Close()
	f.Objects = aistortest.NewObjectStore()
	f.Objects.CreateBucket("wh", false)
	f.Objects.CreateBucket("landing", false)
	src := "in/day=2026-05-01/a b+c.parquet"
	f.Objects.Put("landing", src, []byte("PAR1 data PAR1"))

	if got := aistor.CopySource("landing", src); got != "/landing/in/day%3D2026-05-01/a%20b%2Bc.parquet" {
		t.Fatalf("copy source: %s", got)
	}
	c, err := aistor.NewClient(config.Cluster{ID: "t", Endpoint: f.URL(), STSEndpoint: f.URL(), Region: "us-east-1", Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	copyAs := func(user, etag string) int {
		t.Helper()
		creds, err := c.AssumeRole(ctx, user, user+"-pw")
		if err != nil {
			t.Fatal(err)
		}
		h := http.Header{"X-Amz-Copy-Source": {aistor.CopySource("landing", src)}}
		if etag != "" {
			h.Set("X-Amz-Copy-Source-If-Match", etag)
		}
		resp, err := c.DoObject(ctx, creds, &aistor.ObjectRequest{Method: http.MethodPut, Bucket: "wh", Key: "t/data/import/x/a.parquet", Header: h})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return resp.StatusCode
	}
	if s := copyAs("alice", `"not-the-etag"`); s != http.StatusPreconditionFailed {
		t.Fatalf("stale etag: %d", s)
	}
	if s := copyAs("bob", ""); s != http.StatusForbidden {
		t.Fatalf("no read access to the source: %d", s)
	}
	if s := copyAs("alice", ""); s != http.StatusOK {
		t.Fatalf("copy: %d", s)
	}
	got, ok := f.Objects.Object("wh", "t/data/import/x/a.parquet")
	orig, _ := f.Objects.Object("landing", src)
	if !ok || string(got) != string(orig) {
		t.Fatalf("copy: %q", got)
	}
}
