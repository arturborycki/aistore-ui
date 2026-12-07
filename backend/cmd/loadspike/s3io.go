package main

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	icebergio "github.com/apache/iceberg-go/io"

	"github.com/arturborycki/aistore-ui/backend/internal/aistor"
	"github.com/arturborycki/aistore-ui/backend/internal/inspect"
	"github.com/arturborycki/aistore-ui/backend/internal/session"
)

// partSize is the multipart part size; one part per open file is buffered.
var partSize = func() int {
	if mb, err := strconv.Atoi(os.Getenv("LOADSPIKE_PART_MB")); err == nil && mb >= 5 {
		return mb << 20
	}
	return 16 << 20
}()

// stats counts object traffic for the report.
type stats struct {
	gets, getBytes, puts, putBytes, parts atomic.Int64
}

// userIO is an iceberg-go WriteFileIO over aistor.Client.DoObject with one
// user's credentials. Every path must lie under the table location.
type userIO struct {
	c        *aistor.Client
	creds    *session.Credentials
	location string // table location, s3://bucket/prefix
	st       *stats
}

var _ icebergio.WriteFileIO = (*userIO)(nil)

func (u *userIO) split(name string) (string, string, error) {
	b, k, ok := inspect.SplitS3(name)
	if !ok {
		return "", "", fmt.Errorf("not an s3 location: %q", name)
	}
	loc := strings.TrimSuffix(u.location, "/") + "/"
	if !strings.HasPrefix(name, loc) || strings.Contains(name, "/../") {
		return "", "", fmt.Errorf("%q is outside the table location %q", name, u.location)
	}
	return b, k, nil
}

func (u *userIO) do(ctx context.Context, r *aistor.ObjectRequest) (*http.Response, error) {
	resp, err := u.c.DoObject(ctx, u.creds, r)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			return nil, fs.ErrNotExist
		}
		return nil, fmt.Errorf("%s %s/%s: HTTP %d: %s", r.Method, r.Bucket, r.Key, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return resp, nil
}

func (u *userIO) Open(ctx context.Context, name string) (icebergio.File, error) {
	b, k, err := u.split(name)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: name, Err: err}
	}
	resp, err := u.do(ctx, &aistor.ObjectRequest{Method: http.MethodHead, Bucket: b, Key: k})
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: name, Err: err}
	}
	resp.Body.Close()
	return &remoteFile{u: u, ctx: ctx, bucket: b, key: k, name: name, size: resp.ContentLength}, nil
}

func (u *userIO) ReadFile(ctx context.Context, name string) ([]byte, error) {
	b, k, err := u.split(name)
	if err != nil {
		return nil, err
	}
	resp, err := u.do(ctx, &aistor.ObjectRequest{Method: http.MethodGet, Bucket: b, Key: k})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	u.st.gets.Add(1)
	u.st.getBytes.Add(int64(len(data)))
	return data, err
}

func (u *userIO) Remove(ctx context.Context, name string) error {
	b, k, err := u.split(name)
	if err != nil {
		return err
	}
	resp, err := u.do(ctx, &aistor.ObjectRequest{Method: http.MethodDelete, Bucket: b, Key: k})
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

func (u *userIO) WriteFile(ctx context.Context, name string, p []byte) error {
	b, k, err := u.split(name)
	if err != nil {
		return err
	}
	// If-None-Match: never overwrite an existing object (file names are unique per load).
	resp, err := u.do(ctx, &aistor.ObjectRequest{Method: http.MethodPut, Bucket: b, Key: k, Body: p, Header: http.Header{"If-None-Match": {"*"}}})
	if err != nil {
		return err
	}
	u.st.puts.Add(1)
	u.st.putBytes.Add(int64(len(p)))
	return resp.Body.Close()
}

func (u *userIO) Create(ctx context.Context, name string) (icebergio.FileWriter, error) {
	b, k, err := u.split(name)
	if err != nil {
		return nil, err
	}
	return &multipartWriter{u: u, ctx: ctx, bucket: b, key: k, name: name}, nil
}

// ---------------------------------------------------------------- reading

type remoteFile struct {
	u           *userIO
	ctx         context.Context
	bucket, key string
	name        string
	size, off   int64
}

func (f *remoteFile) ReadAt(p []byte, off int64) (int, error) {
	if off >= f.size {
		return 0, io.EOF
	}
	end := min(off+int64(len(p)), f.size) - 1
	resp, err := f.u.do(f.ctx, &aistor.ObjectRequest{Method: http.MethodGet, Bucket: f.bucket, Key: f.key,
		Header: http.Header{"Range": {fmt.Sprintf("bytes=%d-%d", off, end)}}})
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	n, err := io.ReadFull(resp.Body, p[:end-off+1])
	f.u.st.gets.Add(1)
	f.u.st.getBytes.Add(int64(n))
	if err == nil && n < len(p) {
		err = io.EOF
	}
	return n, err
}

func (f *remoteFile) Read(p []byte) (int, error) {
	n, err := f.ReadAt(p, f.off)
	f.off += int64(n)
	if errors.Is(err, io.EOF) && n > 0 {
		err = nil
	}
	return n, err
}

func (f *remoteFile) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		offset += f.off
	case io.SeekEnd:
		offset += f.size
	}
	if offset < 0 {
		return 0, errors.New("negative offset")
	}
	f.off = offset
	return offset, nil
}

func (f *remoteFile) Close() error               { return nil }
func (f *remoteFile) Stat() (fs.FileInfo, error) { return fileInfo{f}, nil }

type fileInfo struct{ f *remoteFile }

func (i fileInfo) Name() string       { return i.f.key[strings.LastIndex(i.f.key, "/")+1:] }
func (i fileInfo) Size() int64        { return i.f.size }
func (i fileInfo) Mode() fs.FileMode  { return 0o444 }
func (i fileInfo) ModTime() time.Time { return time.Time{} }
func (i fileInfo) IsDir() bool        { return false }
func (i fileInfo) Sys() any           { return nil }

// ---------------------------------------------------------------- writing

// multipartWriter buffers one part at a time. Files smaller than one part are
// sent with a single PUT on Close.
type multipartWriter struct {
	u           *userIO
	ctx         context.Context
	bucket, key string
	name        string
	buf         bytes.Buffer
	uploadID    string
	etags       []string
	closed      bool
}

func (w *multipartWriter) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		room := partSize - w.buf.Len()
		take := min(room, len(p))
		w.buf.Write(p[:take])
		p = p[take:]
		if w.buf.Len() == partSize {
			if err := w.flushPart(); err != nil {
				return 0, err
			}
		}
	}
	return n, nil
}

func (w *multipartWriter) ReadFrom(r io.Reader) (int64, error) {
	var total int64
	chunk := make([]byte, 1<<20)
	for {
		n, err := r.Read(chunk)
		if n > 0 {
			if _, werr := w.Write(chunk[:n]); werr != nil {
				return total, werr
			}
			total += int64(n)
		}
		if errors.Is(err, io.EOF) {
			return total, nil
		}
		if err != nil {
			return total, err
		}
	}
}

func (w *multipartWriter) flushPart() error {
	if w.uploadID == "" {
		resp, err := w.u.do(w.ctx, &aistor.ObjectRequest{Method: http.MethodPost, Bucket: w.bucket, Key: w.key, Query: url.Values{"uploads": {""}}})
		if err != nil {
			return err
		}
		var res struct {
			UploadID string `xml:"UploadId"`
		}
		err = xml.NewDecoder(resp.Body).Decode(&res)
		resp.Body.Close()
		if err != nil || res.UploadID == "" {
			return fmt.Errorf("create multipart upload: %v", err)
		}
		w.uploadID = res.UploadID
	}
	part := len(w.etags) + 1
	body := w.buf.Bytes()
	resp, err := w.u.do(w.ctx, &aistor.ObjectRequest{Method: http.MethodPut, Bucket: w.bucket, Key: w.key, Body: body,
		Query: url.Values{"partNumber": {strconv.Itoa(part)}, "uploadId": {w.uploadID}}})
	if err != nil {
		return err
	}
	resp.Body.Close()
	w.etags = append(w.etags, resp.Header.Get("ETag"))
	w.u.st.parts.Add(1)
	w.u.st.putBytes.Add(int64(len(body)))
	w.buf.Reset()
	return nil
}

func (w *multipartWriter) Close() error {
	if w.closed {
		return nil
	}
	w.closed = true
	if w.uploadID == "" {
		return w.u.WriteFile(w.ctx, w.name, w.buf.Bytes())
	}
	if w.buf.Len() > 0 {
		if err := w.flushPart(); err != nil {
			w.abort()
			return err
		}
	}
	var x strings.Builder
	x.WriteString("<CompleteMultipartUpload>")
	for i, e := range w.etags {
		fmt.Fprintf(&x, "<Part><PartNumber>%d</PartNumber><ETag>%s</ETag></Part>", i+1, e)
	}
	x.WriteString("</CompleteMultipartUpload>")
	resp, err := w.u.do(w.ctx, &aistor.ObjectRequest{Method: http.MethodPost, Bucket: w.bucket, Key: w.key, Body: []byte(x.String()),
		Query: url.Values{"uploadId": {w.uploadID}}, Header: http.Header{"Content-Type": {"application/xml"}}})
	if err != nil {
		w.abort()
		return err
	}
	w.u.st.puts.Add(1)
	return resp.Body.Close()
}

func (w *multipartWriter) abort() {
	if resp, err := w.u.do(context.WithoutCancel(w.ctx), &aistor.ObjectRequest{Method: http.MethodDelete, Bucket: w.bucket, Key: w.key,
		Query: url.Values{"uploadId": {w.uploadID}}}); err == nil {
		resp.Body.Close()
	}
}
