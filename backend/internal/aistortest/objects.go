package aistortest

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ObjectStore is a minimal versioned S3 object store: path-style GET (with a
// single Range and If-Match), HEAD, PUT (with If-Match / If-None-Match),
// CopyObject (with X-Amz-Copy-Source-If-Match), multipart upload, DELETE,
// ListObjectsV2 (prefix, delimiter, max-keys, continuation-token) and
// ListObjectVersions.
type ObjectStore struct {
	mu      sync.Mutex
	buckets map[string]*bucket
	seq     int
	uploads map[string]*upload
	// Copies counts successful CopyObject requests.
	Copies int
}

// HasBucket reports whether a bucket exists.
func (s *ObjectStore) HasBucket(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buckets[name] != nil
}

// CopyCount returns Copies (safe while the server runs).
func (s *ObjectStore) CopyCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Copies
}

// upload is an open multipart upload.
type upload struct {
	bucket, key string
	parts       map[int][]byte
}

type bucket struct {
	versioned bool
	objects   map[string][]*objVersion // history, oldest first
}

type objVersion struct {
	id       string
	body     []byte
	etag     string
	modified time.Time
	meta     http.Header
	marker   bool // delete marker
}

func NewObjectStore() *ObjectStore {
	return &ObjectStore{buckets: map[string]*bucket{}, uploads: map[string]*upload{}}
}

// CreateBucket adds a bucket (versioned keeps every version).
func (s *ObjectStore) CreateBucket(name string, versioned bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buckets[name] = &bucket{versioned: versioned, objects: map[string][]*objVersion{}}
}

// Put stores an object directly (test setup).
func (s *ObjectStore) Put(bucketName, key string, body []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.put(s.buckets[bucketName], key, body, nil)
}

// Keys lists the latest non-deleted keys of a bucket.
func (s *ObjectStore) Keys(bucketName string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for k, vs := range s.buckets[bucketName].objects {
		if !vs[len(vs)-1].marker {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func (s *ObjectStore) put(b *bucket, key string, body []byte, meta http.Header) *objVersion {
	s.seq++
	sum := md5.Sum(body)
	v := &objVersion{id: fmt.Sprintf("v%06d", s.seq), body: append([]byte(nil), body...), etag: hex.EncodeToString(sum[:]), modified: time.Now().UTC().Add(time.Duration(s.seq) * time.Millisecond), meta: meta}
	if !b.versioned {
		v.id = "null"
		b.objects[key] = []*objVersion{v}
	} else {
		b.objects[key] = append(b.objects[key], v)
	}
	return v
}

func s3Error(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code><Message>%s</Message></Error>`, code, msg)
}

func (f *Fake) serveObjects(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))
	var user string
	ak, ok := f.verify(r, body, "s3", func(ak string) (string, string, bool) {
		f.mu.Lock()
		defer f.mu.Unlock()
		sess, ok := f.sessions[ak]
		if !ok {
			return "", "", false
		}
		user = sess.user
		return sess.secret, sess.token, true
	})
	if !ok {
		s3Error(w, http.StatusForbidden, "SignatureDoesNotMatch", "The request signature we calculated does not match")
		return
	}
	f.mu.Lock()
	if f.ExpireNext {
		f.ExpireNext = false
		delete(f.sessions, ak)
		f.mu.Unlock()
		s3Error(w, http.StatusForbidden, "ExpiredToken", "The provided token has expired")
		return
	}
	u := f.users[user]
	f.ObjectRequests = append(f.ObjectRequests, Recorded{User: user, Method: r.Method, RawPath: r.URL.EscapedPath(), Query: r.URL.Query(), Header: r.Header.Clone(), Body: string(body)})
	f.mu.Unlock()

	path := strings.TrimPrefix(r.URL.Path, "/")
	bucketName, key, _ := strings.Cut(path, "/")
	q := r.URL.Query()
	method := r.Method
	if method == http.MethodHead {
		method = http.MethodGet
	}
	// Permission: METHOD s3://bucket/key (listings use the prefix).
	target := key
	if key == "" {
		target = q.Get("prefix")
	}
	if !allowed(u, method+" s3://"+bucketName+"/"+target) {
		s3Error(w, http.StatusForbidden, "AccessDenied", "Access Denied.")
		return
	}
	s := f.Objects
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.buckets[bucketName]
	if b == nil {
		s3Error(w, http.StatusNotFound, "NoSuchBucket", "The specified bucket does not exist")
		return
	}
	switch {
	case key != "" && r.Method == http.MethodPost && q.Has("uploads"):
		s.seq++
		id := fmt.Sprintf("upload-%06d", s.seq)
		s.uploads[id] = &upload{bucket: bucketName, key: key, parts: map[int][]byte{}}
		w.Header().Set("Content-Type", "application/xml")
		fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><InitiateMultipartUploadResult><Bucket>%s</Bucket><Key>%s</Key><UploadId>%s</UploadId></InitiateMultipartUploadResult>`, bucketName, key, id)
	case key != "" && q.Has("uploadId"):
		up := s.uploads[q.Get("uploadId")]
		if up == nil || up.bucket != bucketName || up.key != key {
			s3Error(w, http.StatusNotFound, "NoSuchUpload", "The specified upload does not exist.")
			return
		}
		s.serveUpload(w, r, b, q.Get("uploadId"), up, body)
	case key == "" && r.Method == http.MethodGet && q.Has("versions"):
		s.listVersions(w, b, q)
	case key == "" && r.Method == http.MethodGet:
		s.list(w, b, q)
	case key != "" && (r.Method == http.MethodGet || r.Method == http.MethodHead):
		vs := b.objects[key]
		var v *objVersion
		if id := q.Get("versionId"); id != "" {
			for _, x := range vs {
				if x.id == id {
					v = x
				}
			}
		} else if len(vs) > 0 {
			v = vs[len(vs)-1]
		}
		if v == nil || v.marker {
			s3Error(w, http.StatusNotFound, "NoSuchKey", "The specified key does not exist.")
			return
		}
		if im := r.Header.Get("If-Match"); im != "" && strings.Trim(im, `"`) != v.etag {
			s3Error(w, http.StatusPreconditionFailed, "PreconditionFailed", "At least one of the pre-conditions you specified did not hold")
			return
		}
		for k, x := range v.meta {
			w.Header()[k] = x
		}
		w.Header().Set("ETag", `"`+v.etag+`"`)
		w.Header().Set("Last-Modified", v.modified.Format(http.TimeFormat))
		w.Header().Set("X-Amz-Version-Id", v.id)
		data, status := v.body, http.StatusOK
		if rg := r.Header.Get("Range"); rg != "" && r.Method == http.MethodGet {
			from, to, ok := parseRange(rg, len(v.body))
			if !ok {
				s3Error(w, http.StatusRequestedRangeNotSatisfiable, "InvalidRange", "The requested range is not satisfiable")
				return
			}
			data, status = v.body[from:to+1], http.StatusPartialContent
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, to, len(v.body)))
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(status)
		if r.Method == http.MethodGet {
			_, _ = w.Write(data)
		}
	case key != "" && r.Method == http.MethodPut && r.Header.Get("X-Amz-Copy-Source") != "":
		s.copyObject(w, r, b, key, func(srcBucket, srcKey string) bool { return allowed(u, "GET s3://"+srcBucket+"/"+srcKey) })
	case key != "" && r.Method == http.MethodPut:
		vs := b.objects[key]
		var cur *objVersion
		if len(vs) > 0 && !vs[len(vs)-1].marker {
			cur = vs[len(vs)-1]
		}
		if im := r.Header.Get("If-Match"); im != "" && (cur == nil || strings.Trim(im, `"`) != cur.etag) {
			s3Error(w, http.StatusPreconditionFailed, "PreconditionFailed", "At least one of the pre-conditions you specified did not hold")
			return
		}
		if r.Header.Get("If-None-Match") == "*" && cur != nil {
			s3Error(w, http.StatusPreconditionFailed, "PreconditionFailed", "At least one of the pre-conditions you specified did not hold")
			return
		}
		meta := http.Header{}
		for k, x := range r.Header {
			if strings.HasPrefix(strings.ToLower(k), "x-amz-meta-") {
				meta[k] = x
			}
		}
		v := s.put(b, key, body, meta)
		w.Header().Set("ETag", `"`+v.etag+`"`)
		w.Header().Set("X-Amz-Version-Id", v.id)
		w.WriteHeader(http.StatusOK)
	case key != "" && r.Method == http.MethodDelete:
		if b.versioned {
			s.seq++
			b.objects[key] = append(b.objects[key], &objVersion{id: fmt.Sprintf("v%06d", s.seq), marker: true, modified: time.Now().UTC().Add(time.Duration(s.seq) * time.Millisecond)})
		} else {
			delete(b.objects, key)
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		s3Error(w, http.StatusNotImplemented, "NotImplemented", "not implemented by the test object store")
	}
}

func (s *ObjectStore) list(w http.ResponseWriter, b *bucket, q map[string][]string) {
	get := func(k string) string {
		if v := q[k]; len(v) > 0 {
			return v[0]
		}
		return ""
	}
	prefix, delim, after := get("prefix"), get("delimiter"), get("continuation-token")
	maxKeys, _ := strconv.Atoi(get("max-keys"))
	if maxKeys <= 0 || maxKeys > 1000 {
		maxKeys = 1000
	}
	var keys []string
	for k, vs := range b.objects {
		if strings.HasPrefix(k, prefix) && !vs[len(vs)-1].marker {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	type content struct {
		Key          string `xml:"Key"`
		LastModified string `xml:"LastModified"`
		ETag         string `xml:"ETag"`
		Size         int    `xml:"Size"`
	}
	type cp struct {
		Prefix string `xml:"Prefix"`
	}
	res := struct {
		XMLName               xml.Name  `xml:"ListBucketResult"`
		Prefix                string    `xml:"Prefix"`
		Contents              []content `xml:"Contents"`
		CommonPrefixes        []cp      `xml:"CommonPrefixes"`
		IsTruncated           bool      `xml:"IsTruncated"`
		NextContinuationToken string    `xml:"NextContinuationToken,omitempty"`
	}{Prefix: prefix}
	seen := map[string]bool{}
	n := 0
	for _, k := range keys {
		if after != "" && k <= after {
			continue
		}
		if n >= maxKeys {
			res.IsTruncated = true
			break
		}
		rest := strings.TrimPrefix(k, prefix)
		if delim != "" {
			if i := strings.Index(rest, delim); i >= 0 {
				p := prefix + rest[:i+len(delim)]
				if !seen[p] {
					seen[p] = true
					res.CommonPrefixes = append(res.CommonPrefixes, cp{p})
				}
				continue
			}
		}
		v := b.objects[k][len(b.objects[k])-1]
		res.Contents = append(res.Contents, content{Key: k, LastModified: v.modified.Format(time.RFC3339Nano), ETag: `"` + v.etag + `"`, Size: len(v.body)})
		res.NextContinuationToken = k
		n++
	}
	if !res.IsTruncated {
		res.NextContinuationToken = ""
	}
	w.Header().Set("Content-Type", "application/xml")
	_ = xml.NewEncoder(w).Encode(res)
}

func (s *ObjectStore) listVersions(w http.ResponseWriter, b *bucket, q map[string][]string) {
	prefix := ""
	if v := q["prefix"]; len(v) > 0 {
		prefix = v[0]
	}
	type version struct {
		XMLName      xml.Name
		Key          string `xml:"Key"`
		VersionID    string `xml:"VersionId"`
		IsLatest     bool   `xml:"IsLatest"`
		LastModified string `xml:"LastModified"`
		ETag         string `xml:"ETag,omitempty"`
		Size         int    `xml:"Size,omitempty"`
	}
	res := struct {
		XMLName xml.Name `xml:"ListVersionsResult"`
		Entries []version
	}{}
	var keys []string
	for k := range b.objects {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		vs := b.objects[k]
		for i := len(vs) - 1; i >= 0; i-- {
			v := vs[i]
			e := version{Key: k, VersionID: v.id, IsLatest: i == len(vs)-1, LastModified: v.modified.Format(time.RFC3339Nano)}
			if v.marker {
				e.XMLName = xml.Name{Local: "DeleteMarker"}
			} else {
				e.XMLName = xml.Name{Local: "Version"}
				e.ETag, e.Size = `"`+v.etag+`"`, len(v.body)
			}
			res.Entries = append(res.Entries, e)
		}
	}
	w.Header().Set("Content-Type", "application/xml")
	_ = xml.NewEncoder(w).Encode(res)
}

// Object returns the latest version of an object (test helper).
func (s *ObjectStore) Object(bucketName, key string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.buckets[bucketName]
	if b == nil || len(b.objects[key]) == 0 {
		return nil, false
	}
	v := b.objects[key][len(b.objects[key])-1]
	return v.body, !v.marker
}

// copyObject serves CopyObject (PUT with X-Amz-Copy-Source: /bucket/key,
// percent-encoded, optionally ?versionId=) into key of b. The caller holds
// s.mu and checked PUT on the destination; canRead checks GET on the source.
// X-Amz-Copy-Source-If-Match and If-None-Match: * are honoured. Copies counts
// successful copies (test assertions).
func (s *ObjectStore) copyObject(w http.ResponseWriter, r *http.Request, b *bucket, key string, canRead func(bucket, key string) bool) {
	src := r.Header.Get("X-Amz-Copy-Source")
	src, version, _ := strings.Cut(src, "?")
	src, err := url.PathUnescape(strings.TrimPrefix(src, "/"))
	srcBucket, srcKey, ok := strings.Cut(src, "/")
	if err != nil || !ok || srcBucket == "" || srcKey == "" {
		s3Error(w, http.StatusBadRequest, "InvalidArgument", "Copy Source must mention the source bucket and key: sourcebucket/sourcekey")
		return
	}
	if !canRead(srcBucket, srcKey) {
		s3Error(w, http.StatusForbidden, "AccessDenied", "Access Denied.")
		return
	}
	sb := s.buckets[srcBucket]
	if sb == nil {
		s3Error(w, http.StatusNotFound, "NoSuchBucket", "The specified bucket does not exist")
		return
	}
	vs := sb.objects[srcKey]
	var v *objVersion
	if id, ok := strings.CutPrefix(version, "versionId="); ok {
		for _, x := range vs {
			if x.id == id {
				v = x
			}
		}
	} else if len(vs) > 0 {
		v = vs[len(vs)-1]
	}
	if v == nil || v.marker {
		s3Error(w, http.StatusNotFound, "NoSuchKey", "The specified key does not exist.")
		return
	}
	if im := r.Header.Get("X-Amz-Copy-Source-If-Match"); im != "" && strings.Trim(im, `"`) != v.etag {
		s3Error(w, http.StatusPreconditionFailed, "PreconditionFailed", "At least one of the pre-conditions you specified did not hold")
		return
	}
	if r.Header.Get("If-None-Match") == "*" {
		if cur := b.objects[key]; len(cur) > 0 && !cur[len(cur)-1].marker {
			s3Error(w, http.StatusPreconditionFailed, "PreconditionFailed", "At least one of the pre-conditions you specified did not hold")
			return
		}
	}
	nv := s.put(b, key, v.body, v.meta)
	s.Copies++
	w.Header().Set("Content-Type", "application/xml")
	w.Header().Set("X-Amz-Version-Id", nv.id)
	fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><CopyObjectResult><LastModified>%s</LastModified><ETag>"%s"</ETag></CopyObjectResult>`, nv.modified.Format(time.RFC3339), nv.etag)
}

// parseRange parses a single "bytes=a-b" or "bytes=a-" range.
func parseRange(h string, size int) (int, int, bool) {
	spec, ok := strings.CutPrefix(h, "bytes=")
	if !ok || strings.Contains(spec, ",") {
		return 0, 0, false
	}
	a, b, _ := strings.Cut(spec, "-")
	from, err := strconv.Atoi(a)
	if err != nil || from >= size {
		return 0, 0, false
	}
	to := size - 1
	if b != "" {
		if to, err = strconv.Atoi(b); err != nil || to < from {
			return 0, 0, false
		}
		to = min(to, size-1)
	}
	return from, to, true
}

// serveUpload handles UploadPart, CompleteMultipartUpload and AbortMultipartUpload.
func (s *ObjectStore) serveUpload(w http.ResponseWriter, r *http.Request, b *bucket, id string, up *upload, body []byte) {
	switch r.Method {
	case http.MethodPut:
		n, err := strconv.Atoi(r.URL.Query().Get("partNumber"))
		if err != nil || n < 1 || n > 10000 {
			s3Error(w, http.StatusBadRequest, "InvalidArgument", "Part number must be an integer between 1 and 10000")
			return
		}
		up.parts[n] = append([]byte(nil), body...)
		sum := md5.Sum(body)
		w.Header().Set("ETag", `"`+hex.EncodeToString(sum[:])+`"`)
		w.WriteHeader(http.StatusOK)
	case http.MethodPost:
		var req struct {
			Parts []struct {
				PartNumber int
				ETag       string
			} `xml:"Part"`
		}
		if err := xml.Unmarshal(body, &req); err != nil || len(req.Parts) == 0 {
			s3Error(w, http.StatusBadRequest, "MalformedXML", "The XML you provided was not well-formed")
			return
		}
		var all []byte
		for i, p := range req.Parts {
			data, ok := up.parts[p.PartNumber]
			sum := md5.Sum(data)
			if !ok || p.PartNumber != i+1 || strings.Trim(p.ETag, `"`) != hex.EncodeToString(sum[:]) {
				s3Error(w, http.StatusBadRequest, "InvalidPart", "One or more of the specified parts could not be found")
				return
			}
			if i < len(req.Parts)-1 && len(data) < 5<<20 {
				s3Error(w, http.StatusBadRequest, "EntityTooSmall", "Your proposed upload is smaller than the minimum allowed object size")
				return
			}
			all = append(all, data...)
		}
		delete(s.uploads, id)
		v := s.put(b, up.key, all, nil)
		w.Header().Set("Content-Type", "application/xml")
		fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><CompleteMultipartUploadResult><Key>%s</Key><ETag>"%s"</ETag></CompleteMultipartUploadResult>`, up.key, v.etag)
	case http.MethodDelete:
		delete(s.uploads, id)
		w.WriteHeader(http.StatusNoContent)
	default:
		s3Error(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "The specified method is not allowed against this resource.")
	}
}
