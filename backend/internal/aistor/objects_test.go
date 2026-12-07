package aistor_test

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/arturborycki/aistore-ui/backend/internal/aistor"
	"github.com/arturborycki/aistore-ui/backend/internal/aistortest"
	"github.com/arturborycki/aistore-ui/backend/internal/config"
)

// Object keys with characters that are percent-encoded (Hive-style partition
// folders such as ts_month=2026-05, spaces, colons) must be signed with a
// single round of URI encoding, as S3 does.
func TestDoObjectSignsKeysWithReservedCharacters(t *testing.T) {
	f := aistortest.New(&aistortest.User{AccessKey: "alice", SecretKey: "alice-pw", Allowed: []string{"*"}})
	defer f.Server.Close()
	f.Objects = aistortest.NewObjectStore()
	f.Objects.CreateBucket("wh", false)

	c, err := aistor.NewClient(config.Cluster{ID: "t", Endpoint: f.URL(), STSEndpoint: f.URL(), Region: "us-east-1", Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	creds, err := c.AssumeRole(ctx, "alice", "alice-pw")
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{
		"ns/t/data/ts_month=2026-05/00000-0-a.parquet",
		"ns/t/data/name=a b:c+d/x.parquet",
	} {
		put, err := c.DoObject(ctx, creds, &aistor.ObjectRequest{Method: http.MethodPut, Bucket: "wh", Key: key, Body: []byte("data")})
		if err != nil {
			t.Fatal(err)
		}
		put.Body.Close()
		if put.StatusCode != http.StatusOK {
			t.Fatalf("PUT %s: HTTP %d", key, put.StatusCode)
		}
		get, err := c.DoObject(ctx, creds, &aistor.ObjectRequest{Method: http.MethodGet, Bucket: "wh", Key: key})
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(get.Body)
		get.Body.Close()
		if get.StatusCode != http.StatusOK || string(body) != "data" {
			t.Fatalf("GET %s: HTTP %d %q", key, get.StatusCode, body)
		}
	}
}

// The test server's multipart upload and ranged reads, as a data load uses them.
func TestDoObjectMultipartAndRange(t *testing.T) {
	f := aistortest.New(&aistortest.User{AccessKey: "alice", SecretKey: "alice-pw", Allowed: []string{"*"}})
	defer f.Server.Close()
	f.Objects = aistortest.NewObjectStore()
	f.Objects.CreateBucket("wh", false)
	c, err := aistor.NewClient(config.Cluster{ID: "t", Endpoint: f.URL(), STSEndpoint: f.URL(), Region: "us-east-1", Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	creds, err := c.AssumeRole(ctx, "alice", "alice-pw")
	if err != nil {
		t.Fatal(err)
	}
	do := func(r *aistor.ObjectRequest) (*http.Response, []byte) {
		t.Helper()
		resp, err := c.DoObject(ctx, creds, r)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp, body
	}
	key := "ns/t/data/x=1/f.parquet"
	resp, body := do(&aistor.ObjectRequest{Method: http.MethodPost, Bucket: "wh", Key: key, Query: url.Values{"uploads": {""}}})
	var init struct {
		UploadID string `xml:"UploadId"`
	}
	if err := xml.Unmarshal(body, &init); err != nil || resp.StatusCode != http.StatusOK || init.UploadID == "" {
		t.Fatalf("create upload: %d %s", resp.StatusCode, body)
	}
	part1 := bytes.Repeat([]byte("a"), 5<<20)
	part2 := []byte("tail")
	var etags []string
	for i, p := range [][]byte{part1, part2} {
		resp, _ := do(&aistor.ObjectRequest{Method: http.MethodPut, Bucket: "wh", Key: key, Body: p,
			Query: url.Values{"partNumber": {strconv.Itoa(i + 1)}, "uploadId": {init.UploadID}}})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("part %d: %d", i+1, resp.StatusCode)
		}
		etags = append(etags, resp.Header.Get("ETag"))
	}
	complete := fmt.Sprintf("<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>%s</ETag></Part><Part><PartNumber>2</PartNumber><ETag>%s</ETag></Part></CompleteMultipartUpload>", etags[0], etags[1])
	if resp, body := do(&aistor.ObjectRequest{Method: http.MethodPost, Bucket: "wh", Key: key, Body: []byte(complete), Query: url.Values{"uploadId": {init.UploadID}}}); resp.StatusCode != http.StatusOK {
		t.Fatalf("complete: %d %s", resp.StatusCode, body)
	}
	resp, body = do(&aistor.ObjectRequest{Method: http.MethodGet, Bucket: "wh", Key: key, Header: http.Header{"Range": {fmt.Sprintf("bytes=%d-", 5<<20-2)}}})
	if resp.StatusCode != http.StatusPartialContent || string(body) != "aatail" {
		t.Fatalf("range: %d %q", resp.StatusCode, body)
	}
}
