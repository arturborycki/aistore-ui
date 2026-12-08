package load

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	icebergio "github.com/apache/iceberg-go/io"

	"github.com/arturborycki/aistore-ui/backend/internal/aistor"
	"github.com/arturborycki/aistore-ui/backend/internal/session"
)

// partSize is the S3 multipart part size. One part per open file is held in
// memory (docs/DATA_LOADING.md §5); 5 MiB is the smallest S3 allows.
var partSize = 5 << 20

// maxReadFile bounds whole-object reads (manifest lists and manifests).
const maxReadFile = 256 << 20

// readBlock is the read-ahead of a ranged reader: small ReadAt calls (Parquet
// footers, page headers) are served from one cached block.
const readBlock = 1 << 20

// sendFunc runs one request with the caller's credentials, renewing them
// once if AIStor rejects them as expired (catalog.Deps.Upstream).
type sendFunc func(ctx context.Context, send func(*session.Credentials) (*http.Response, error)) (*http.Response, error)

// upstreamError is AIStor refusing one step of a load. Op names the
// operation (GetTable, PutObject, CommitTable...), Action the policy action
// it needs, for the message the user sees.
type upstreamError struct {
	Op     string
	Action string
	Target string
	Status int
	Type   string
	Msg    string
}

func (e *upstreamError) Error() string {
	return fmt.Sprintf("%s %s: HTTP %d %s: %s", e.Op, e.Target, e.Status, e.Type, e.Msg)
}

// readUpstreamError turns an error response (S3 XML or Iceberg JSON) into an
// upstreamError and closes the body.
func readUpstreamError(resp *http.Response, op, action, target string) *upstreamError {
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	e := &upstreamError{Op: op, Action: action, Target: target, Status: resp.StatusCode, Type: "UpstreamError", Msg: http.StatusText(resp.StatusCode)}
	var ice struct {
		Error *struct {
			Message string `json:"message"`
			Type    string `json:"type"`
		} `json:"error"`
	}
	var s3 struct {
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	}
	switch {
	case json.Unmarshal(raw, &ice) == nil && ice.Error != nil:
		e.Type, e.Msg = ice.Error.Type, ice.Error.Message
	case xml.Unmarshal(raw, &s3) == nil && s3.Code != "":
		e.Type, e.Msg = s3.Code, s3.Message
	}
	if resp.StatusCode == http.StatusForbidden && e.Type == "UpstreamError" {
		e.Type = "AccessDenied"
	}
	return e
}

// errTooManyPartitions stops a load that opens more partitions than allowed.
var errTooManyPartitions = errors.New("too many partitions")

// errOutsideTable refuses an object key outside the table location.
var errOutsideTable = errors.New("outside the table location")

// dataFileRe matches iceberg-go's data file names,
// <partition id>-<task id>-<write uuid>-<file count>.parquet, capturing the
// partition id: one per partition writer.
var dataFileRe = regexp.MustCompile(`^(\d+)-\d+-[0-9a-f-]{36}-\d+\.parquet$`)

// objectIO is an iceberg-go WriteFileIO over aistor.Client.DoObject with the
// signed-in user's credentials. Every key must lie under the table location.
// It records what it wrote, so a failed load can abort open multipart
// uploads and remove the objects it completed.
type objectIO struct {
	client    *aistor.Client
	send      sendFunc
	requestID string
	location  string // table location, s3://bucket/prefix
	dataPath  string // where data files go (no trailing slash)

	maxPartitions int

	mu         sync.Mutex
	partitions map[string]bool
	overLimit  bool
	open       map[*multipartWriter]bool
	written    []string
	putBytes   int64
}

var _ icebergio.WriteFileIO = (*objectIO)(nil)

func newObjectIO(client *aistor.Client, send sendFunc, requestID string, maxPartitions int) *objectIO {
	return &objectIO{client: client, send: send, requestID: requestID, maxPartitions: maxPartitions,
		partitions: map[string]bool{}, open: map[*multipartWriter]bool{}}
}

// splitS3 splits s3://bucket/key.
func splitS3(uri string) (bucket, key string, ok bool) {
	for _, p := range []string{"s3://", "s3a://", "s3n://"} {
		if rest, found := strings.CutPrefix(uri, p); found {
			b, k, ok := strings.Cut(rest, "/")
			return b, k, ok && b != "" && k != ""
		}
	}
	return "", "", false
}

// under reports whether uri lies within location (as inspect checks reads).
func under(location, uri string) bool {
	lb, lk, ok1 := splitS3(strings.TrimSuffix(location, "/") + "/x")
	pb, pk, ok2 := splitS3(uri)
	if !ok1 || !ok2 || lb != pb {
		return false
	}
	prefix := strings.TrimSuffix(lk, "x")
	return strings.HasPrefix(pk, prefix) && !strings.Contains("/"+pk+"/", "/../") && !strings.Contains("/"+pk+"/", "/./")
}

func (o *objectIO) split(name string) (string, string, error) {
	if o.location == "" || !under(o.location, name) {
		return "", "", fmt.Errorf("%q: %w %q", name, errOutsideTable, o.location)
	}
	b, k, _ := splitS3(name)
	return b, k, nil
}

func (o *objectIO) do(ctx context.Context, r *aistor.ObjectRequest, op, action string) (*http.Response, error) {
	r.RequestID = o.requestID
	resp, err := o.send(ctx, func(c *session.Credentials) (*http.Response, error) { return o.client.DoObject(ctx, c, r) })
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		return nil, readUpstreamError(resp, op, action, "s3://"+r.Bucket+"/"+r.Key)
	}
	return resp, nil
}

func (o *objectIO) Open(ctx context.Context, name string) (icebergio.File, error) {
	b, k, err := o.split(name)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: name, Err: err}
	}
	resp, err := o.do(ctx, &aistor.ObjectRequest{Method: http.MethodHead, Bucket: b, Key: k}, "HeadObject", "s3tables:GetTableData")
	if err != nil {
		var ue *upstreamError
		if errors.As(err, &ue) && ue.Status == http.StatusNotFound {
			err = fs.ErrNotExist
		}
		return nil, &fs.PathError{Op: "open", Path: name, Err: err}
	}
	resp.Body.Close()
	return &remoteFile{o: o, ctx: ctx, bucket: b, key: k, size: resp.ContentLength}, nil
}

func (o *objectIO) ReadFile(ctx context.Context, name string) ([]byte, error) {
	b, k, err := o.split(name)
	if err != nil {
		return nil, err
	}
	resp, err := o.do(ctx, &aistor.ObjectRequest{Method: http.MethodGet, Bucket: b, Key: k}, "GetObject", "s3tables:GetTableData")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxReadFile+1))
	if err == nil && len(data) > maxReadFile {
		err = fmt.Errorf("%s is larger than %d bytes", name, maxReadFile)
	}
	return data, err
}

func (o *objectIO) Remove(ctx context.Context, name string) error {
	b, k, err := o.split(name)
	if err != nil {
		return &fs.PathError{Op: "remove", Path: name, Err: err}
	}
	resp, err := o.do(ctx, &aistor.ObjectRequest{Method: http.MethodDelete, Bucket: b, Key: k}, "DeleteObject", "s3:DeleteObject")
	if err != nil {
		return &fs.PathError{Op: "remove", Path: name, Err: err}
	}
	resp.Body.Close()
	o.forget(name)
	return nil
}

func (o *objectIO) WriteFile(ctx context.Context, name string, p []byte) error {
	b, k, err := o.split(name)
	if err != nil {
		return err
	}
	return o.put(ctx, name, b, k, p)
}

// put writes one object. If-None-Match: an object is never overwritten
// (every name this loader writes is new).
func (o *objectIO) put(ctx context.Context, name, b, k string, p []byte) error {
	resp, err := o.do(ctx, &aistor.ObjectRequest{Method: http.MethodPut, Bucket: b, Key: k, Body: p, Header: http.Header{"If-None-Match": {"*"}}},
		"PutObject", "s3tables:PutTableData")
	if err != nil {
		return err
	}
	resp.Body.Close()
	o.mu.Lock()
	o.written = append(o.written, name)
	o.putBytes += int64(len(p))
	o.mu.Unlock()
	return nil
}

func (o *objectIO) Create(ctx context.Context, name string) (icebergio.FileWriter, error) {
	b, k, err := o.split(name)
	if err != nil {
		return nil, err
	}
	if err := o.notePartition(name); err != nil {
		return nil, err
	}
	w := &multipartWriter{o: o, ctx: ctx, bucket: b, key: k, name: name}
	o.mu.Lock()
	o.open[w] = true
	o.mu.Unlock()
	return w, nil
}

// notePartition counts the partition writers iceberg-go opens (one per
// distinct partition, named by the first field of the data file name) and
// refuses the file that goes past maxPartitions.
func (o *objectIO) notePartition(name string) error {
	if o.dataPath == "" || !strings.HasPrefix(name, o.dataPath+"/") {
		return nil
	}
	m := dataFileRe.FindStringSubmatch(path.Base(name))
	if m == nil {
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.partitions[m[1]] = true
	if o.maxPartitions > 0 && len(o.partitions) > o.maxPartitions {
		o.overLimit = true
		return fmt.Errorf("%w: the file has rows for more than %d partitions", errTooManyPartitions, o.maxPartitions)
	}
	return nil
}

// markTooManyPartitions records that the load went past maxPartitions
// before iceberg-go created the files (partitionCounter, shredded writes).
func (o *objectIO) markTooManyPartitions() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.overLimit = true
}

// tooManyPartitions reports whether the load went past maxPartitions.
func (o *objectIO) tooManyPartitions() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.overLimit
}

func (o *objectIO) forget(name string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for i, n := range o.written {
		if n == name {
			o.written = append(o.written[:i], o.written[i+1:]...)
			return
		}
	}
}

// cleanup aborts open multipart uploads and tries to delete the objects
// this load completed. It reports how many objects remain because the
// deletes were refused (AIStor usually refuses them, §7).
func (o *objectIO) cleanup(ctx context.Context) (remaining int) {
	o.mu.Lock()
	open := make([]*multipartWriter, 0, len(o.open))
	for w := range o.open {
		open = append(open, w)
	}
	written := append([]string(nil), o.written...)
	o.mu.Unlock()
	for _, w := range open {
		w.abort(ctx)
	}
	for _, name := range written {
		if err := o.Remove(ctx, name); err != nil {
			remaining++
		}
	}
	return remaining
}

// abortOpen aborts any multipart upload still open (after a successful
// commit there are none, but a writer error path may leave one).
func (o *objectIO) abortOpen(ctx context.Context) {
	o.mu.Lock()
	open := make([]*multipartWriter, 0, len(o.open))
	for w := range o.open {
		open = append(open, w)
	}
	o.mu.Unlock()
	for _, w := range open {
		w.abort(ctx)
	}
}

// ---------------------------------------------------------------- reading

// remoteFile reads an object with ranged GETs.
type remoteFile struct {
	o           *objectIO
	ctx         context.Context
	bucket, key string
	size        int64
	// etag, when set, is sent as If-Match on every read, so all reads see
	// the same version of the object (a source object of an import).
	etag string
	// op and action name the operation and the policy action reads need,
	// for messages (default GetObject and s3tables:GetTableData, the
	// table's own files).
	op, action string

	mu       sync.Mutex
	off      int64
	blockOff int64
	block    []byte
}

func (f *remoteFile) fetch(off, end int64) ([]byte, error) {
	h := http.Header{"Range": {fmt.Sprintf("bytes=%d-%d", off, end-1)}}
	if f.etag != "" {
		h.Set("If-Match", f.etag)
	}
	op, action := f.op, f.action
	if op == "" {
		op, action = "GetObject", "s3tables:GetTableData"
	}
	resp, err := f.o.do(f.ctx, &aistor.ObjectRequest{Method: http.MethodGet, Bucket: f.bucket, Key: f.key, Header: h}, op, action)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	buf := make([]byte, end-off)
	if _, err := io.ReadFull(resp.Body, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

func (f *remoteFile) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("negative offset")
	}
	if off >= f.size {
		return 0, io.EOF
	}
	end := min(off+int64(len(p)), f.size)
	want := p[:end-off]
	if len(want) >= readBlock {
		data, err := f.fetch(off, end)
		if err != nil {
			return 0, err
		}
		n := copy(want, data)
		if n < len(p) {
			return n, io.EOF
		}
		return n, nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.block == nil || off < f.blockOff || end > f.blockOff+int64(len(f.block)) {
		from := off
		to := min(from+readBlock, f.size)
		if to < end {
			to = end
		}
		data, err := f.fetch(from, to)
		if err != nil {
			return 0, err
		}
		f.block, f.blockOff = data, from
	}
	n := copy(want, f.block[off-f.blockOff:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (f *remoteFile) Read(p []byte) (int, error) {
	f.mu.Lock()
	off := f.off
	f.mu.Unlock()
	n, err := f.ReadAt(p, off)
	f.mu.Lock()
	f.off += int64(n)
	f.mu.Unlock()
	if errors.Is(err, io.EOF) && n > 0 {
		err = nil
	}
	return n, err
}

func (f *remoteFile) Seek(offset int64, whence int) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		offset += f.off
	case io.SeekEnd:
		offset += f.size
	default:
		return 0, errors.New("invalid whence")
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

func (i fileInfo) Name() string       { return path.Base(i.f.key) }
func (i fileInfo) Size() int64        { return i.f.size }
func (i fileInfo) Mode() fs.FileMode  { return 0o444 }
func (i fileInfo) ModTime() time.Time { return time.Time{} }
func (i fileInfo) IsDir() bool        { return false }
func (i fileInfo) Sys() any           { return nil }

// ---------------------------------------------------------------- writing

// multipartWriter buffers one part at a time. A file smaller than one part is
// sent with a single PUT on Close.
type multipartWriter struct {
	o           *objectIO
	ctx         context.Context
	bucket, key string
	name        string
	buf         bytes.Buffer
	uploadID    string
	etags       []string
	size        int64
	closed      bool
	failed      bool
}

func (w *multipartWriter) Write(p []byte) (int, error) {
	if w.closed || w.failed {
		return 0, errors.New("write to a closed or failed object writer")
	}
	n := len(p)
	for len(p) > 0 {
		take := min(partSize-w.buf.Len(), len(p))
		w.buf.Write(p[:take])
		p = p[take:]
		if w.buf.Len() == partSize {
			if err := w.flushPart(); err != nil {
				w.fail()
				return 0, err
			}
		}
	}
	return n, nil
}

func (w *multipartWriter) ReadFrom(r io.Reader) (int64, error) {
	var total int64
	chunk := make([]byte, 256<<10)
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
		resp, err := w.o.do(w.ctx, &aistor.ObjectRequest{Method: http.MethodPost, Bucket: w.bucket, Key: w.key, Query: url.Values{"uploads": {""}}},
			"CreateMultipartUpload", "s3tables:PutTableData")
		if err != nil {
			return err
		}
		var res struct {
			UploadID string `xml:"UploadId"`
		}
		err = xml.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&res)
		resp.Body.Close()
		if err != nil || res.UploadID == "" {
			return fmt.Errorf("create multipart upload for %s: no upload id (%v)", w.name, err)
		}
		w.uploadID = res.UploadID
	}
	part := len(w.etags) + 1
	body := w.buf.Bytes()
	resp, err := w.o.do(w.ctx, &aistor.ObjectRequest{Method: http.MethodPut, Bucket: w.bucket, Key: w.key, Body: body,
		Query: url.Values{"partNumber": {strconv.Itoa(part)}, "uploadId": {w.uploadID}}}, "UploadPart", "s3tables:PutTableData")
	if err != nil {
		return err
	}
	resp.Body.Close()
	w.etags = append(w.etags, resp.Header.Get("ETag"))
	w.size += int64(len(body))
	w.buf.Reset()
	return nil
}

func (w *multipartWriter) Close() error {
	if w.closed {
		return nil
	}
	w.closed = true
	if w.failed {
		return errors.New("object writer failed")
	}
	if w.uploadID == "" {
		err := w.o.put(w.ctx, w.name, w.bucket, w.key, w.buf.Bytes())
		w.done()
		return err
	}
	if w.buf.Len() > 0 {
		if err := w.flushPart(); err != nil {
			w.fail()
			return err
		}
	}
	var x strings.Builder
	x.WriteString("<CompleteMultipartUpload>")
	for i, e := range w.etags {
		x.WriteString("<Part><PartNumber>" + strconv.Itoa(i+1) + "</PartNumber><ETag>")
		_ = xml.EscapeText(&x, []byte(e))
		x.WriteString("</ETag></Part>")
	}
	x.WriteString("</CompleteMultipartUpload>")
	resp, err := w.o.do(w.ctx, &aistor.ObjectRequest{Method: http.MethodPost, Bucket: w.bucket, Key: w.key, Body: []byte(x.String()),
		Query: url.Values{"uploadId": {w.uploadID}}, Header: http.Header{"Content-Type": {"application/xml"}}},
		"CompleteMultipartUpload", "s3tables:PutTableData")
	if err == nil {
		// S3 may report a failed completion inside a 200 response.
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		if bytes.Contains(raw, []byte("<Error>")) {
			err = fmt.Errorf("complete multipart upload for %s failed: %s", w.name, strings.TrimSpace(string(raw)))
		}
	}
	if err != nil {
		w.fail()
		return err
	}
	w.o.mu.Lock()
	w.o.written = append(w.o.written, w.name)
	w.o.putBytes += w.size
	w.o.mu.Unlock()
	w.done()
	return nil
}

func (w *multipartWriter) done() {
	w.buf = bytes.Buffer{}
	w.o.mu.Lock()
	delete(w.o.open, w)
	w.o.mu.Unlock()
}

// fail aborts the upload (if one was started) and stops the writer.
func (w *multipartWriter) fail() {
	w.failed = true
	w.abort(context.WithoutCancel(w.ctx))
}

// abort is safe to call more than once and from cleanup.
func (w *multipartWriter) abort(ctx context.Context) {
	w.o.mu.Lock()
	open := w.o.open[w]
	delete(w.o.open, w)
	w.o.mu.Unlock()
	if !open || w.uploadID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if resp, err := w.o.do(ctx, &aistor.ObjectRequest{Method: http.MethodDelete, Bucket: w.bucket, Key: w.key,
		Query: url.Values{"uploadId": {w.uploadID}}}, "AbortMultipartUpload", "s3tables:PutTableData"); err == nil {
		resp.Body.Close()
	}
}
