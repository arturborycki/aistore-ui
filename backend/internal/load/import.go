package load

// Adding existing Parquet files to a table (docs/DATA_LOADING.md §3.3,
// Phase 3): list Parquet objects in a bucket the user can read, read their
// footers with ranged GETs and check them against the table (importschema.go),
// then copy them into the table's data location with server-side CopyObject
// (the bytes are never rewritten, nor sent through the BFF) and commit them
// in one append snapshot. Every request uses the user's own credentials; the
// source objects are only read.

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/apache/iceberg-go"
	icebergio "github.com/apache/iceberg-go/io"
	"github.com/apache/iceberg-go/table"
	"github.com/google/uuid"

	"github.com/arturborycki/aistore-ui/backend/internal/aistor"
	"github.com/arturborycki/aistore-ui/backend/internal/catalog"
	"github.com/arturborycki/aistore-ui/backend/internal/load/source"
)

const (
	// SummaryImport marks a snapshot that added existing files ("parquet").
	SummaryImport = "aistor-ui.import"

	// maxImportFiles bounds the files of one check or import.
	maxImportFiles = 100
	// maxImportBody bounds the JSON body of a check or import.
	maxImportBody = 256 << 10
	// maxImportFileBytes is the most one CopyObject copies (5 GiB, S3's
	// limit for a copy that is not a multipart upload).
	maxImportFileBytes = 5 << 30
	// maxListPages and maxListObjects bound one listing request.
	maxListPages   = 5
	maxListObjects = 1000
	maxListBody    = 8 << 20
	// importParallel bounds the files read or copied at once per request.
	importParallel = 4
	// importTail is the first read of a footer (the trailer and, usually,
	// the whole footer).
	importTail = 64 << 10
)

// bucketRe is S3's bucket naming (lowercase, digits, dots, hyphens).
var bucketRe = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)

func validBucket(b string) bool { return bucketRe.MatchString(b) && !strings.Contains(b, "..") }

// validKeyPart checks an object key or prefix: UTF-8, no control characters,
// no empty, "." or ".." segments (which servers may normalise away).
func validKeyPart(s string, prefix bool) bool {
	if len(s) > 1024 || !utf8.ValidString(s) {
		return false
	}
	if s == "" {
		return prefix
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	segs := strings.Split(s, "/")
	if prefix && strings.HasSuffix(s, "/") {
		segs = segs[:len(segs)-1]
	}
	for _, seg := range segs {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

func isParquetKey(k string) bool { return strings.HasSuffix(strings.ToLower(k), ".parquet") }

func (h *Handler) disabled(w http.ResponseWriter) bool {
	w.Header().Set("Cache-Control", "no-store")
	if !h.Config.Enabled {
		newErr(http.StatusNotFound, "LoadDisabled", "loading data is turned off on this server").write(w)
		return true
	}
	return false
}

// ---------------------------------------------------------------- list

func (h *Handler) importList(w http.ResponseWriter, r *http.Request) {
	if h.disabled(w) {
		return
	}
	t, le := h.target(r, true)
	if le != nil {
		le.write(w)
		return
	}
	q := r.URL.Query()
	bucket, prefix, token := q.Get("bucket"), q.Get("prefix"), q.Get("token")
	switch {
	case !validBucket(bucket):
		le = newErr(http.StatusBadRequest, "ValidationError", "invalid bucket name")
	case !validKeyPart(prefix, true):
		le = newErr(http.StatusBadRequest, "ValidationError", "invalid prefix")
	case len(token) > 4096:
		le = newErr(http.StatusBadRequest, "ValidationError", "invalid token")
	}
	if le != nil {
		le.write(w)
		return
	}
	o := newObjectIO(t.client, h.sender(r, t.cluster), h.requestID(r), 0)
	res, err := listParquet(r.Context(), o, bucket, prefix, token)
	if err != nil {
		classify(err).write(w)
		return
	}
	writeJSON(w, res)
}

type listBucketResult struct {
	Contents []struct {
		Key          string `xml:"Key"`
		Size         int64  `xml:"Size"`
		LastModified string `xml:"LastModified"`
	} `xml:"Contents"`
	CommonPrefixes []struct {
		Prefix string `xml:"Prefix"`
	} `xml:"CommonPrefixes"`
	IsTruncated           bool   `xml:"IsTruncated"`
	NextContinuationToken string `xml:"NextContinuationToken"`
}

// listParquet lists one level under prefix (ListObjectsV2, delimiter "/"),
// at most maxListPages pages and maxListObjects Parquet objects.
func listParquet(ctx context.Context, o *objectIO, bucket, prefix, token string) (*ImportListResponse, error) {
	res := &ImportListResponse{Bucket: bucket, Prefix: prefix, Folders: []string{}, Objects: []ImportObject{}}
	seen := map[string]bool{}
	for page := 0; page < maxListPages; page++ {
		q := url.Values{"list-type": {"2"}, "delimiter": {"/"}, "max-keys": {"1000"}}
		if prefix != "" {
			q.Set("prefix", prefix)
		}
		if token != "" {
			q.Set("continuation-token", token)
		}
		resp, err := o.do(ctx, &aistor.ObjectRequest{Method: http.MethodGet, Bucket: bucket, Query: q}, "ListObjectsV2", "s3:ListBucket")
		if err != nil {
			return nil, err
		}
		var lr listBucketResult
		err = xml.NewDecoder(io.LimitReader(resp.Body, maxListBody)).Decode(&lr)
		resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("listing s3://%s/%s: unreadable response: %w", bucket, prefix, err)
		}
		for _, p := range lr.CommonPrefixes {
			if !seen[p.Prefix] && strings.HasPrefix(p.Prefix, prefix) {
				seen[p.Prefix] = true
				res.Folders = append(res.Folders, p.Prefix)
			}
		}
		for _, c := range lr.Contents {
			switch {
			case c.Key == prefix || strings.HasSuffix(c.Key, "/"):
				// The "folder" object itself.
			case isParquetKey(c.Key) && validKeyPart(c.Key, false):
				res.Objects = append(res.Objects, ImportObject{Key: c.Key, Size: c.Size, LastModified: c.LastModified})
			default:
				res.Other++
			}
		}
		token = ""
		if !lr.IsTruncated || lr.NextContinuationToken == "" {
			return res, nil
		}
		token = lr.NextContinuationToken
		if len(res.Objects) >= maxListObjects {
			break
		}
	}
	res.NextToken = token
	return res, nil
}

// ---------------------------------------------------------------- requests

// readImportRequest decodes and checks the JSON body of a check or import.
func readImportRequest(w http.ResponseWriter, r *http.Request, forImport bool) (*ImportRequest, *loadError) {
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		return nil, newErr(http.StatusUnsupportedMediaType, "UnsupportedMediaType", "the request body must be application/json")
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxImportBody))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return nil, newErr(http.StatusRequestEntityTooLarge, "TooLarge", "the request is larger than %d bytes", maxImportBody)
		}
		return nil, newErr(http.StatusBadRequest, "BadRequest", "reading the request: %v", err)
	}
	var req ImportRequest
	if le := decodeJSON(raw, &req, "request"); le != nil {
		return nil, le
	}
	if !validBucket(req.Bucket) {
		return nil, newErr(http.StatusBadRequest, "ValidationError", "invalid bucket name")
	}
	if len(req.Keys) == 0 || len(req.Keys) > maxImportFiles {
		return nil, newErr(http.StatusBadRequest, "ValidationError", "name 1 to %d objects", maxImportFiles)
	}
	seen := map[string]bool{}
	for _, k := range req.Keys {
		switch {
		case !validKeyPart(k, false):
			return nil, newErr(http.StatusBadRequest, "ValidationError", "invalid object key %q", k)
		case !isParquetKey(k):
			return nil, newErr(http.StatusBadRequest, "ValidationError", "object %q does not end in .parquet", k)
		case seen[k]:
			return nil, newErr(http.StatusBadRequest, "ValidationError", "object %q is named twice", k)
		}
		seen[k] = true
	}
	if forImport {
		if req.SchemaID == nil {
			return nil, newErr(http.StatusBadRequest, "BadRequest", "schemaId is required")
		}
		id, err := uuid.Parse(req.LoadID)
		if err != nil || req.LoadID == "" {
			return nil, newErr(http.StatusBadRequest, "BadRequest", "loadId must be a UUID")
		}
		req.LoadID = id.String()
	}
	return &req, nil
}

// ---------------------------------------------------------------- the table

// importTarget is what checking a file needs from the table.
type importTarget struct {
	meta     table.Metadata
	sc       *iceberg.Schema
	spec     iceberg.PartitionSpec
	location string
	dataPath string
	// nm is the name mapping readers use for files without field ids: the
	// table's schema.name-mapping.default (nmPresent), or the one derived
	// from the current schema, which the import sets. nmJSON is its JSON,
	// to notice a change before the commit.
	nm        iceberg.NameMapping
	nmJSON    string
	nmPresent bool
}

func newImportTarget(meta table.Metadata) (*importTarget, error) {
	it := &importTarget{meta: meta, sc: meta.CurrentSchema(), spec: meta.PartitionSpec()}
	it.location = strings.TrimSuffix(meta.Location(), "/")
	it.dataPath = strings.TrimSuffix(meta.Properties().Get(table.WriteDataPathKey, it.location+"/data"), "/")
	if !under(it.location, it.dataPath+"/x") {
		return nil, newErr(http.StatusUnprocessableEntity, "LoadRejected", "the table writes data outside its location (write.data.path); adding files to it is not supported")
	}
	for _, f := range it.spec.Fields() {
		switch f.Transform.(type) {
		case iceberg.IdentityTransform, iceberg.YearTransform, iceberg.MonthTransform, iceberg.DayTransform, iceberg.HourTransform,
			iceberg.BucketTransform, iceberg.TruncateTransform, iceberg.VoidTransform:
		default:
			return nil, newErr(http.StatusUnprocessableEntity, "LoadRejected", "partition field %q uses the %s transform, for which a file's partition cannot be determined", f.Name, f.Transform)
		}
		if len(f.SourceIDs) > 1 {
			return nil, newErr(http.StatusUnprocessableEntity, "LoadRejected", "partition field %q has more than one source column, which adding files does not support", f.Name)
		}
		// The spec allows no transform but void on variant, geometry and
		// geography columns (they have no order, nor a hash), so a file's
		// partition cannot be determined; and iceberg-go cannot write a
		// manifest whose partition has such a void field (its value type is
		// the column's). Refused before anything is read or copied.
		if src, ok := it.sc.FindFieldByID(f.FirstSourceID()); ok {
			switch src.Type.(type) {
			case iceberg.VariantType, iceberg.GeometryType, iceberg.GeographyType:
				if _, void := f.Transform.(iceberg.VoidTransform); void {
					return nil, newErr(http.StatusUnprocessableEntity, "LoadRejected", "partition field %q is a void field of the %s column %q, for which manifests cannot be written; adding files to this table is not supported", f.Name, src.Type, src.Name)
				}
				return nil, newErr(http.StatusUnprocessableEntity, "LoadRejected", "partition field %q partitions the %s column %q, which the Iceberg spec does not allow; adding files to this table is not supported", f.Name, src.Type, src.Name)
			}
		}
	}
	if raw, ok := meta.Properties()[catalog.NameMappingProperty]; ok {
		if err := json.Unmarshal([]byte(raw), &it.nm); err != nil {
			return nil, newErr(http.StatusUnprocessableEntity, "LoadRejected", "the table's %s property is not a valid name mapping: %v", catalog.NameMappingProperty, err)
		}
		it.nmPresent = true
	} else {
		it.nm = it.sc.NameMapping()
	}
	nmJSON, err := json.Marshal(it.nm)
	if err != nil {
		return nil, err
	}
	it.nmJSON = string(nmJSON)
	return it, nil
}

// effectiveNameMapping is the JSON of the name mapping readers would use
// with meta, as newImportTarget computes it ("" if it cannot be read).
func effectiveNameMapping(meta table.Metadata) string {
	var nm iceberg.NameMapping
	if raw, ok := meta.Properties()[catalog.NameMappingProperty]; ok {
		if json.Unmarshal([]byte(raw), &nm) != nil {
			return ""
		}
	} else {
		nm = meta.CurrentSchema().NameMapping()
	}
	b, _ := json.Marshal(nm)
	return string(b)
}

// ---------------------------------------------------------------- one file

// inspected is the check of one source object.
type inspected struct {
	check  ImportFileCheck
	bucket string
	etag   string
	byName bool
	df     iceberg.DataFile
	// err is a failure that is not about the file (AIStor refused a read,
	// the cluster is unreachable): it fails an import.
	err error
}

func (in *inspected) bad(format string, a ...any) {
	in.check.Problems = append(in.check.Problems, source.Warning{Message: fmt.Sprintf(format, a...), Blocking: true})
}

// tailReader reads exactly the ranges asked for (no read-ahead) and keeps
// the longest range read that ends at the end of the object: the footer,
// which iceberg-go reads again to build the data file.
type tailReader struct {
	f    *remoteFile
	tail []byte
}

func (t *tailReader) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 || off >= t.f.size {
		return 0, io.EOF
	}
	end := min(off+int64(len(p)), t.f.size)
	data, err := t.f.fetch(off, end)
	if err != nil {
		return 0, err
	}
	n := copy(p, data)
	if end == t.f.size && len(data) > len(t.tail) {
		t.tail = data
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// oneFileIO is an iceberg-go IO that serves one source object under the
// name of its future copy, so iceberg-go builds the data file (statistics,
// partition, size) for the copy from the original's footer.
type oneFileIO struct {
	name string
	open func() *remoteFile
}

func (o oneFileIO) Open(_ context.Context, name string) (icebergio.File, error) {
	if name != o.name {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	return o.open(), nil
}

func (o oneFileIO) ReadFile(_ context.Context, name string) ([]byte, error) {
	return nil, &fs.PathError{Op: "read", Path: name, Err: errors.ErrUnsupported}
}

func (o oneFileIO) Remove(_ context.Context, name string) error {
	return &fs.PathError{Op: "remove", Path: name, Err: errors.ErrUnsupported}
}

// sourceErr turns an upstream error reading a source object into a problem
// of that file, or returns it when it is not about the file.
func (in *inspected) sourceErr(err error) {
	var ue *upstreamError
	switch {
	case errors.As(err, &ue) && ue.Status == http.StatusNotFound:
		in.bad("the object does not exist")
	case errors.As(err, &ue) && ue.Status == http.StatusPreconditionFailed:
		in.bad("the object changed while it was read; check it again")
	case errors.As(err, &ue) && (ue.Status == http.StatusForbidden || ue.Status == http.StatusUnauthorized):
		in.bad("AIStor refused reading the object (needs %s)", ue.Action)
		in.err = err
	case errors.Is(err, source.ErrFormat), errors.Is(err, source.ErrLimit):
		in.bad("%s", strings.TrimPrefix(cleanMsg(err), "invalid file: "))
	default:
		in.bad("the object could not be read: %s", cleanMsg(err))
		in.err = err
	}
}

// inspect reads one object's footer and checks it against the table. dest
// is where the copy will go (its name is the built data file's path).
func (h *Handler) inspect(ctx context.Context, o *objectIO, it *importTarget, bucket, key, dest string) *inspected {
	in := &inspected{bucket: bucket, check: ImportFileCheck{Key: key, Problems: []source.Warning{}, Warnings: []source.Warning{}}}
	defer func() { in.check.OK = len(in.check.Problems) == 0 }()
	uri := "s3://" + bucket + "/" + key
	if under(it.location, uri) {
		in.bad("the object is inside this table's location, where it may already be one of the table's files; add files from outside the table")
		return in
	}
	resp, err := o.do(ctx, &aistor.ObjectRequest{Method: http.MethodHead, Bucket: bucket, Key: key}, "GetSourceObject", "s3:GetObject")
	if err != nil {
		in.sourceErr(err)
		return in
	}
	resp.Body.Close()
	size, etag := resp.ContentLength, resp.Header.Get("ETag")
	in.check.Size, in.etag = size, etag
	switch {
	case size < 12:
		in.bad("the object is too small to be a Parquet file")
		return in
	case size > maxImportFileBytes:
		in.bad("the object is larger than %d GiB, the most one server-side copy takes; add it with Spark, Trino or PyIceberg", maxImportFileBytes>>30)
		return in
	case etag == "":
		in.bad("AIStor did not return the object's ETag, which the copy needs to be sure it copies what was checked")
		return in
	}
	src := func() *remoteFile {
		return &remoteFile{o: o, ctx: ctx, bucket: bucket, key: key, size: size, etag: etag, op: "GetSourceObject", action: "s3:GetObject"}
	}
	tr := &tailReader{f: src()}
	fmeta, err := source.ReadParquetFooter(tr, size, h.sourceLimits())
	if err != nil {
		in.sourceErr(err)
		return in
	}
	in.check.Rows = fmeta.NumRows
	matchedBy, problems, warnings, v3cols := checkImportSchema(fmeta.Schema, fmeta.KeyValueMetadata(), it.sc, it.nm, it.meta.Properties())
	in.check.MatchedBy, in.byName = matchedBy, matchedBy == matchByName
	in.check.Problems = append(in.check.Problems, problems...)
	in.check.Warnings = append(in.check.Warnings, warnings...)
	if len(in.check.Problems) > 0 {
		return in
	}
	tail := tr.tail
	fio := oneFileIO{name: dest, open: func() *remoteFile {
		f := src()
		f.block, f.blockOff = tail, size-int64(len(tail))
		return f
	}}
	df, err := buildDataFile(ctx, fio, dest, it)
	if err != nil {
		var ue *upstreamError
		if errors.As(err, &ue) {
			in.sourceErr(err)
		} else {
			in.bad("%s", strings.TrimPrefix(cleanMsg(err), "error encountered during file conversion: "))
		}
		return in
	}
	if len(v3cols) > 0 {
		if df, err = v3Metrics(df, fmeta, v3cols, it.sc, it.spec, it.meta.Properties()); err != nil {
			in.bad("the file's statistics cannot be read: %s", cleanMsg(err))
			return in
		}
	}
	if df.Count() != fmeta.NumRows {
		in.bad("the file's row groups hold %d rows but its footer declares %d", df.Count(), fmeta.NumRows)
		return in
	}
	in.df = df
	in.check.Partition = partitionText(it, df)
	return in
}

// buildDataFile builds the data file entry for the copy at dest from the
// original's footer (iceberg-go's FileToDataFile: record count, size,
// column sizes, value, null and NaN counts, bounds), and the file's
// partition, which must be one: every row's partition source value maps to
// the same partition value. A partition source column that mixes nulls and
// values, or has no statistics, is refused.
func buildDataFile(ctx context.Context, fio oneFileIO, dest string, it *importTarget) (iceberg.DataFile, error) {
	props := it.meta.Properties()
	if it.spec.IsUnpartitioned() {
		return table.FileToDataFile(ctx, fio, dest, it.sc, it.spec, 0, props)
	}
	hasBucket := false
	for _, f := range it.spec.Fields() {
		if _, ok := f.Transform.(iceberg.BucketTransform); ok {
			hasBucket = true
		}
	}
	if !hasBucket {
		// iceberg-go infers order-preserving partition values from the
		// column bounds and refuses a file whose bounds map to two values.
		df, err := table.FileToDataFile(ctx, fio, dest, it.sc, it.spec, 0, props)
		if err != nil {
			return nil, err
		}
		if err := checkPartitionNulls(df, it); err != nil {
			return nil, err
		}
		return df, nil
	}
	// A bucket cannot be inferred from bounds unless the column holds one
	// value: compute every partition value from the bounds iceberg-go
	// collects, then build the entry with them (iceberg-go checks the
	// order-preserving ones against the file's statistics again).
	df0, err := table.FileToDataFile(ctx, fio, dest, it.sc, *iceberg.UnpartitionedSpec, 0, props)
	if err != nil {
		return nil, err
	}
	values := map[int]any{}
	for _, f := range it.spec.Fields() {
		if _, ok := f.Transform.(iceberg.VoidTransform); ok {
			values[f.FieldID] = nil
			continue
		}
		v, err := partitionFromBounds(df0, it, f)
		if err != nil {
			return nil, err
		}
		values[f.FieldID] = v
	}
	return table.FileToDataFileWithOptions(ctx, fio, dest, it.sc, it.spec, 0, props, table.WithFilePartitionValues(values))
}

func sourceName(it *importTarget, id int) string {
	if n, ok := it.sc.FindColumnName(id); ok {
		return n
	}
	return strconv.Itoa(id)
}

// nullState reads the null count of a partition source column: all null
// (the partition value is null), none, or an error.
func nullState(df iceberg.DataFile, it *importTarget, f iceberg.PartitionField) (allNull bool, err error) {
	src := f.FirstSourceID()
	nulls, ok := df.NullValueCounts()[src]
	if !ok {
		return false, fmt.Errorf("column %q (the source of partition field %q) has no null count in the file's statistics, so the file's partition cannot be determined", sourceName(it, src), f.Name)
	}
	switch {
	case nulls == df.Count():
		return true, nil
	case nulls > 0:
		return false, fmt.Errorf("column %q holds both nulls and values, so the file's rows belong to more than one %q partition", sourceName(it, src), f.Name)
	}
	return false, nil
}

// checkPartitionNulls checks the partition iceberg-go inferred: a null
// value only for a column that is null in every row, a value otherwise.
func checkPartitionNulls(df iceberg.DataFile, it *importTarget) error {
	part := df.Partition()
	for _, f := range it.spec.Fields() {
		if _, ok := f.Transform.(iceberg.VoidTransform); ok {
			continue
		}
		allNull, err := nullState(df, it, f)
		if err != nil {
			return err
		}
		if allNull {
			if part[f.FieldID] != nil {
				return fmt.Errorf("partition field %q: the file's statistics disagree (all null, yet a value)", f.Name)
			}
			continue
		}
		if part[f.FieldID] == nil {
			return fmt.Errorf("column %q has no minimum and maximum in the file's statistics, so the file's %q partition cannot be determined", sourceName(it, f.FirstSourceID()), f.Name)
		}
	}
	return nil
}

// partitionFromBounds computes one partition value from the column's lower
// and upper bounds; they must map to the same value (for bucket, they must
// be the same value).
func partitionFromBounds(df iceberg.DataFile, it *importTarget, f iceberg.PartitionField) (any, error) {
	allNull, err := nullState(df, it, f)
	if err != nil || allNull {
		return nil, err
	}
	src := f.FirstSourceID()
	field, ok := it.sc.FindFieldByID(src)
	if !ok {
		return nil, fmt.Errorf("partition field %q has no source column in the current schema", f.Name)
	}
	lo, okLo := df.LowerBoundValues()[src]
	hi, okHi := df.UpperBoundValues()[src]
	if !okLo || !okHi {
		return nil, fmt.Errorf("column %q has no minimum and maximum in the file's statistics, so the file's %q partition cannot be determined", field.Name, f.Name)
	}
	apply := func(raw []byte) (iceberg.Literal, error) {
		lit, err := iceberg.LiteralFromBytes(field.Type, raw)
		if err != nil {
			return nil, fmt.Errorf("column %q: unreadable bound: %w", field.Name, err)
		}
		out := f.Transform.Apply(iceberg.Optional[iceberg.Literal]{Valid: true, Val: lit})
		if !out.Valid {
			return nil, fmt.Errorf("partition field %q: the %s transform gives no value", f.Name, f.Transform)
		}
		return out.Val, nil
	}
	if _, isBucket := f.Transform.(iceberg.BucketTransform); isBucket && !bytes.Equal(lo, hi) {
		return nil, fmt.Errorf("column %q holds more than one value, so the file's rows may belong to several %q buckets", field.Name, f.Name)
	}
	lv, err := apply(lo)
	if err != nil {
		return nil, err
	}
	hv, err := apply(hi)
	if err != nil {
		return nil, err
	}
	if !lv.Equals(hv) {
		return nil, fmt.Errorf("column %q spans more than one %q partition (from %s to %s)", field.Name, f.Name,
			f.Transform.ToHumanString(f.Transform.ResultType(field.Type), lv.Any()), f.Transform.ToHumanString(f.Transform.ResultType(field.Type), hv.Any()))
	}
	return lv.Any(), nil
}

// partitionText renders a data file's partition for people.
func partitionText(it *importTarget, df iceberg.DataFile) map[string]*string {
	if it.spec.IsUnpartitioned() {
		return nil
	}
	part := df.Partition()
	out := map[string]*string{}
	for _, f := range it.spec.Fields() {
		v := part[f.FieldID]
		if v == nil {
			out[f.Name] = nil
			continue
		}
		var s string
		if src, ok := it.sc.FindFieldByID(f.FirstSourceID()); ok {
			s = f.Transform.ToHumanString(f.Transform.ResultType(src.Type), v)
		} else {
			s = fmt.Sprint(v)
		}
		out[f.Name] = &s
	}
	return out
}

// inspectAll checks every object, importParallel at a time, in key order.
func (h *Handler) inspectAll(ctx context.Context, o *objectIO, it *importTarget, bucket string, keys, dests []string) []*inspected {
	out := make([]*inspected, len(keys))
	sem := make(chan struct{}, importParallel)
	var wg sync.WaitGroup
	for i, k := range keys {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			out[i] = h.inspect(ctx, o, it, bucket, k, dests[i])
		}()
	}
	wg.Wait()
	return out
}

// copyNames names the copies: <data>/import/<load-id>/<object name>, the
// name reduced to letters, digits, '.', '_' and '-', unique in the load.
func copyNames(dataPath, loadID string, keys []string) []string {
	out := make([]string, len(keys))
	used := map[string]bool{}
	for i, k := range keys {
		base := path.Base(k)
		base = base[:len(base)-len(".parquet")]
		var b strings.Builder
		for _, r := range base {
			if r < 0x80 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-') {
				b.WriteRune(r)
			} else {
				b.WriteByte('_')
			}
		}
		name := strings.Trim(b.String(), ".")
		if len(name) > 200 {
			name = name[:200]
		}
		if name == "" {
			name = "file"
		}
		cand := name
		for n := 2; used[strings.ToLower(cand)]; n++ {
			cand = name + "-" + strconv.Itoa(n)
		}
		used[strings.ToLower(cand)] = true
		out[i] = dataPath + "/import/" + loadID + "/" + cand + ".parquet"
	}
	return out
}

// ---------------------------------------------------------------- check

func (h *Handler) importCheck(w http.ResponseWriter, r *http.Request) {
	if h.disabled(w) {
		return
	}
	t, le := h.target(r, true)
	if le != nil {
		le.write(w)
		return
	}
	req, le := readImportRequest(w, r, false)
	if le != nil {
		le.write(w)
		return
	}
	res, err := h.runImportCheck(r, t, req)
	if err != nil {
		classify(err).write(w)
		return
	}
	writeJSON(w, res)
}

func (h *Handler) runImportCheck(r *http.Request, t *target, req *ImportRequest) (*ImportCheckResponse, error) {
	ctx := r.Context()
	o := newObjectIO(t.client, h.sender(r, t.cluster), h.requestID(r), 0)
	tbl, err := h.catalogFor(r, t, o, false).LoadTable(ctx, nil)
	if err != nil {
		return nil, err
	}
	meta := tbl.Metadata()
	it, err := newImportTarget(meta)
	if err != nil {
		return nil, err
	}
	// The copies' names are not known before the import; any name under the
	// data location builds the same entries.
	dests := copyNames(it.dataPath, "check", req.Keys)
	files := h.inspectAll(ctx, o, it, req.Bucket, req.Keys, dests)
	res := &ImportCheckResponse{SchemaID: it.sc.ID, FormatVersion: meta.FormatVersion(), Partitioned: !it.spec.IsUnpartitioned(), Files: make([]ImportFileCheck, len(files)), OK: true}
	byName := false
	for i, f := range files {
		res.Files[i] = f.check
		res.OK = res.OK && f.check.OK
		byName = byName || (f.byName && f.check.OK)
	}
	if byName {
		res.NameMapping = "set"
		if it.nmPresent {
			res.NameMapping = "present"
		}
	}
	return res, nil
}

// ---------------------------------------------------------------- import

func (h *Handler) importFiles(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	if h.disabled(w) {
		return
	}
	t, le := h.target(r, true)
	if le != nil {
		le.write(w)
		return
	}
	ev := &catalog.AuditEvent{Operation: "ImportParquetFiles", Action: "s3tables:UpdateTable", ARN: tableARN(t.params, "")}
	req, le := readImportRequest(w, r, true)
	if le != nil {
		h.audit(r, t, ev, start, le.status, le.msg)
		le.write(w)
		return
	}
	user := ""
	if h.User != nil {
		user = h.User(r)
	}
	release, le := h.lim.acquire(user, time.Now())
	if le != nil {
		h.audit(r, t, ev, start, le.status, le.msg)
		le.write(w)
		return
	}
	defer release()
	deadline := start.Add(h.Config.Timeout)
	ctx, cancel := context.WithDeadline(r.Context(), deadline)
	defer cancel()
	// Copies of large files take a while: the response may come late.
	_ = http.NewResponseController(w).SetWriteDeadline(deadline.Add(time.Minute))

	j := &job{h: h, r: r.WithContext(ctx), t: t, ev: ev}
	res, err := j.runImport(ctx, req)
	if err != nil {
		e := classify(err)
		if j.remaining > 0 {
			e.msg += fmt.Sprintf(". %d file(s) already written (copies and metadata) could not be removed (deleting needs s3:DeleteObject); no snapshot references them, and AIStor's unreferenced-file removal will delete them", j.remaining)
		}
		if j.unknown {
			e.msg += ". The commit's outcome is unknown: check the table's snapshots for load id " + j.loadID + " before adding the files again"
		}
		h.audit(r, t, ev, start, e.status, e.msg)
		e.write(w)
		return
	}
	h.audit(r, t, ev, start, http.StatusOK, "")
	writeJSON(w, res)
}

// runImport checks the files, copies them and commits one append.
func (j *job) runImport(ctx context.Context, req *ImportRequest) (res *Result, err error) {
	h := j.h
	j.loadID = req.LoadID
	j.param("loadId", j.loadID)
	j.param("format", "parquet")
	j.param("bucket", req.Bucket)
	j.param("files", strconv.Itoa(len(req.Keys)))

	j.io = newObjectIO(j.t.client, h.sender(j.r, j.t.cluster), h.requestID(j.r), 0)
	j.cat = h.catalogFor(j.r, j.t, j.io, true)
	tbl, err := j.cat.LoadTable(ctx, nil)
	if err != nil {
		return nil, err
	}
	meta := tbl.Metadata()
	j.ev.ARN = tableARN(j.t.params, meta.TableUUID().String())
	if s := findLoad(meta, j.loadID); s != nil {
		res := replayed(s, j.loadID)
		res.Warnings = []source.Warning{{Message: "these files were already added (snapshot " + strconv.FormatInt(s.SnapshotID, 10) + "); nothing was copied again"}}
		res.BytesRead = res.BytesWritten
		return res, nil
	}
	sc := meta.CurrentSchema()
	if *req.SchemaID != sc.ID {
		return nil, newErr(http.StatusConflict, "SchemaChanged", "the table's schema changed since the check (schema %d, now %d); check the files again", *req.SchemaID, sc.ID)
	}
	it, err := newImportTarget(meta)
	if err != nil {
		return nil, err
	}
	j.io.dataPath = it.dataPath
	schemaID, specID := sc.ID, meta.DefaultPartitionSpec()
	j.cat.schemaID, j.cat.specID = &schemaID, &specID

	// 1. Check every file again (the check the user saw may be stale).
	dests := copyNames(it.dataPath, j.loadID, req.Keys)
	files := h.inspectAll(ctx, j.io, it, req.Bucket, req.Keys, dests)
	var failed []ImportFileCheck
	for _, f := range files {
		if f.err != nil {
			return nil, f.err
		}
		if !f.check.OK {
			failed = append(failed, f.check)
		}
	}
	if len(failed) > 0 {
		first := failed[0]
		msg := first.Problems[0].Message
		if c := first.Problems[0].Column; c != "" {
			msg = "column " + strconv.Quote(c) + " " + msg
		}
		return nil, &loadError{status: http.StatusUnprocessableEntity, typ: "LoadRejected",
			msg: fmt.Sprintf("%d of %d files cannot be added (%s: %s); nothing was copied", len(failed), len(files), first.Key, msg), details: ImportProblemsBody{Files: failed}}
	}

	// 2. Copy, then commit; remove the copies if nothing was committed.
	defer func() {
		if err == nil {
			return
		}
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		if !j.unknown {
			j.remaining = j.io.cleanup(cctx)
		}
	}()
	if err := j.copyAll(ctx, files, dests); err != nil {
		return nil, err
	}
	dfs := make([]iceberg.DataFile, len(files))
	byName := false
	var rows, size int64
	res = &Result{LoadID: j.loadID, Warnings: []source.Warning{}}
	for i, f := range files {
		dfs[i] = f.df
		byName = byName || f.byName
		rows += f.df.Count()
		size += f.check.Size
		res.Imported = append(res.Imported, ImportedFile{Source: "s3://" + req.Bucket + "/" + f.check.Key, Path: dests[i], Rows: f.df.Count()})
		for _, w := range f.check.Warnings {
			w.Column = strings.TrimPrefix(path.Base(f.check.Key)+": "+w.Column, ": ")
			res.Warnings = append(res.Warnings, w)
		}
	}
	j.nameMapping = byName
	if byName {
		want := it.nmJSON
		j.precommit = func(m table.Metadata) error {
			if effectiveNameMapping(m) != want {
				return newErr(http.StatusConflict, "SchemaChanged", "the table's name mapping changed during the import; nothing was added, check the files again")
			}
			return nil
		}
	}
	j.summary = map[string]string{SummaryImport: "parquet"}
	j.param("rows", strconv.FormatInt(rows, 10))
	j.param("bytesIn", strconv.FormatInt(size, 10))
	snap, err := j.commit(ctx, tbl, dfs)
	if err != nil {
		return nil, err
	}
	j.param("snapshotId", strconv.FormatInt(snap.SnapshotID, 10))
	res.SnapshotID, res.Rows, res.DataFiles, res.BytesRead, res.BytesWritten = snap.SnapshotID, rows, len(dfs), size, size
	if byName && !it.nmPresent {
		res.NameMappingSet = true
		j.param("nameMappingSet", "true")
	}
	return res, nil
}

// copyAll copies every checked file to its name under the data location,
// importParallel at a time; the first failure stops the others.
func (j *job) copyAll(ctx context.Context, files []*inspected, dests []string) error {
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	sem := make(chan struct{}, importParallel)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var first error
	for i, f := range files {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			if cctx.Err() != nil {
				return
			}
			if err := j.io.copyObject(cctx, f.bucket, f.check.Key, f.etag, dests[i], f.check.Size); err != nil {
				mu.Lock()
				if first == nil {
					first = err
				}
				mu.Unlock()
				cancel()
			}
		}()
	}
	wg.Wait()
	if first == nil && ctx.Err() != nil {
		first = ctx.Err()
	}
	return first
}

// copyObject copies s3://srcBucket/srcKey, as long as its ETag is still
// etag, to name (under the table location) with a server-side CopyObject,
// and checks the copy's size. The copy is recorded for cleanup.
func (o *objectIO) copyObject(ctx context.Context, srcBucket, srcKey, etag, name string, size int64) error {
	b, k, err := o.split(name)
	if err != nil {
		return err
	}
	h := http.Header{"X-Amz-Copy-Source": {aistor.CopySource(srcBucket, srcKey)}, "X-Amz-Copy-Source-If-Match": {etag}}
	resp, err := o.do(ctx, &aistor.ObjectRequest{Method: http.MethodPut, Bucket: b, Key: k, Header: h}, "CopyObject", "s3tables:PutTableData")
	if err != nil {
		var ue *upstreamError
		if errors.As(err, &ue) && ue.Status == http.StatusPreconditionFailed {
			return newErr(http.StatusConflict, "SourceChanged", "s3://%s/%s changed after it was checked; nothing was added, check the files again", srcBucket, srcKey)
		}
		return err
	}
	// S3 may report a failed copy inside a 200 response.
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	if bytes.Contains(raw, []byte("<Error>")) {
		return fmt.Errorf("copying s3://%s/%s failed: %s", srcBucket, srcKey, strings.TrimSpace(string(raw)))
	}
	o.mu.Lock()
	o.written = append(o.written, name)
	o.putBytes += size
	o.mu.Unlock()
	hr, err := o.do(ctx, &aistor.ObjectRequest{Method: http.MethodHead, Bucket: b, Key: k}, "HeadObject", "s3tables:GetTableData")
	if err != nil {
		return err
	}
	hr.Body.Close()
	if hr.ContentLength != size {
		return fmt.Errorf("the copy of s3://%s/%s has %d bytes, the original %d", srcBucket, srcKey, hr.ContentLength, size)
	}
	return nil
}
