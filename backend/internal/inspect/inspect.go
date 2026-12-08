// Package inspect reads a table snapshot's manifests (Avro container files
// in object storage) and summarises them like Iceberg's metadata tables:
// manifests, data and delete files, partitions, and per-column statistics
// aggregated from the data files' column metrics.
//
// Every object read is restricted to paths under the table's own location,
// and is fetched with the caller's own credentials (the fetch function), so
// a user only sees what their policy lets them read.
package inspect

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/iskorotkov/avro/v2"
	"github.com/iskorotkov/avro/v2/ocf"
)

// avroAPI bounds what a (possibly hostile) manifest can make the decoder
// allocate: without these limits a declared block count is trusted as is.
var avroAPI = avro.Config{
	MaxByteSliceSize:  8 << 20,
	MaxSliceAllocSize: 1 << 20,
	MaxMapAllocSize:   1 << 20,
}.Freeze()

// Fetch reads an object given as bucket and key.
type Fetch func(ctx context.Context, bucket, key string) ([]byte, error)

// Limits bound the work for one inspection.
type Limits struct {
	MaxManifests   int // manifests read
	MaxEntries     int // manifest entries (files) scanned
	MaxFiles       int // files returned
	MaxPartitions  int // partitions returned
	MaxObjectBytes int // per manifest / manifest list
	Concurrency    int
}

// Iceberg writers aim for 8 MiB manifests; 32 MiB leaves room for unusual
// tables while bounding the memory one decode can take.
var DefaultLimits = Limits{MaxManifests: 2000, MaxEntries: 2_000_000, MaxFiles: 1000, MaxPartitions: 2000, MaxObjectBytes: 32 << 20, Concurrency: 8}

// decodeSlots bounds how many manifests the whole process holds and decodes
// at once, whatever the number of concurrent inspections: a decoded manifest
// takes several times its size in memory.
var decodeSlots = make(chan struct{}, 8)

// Result is the inspection of one snapshot.
type Result struct {
	SnapshotID     string      `json:"snapshotId"`
	ManifestList   string      `json:"manifestList"`
	Summary        Summary     `json:"summary"`
	Manifests      []Manifest  `json:"manifests"`
	Files          []File      `json:"files"`
	Partitions     []Partition `json:"partitions"`
	Columns        []Column    `json:"columns"`
	Truncated      bool        `json:"truncated"`
	FilesTruncated bool        `json:"filesTruncated"`
}

type Summary struct {
	Manifests       int `json:"manifests"`
	DataManifests   int `json:"dataManifests"`
	DeleteManifests int `json:"deleteManifests"`
	DataFiles       int `json:"dataFiles"`
	// PositionDeletes counts position delete files (deletion vectors excluded).
	PositionDeletes int `json:"positionDeleteFiles"`
	EqualityDeletes int `json:"equalityDeleteFiles"`
	// DeletionVectors counts v3 deletion vectors (one per referenced data
	// file); several of them usually share one Puffin file.
	DeletionVectors int   `json:"deletionVectors"`
	PuffinFiles     int   `json:"puffinFiles"`
	Records         int64 `json:"records"`
	// DeletedRecords is the record count of all delete files and deletion
	// vectors; the three counters below split it by kind.
	DeletedRecords        int64 `json:"deleteFileRecords"`
	PositionDeleteRecords int64 `json:"positionDeleteRecords"`
	EqualityDeleteRecords int64 `json:"equalityDeleteRecords"`
	DVRecords             int64 `json:"deletionVectorRecords"`
	// LiveRecords estimates the rows a reader sees: data records minus the
	// rows removed by position deletes and deletion vectors (position deletes
	// of a data file that also has a deletion vector are not counted twice).
	// Equality deletes cannot be netted without reading data, so with any of
	// them LiveRecordsUpperBound is set and LiveRecords is "at most".
	LiveRecords           int64 `json:"liveRecords"`
	LiveRecordsUpperBound bool  `json:"liveRecordsUpperBound"`
	DataSize              int64 `json:"dataSize"`
	// DeleteSize is the size of position and equality delete files plus the
	// blob size (content_size_in_bytes) of each deletion vector.
	DeleteSize        int64 `json:"deleteSize"`
	EntriesScanned    int   `json:"entriesScanned"`
	ManifestsScanned  int   `json:"manifestsScanned"`
	FilesWithoutStats int   `json:"filesWithoutStats"`
	// KeyMetadataFiles counts data and delete files (and deletion vectors)
	// that carry encryption key_metadata.
	KeyMetadataFiles int `json:"filesWithKeyMetadata,omitempty"`
}

type Manifest struct {
	Path            string `json:"path"`
	Content         string `json:"content"` // data | deletes
	SpecID          int    `json:"specId"`
	Length          int64  `json:"length"`
	AddedSnapshotID string `json:"addedSnapshotId,omitempty"`
	AddedFiles      int64  `json:"addedFiles"`
	ExistingFiles   int64  `json:"existingFiles"`
	DeletedFiles    int64  `json:"deletedFiles"`
	AddedRows       int64  `json:"addedRows"`
	ExistingRows    int64  `json:"existingRows"`
	DeletedRows     int64  `json:"deletedRows"`
	SequenceNumber  int64  `json:"sequenceNumber"`
	// FirstRowID is the v3 row-lineage base of a data manifest (manifest
	// list field 520); null for delete manifests and pre-v3 snapshots.
	FirstRowID *int64 `json:"firstRowId,omitempty"`
	// KeyMetadataSize is the length of the manifest's encryption
	// key_metadata (manifest list field 519); the bytes are never returned.
	KeyMetadataSize int `json:"keyMetadataSize,omitempty"`
}

// PartitionValue is one partition field's value, in spec order.
type PartitionValue struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type File struct {
	Path      string           `json:"path"`
	Content   string           `json:"content"` // data | position-deletes | equality-deletes | deletion-vector
	Format    string           `json:"format"`
	SpecID    int              `json:"specId"`
	Partition []PartitionValue `json:"partition,omitempty"`
	Records   int64            `json:"records"`
	Size      int64            `json:"size"`   // the whole file (a Puffin file may hold many deletion vectors)
	Status    string           `json:"status"` // added | existing
	Sequence  int64            `json:"sequenceNumber,omitempty"`
	// FileSequence is the sequence number of the snapshot that wrote the file.
	FileSequence int64 `json:"fileSequenceNumber,omitempty"`
	// ReferencedDataFile: the data file a deletion vector (or a single-file
	// position delete file) applies to.
	ReferencedDataFile string `json:"referencedDataFile,omitempty"`
	// ContentOffset and ContentSize locate a deletion vector's blob in its Puffin file.
	ContentOffset *int64 `json:"contentOffset,omitempty"`
	ContentSize   *int64 `json:"contentSizeInBytes,omitempty"`
	// EqualityIDs are the field ids an equality delete file matches on.
	EqualityIDs []int `json:"equalityIds,omitempty"`
	// FirstRowID is a v3 data file's first _row_id; FirstRowIDInherited
	// marks a value assigned from the manifest's first_row_id at read time.
	FirstRowID          *int64 `json:"firstRowId,omitempty"`
	FirstRowIDInherited bool   `json:"firstRowIdInherited,omitempty"`
	// KeyMetadataSize is the length of the file's encryption key_metadata
	// (field 131). The bytes themselves are opaque and never returned.
	KeyMetadataSize int `json:"keyMetadataSize,omitempty"`
}

type Partition struct {
	SpecID      int              `json:"specId"`
	Values      []PartitionValue `json:"values"`
	Records     int64            `json:"records"`
	Files       int              `json:"files"`
	Size        int64            `json:"size"`
	DeleteFiles int              `json:"deleteFiles"`
}

type Column struct {
	ID            int    `json:"id"`
	Path          string `json:"path"`
	Type          string `json:"type"`
	ValueCount    *int64 `json:"valueCount,omitempty"`
	NullCount     *int64 `json:"nullCount,omitempty"`
	NaNCount      *int64 `json:"nanCount,omitempty"`
	Lower         string `json:"lower,omitempty"`
	Upper         string `json:"upper,omitempty"`
	Size          *int64 `json:"size,omitempty"`
	FilesWithStat int    `json:"filesWithStats"`
	// BoundsTruncated: writers truncate string/binary bounds (16 characters
	// by default), so lower/upper are prefixes rather than exact values.
	BoundsTruncated bool `json:"boundsTruncated,omitempty"`
	// BBox: geometry/geography bounds, the box covering every file's
	// bounding box (Lower and Upper are its corners as WKT points).
	BBox *BBox `json:"bbox,omitempty"`
	// VariantBounds: variant bounds per normalized JSON path (Lower and
	// Upper summarise the first few).
	VariantBounds []VariantBound `json:"variantBounds,omitempty"`
}

// ---------------------------------------------------------------- metadata

type tableMeta struct {
	Location        string       `json:"location"`
	CurrentSnapshot json.Number  `json:"current-snapshot-id"`
	CurrentSchemaID int          `json:"current-schema-id"`
	Schemas         []schemaJSON `json:"schemas"`
	Specs           []struct {
		SpecID int             `json:"spec-id"`
		Fields []specFieldJSON `json:"fields"`
	} `json:"partition-specs"`
	Snapshots []struct {
		ID           json.Number `json:"snapshot-id"`
		ManifestList string      `json:"manifest-list"`
		SchemaID     *int        `json:"schema-id"`
	} `json:"snapshots"`
}

// specFieldJSON is a partition field. Format v3 multi-argument transforms
// write source-ids instead of source-id (spec: "For partition fields with a
// transform with a single argument, only source-id is written. In case of a
// multi-argument transform, only source-ids is written.").
type specFieldJSON struct {
	Name      string `json:"name"`
	Transform string `json:"transform"`
	SourceID  *int   `json:"source-id"`
	SourceIDs []int  `json:"source-ids"`
}

// Sources returns the field's source column ids, whichever key holds them.
func (f specFieldJSON) Sources() []int {
	if f.SourceID != nil {
		return []int{*f.SourceID}
	}
	return f.SourceIDs
}

type schemaJSON struct {
	SchemaID int         `json:"schema-id"`
	Fields   []fieldJSON `json:"fields"`
}

type fieldJSON struct {
	ID   int             `json:"id"`
	Name string          `json:"name"`
	Type json.RawMessage `json:"type"`
}

type colInfo struct {
	path string
	typ  string // primitive type, or "" for nested containers
}

// columns maps field id → path and primitive type (struct leaves, list
// elements and map keys/values included).
func columns(fields []fieldJSON, prefix string, out map[int]colInfo) {
	for _, f := range fields {
		p := f.Name
		if prefix != "" {
			p = prefix + "." + f.Name
		}
		addType(f.ID, p, f.Type, out)
	}
}

func addType(id int, path string, raw json.RawMessage, out map[int]colInfo) {
	var prim string
	if json.Unmarshal(raw, &prim) == nil {
		out[id] = colInfo{path: path, typ: prim}
		return
	}
	var t struct {
		Type      string          `json:"type"`
		Fields    []fieldJSON     `json:"fields"`
		ElementID int             `json:"element-id"`
		Element   json.RawMessage `json:"element"`
		KeyID     int             `json:"key-id"`
		Key       json.RawMessage `json:"key"`
		ValueID   int             `json:"value-id"`
		Value     json.RawMessage `json:"value"`
	}
	_ = json.Unmarshal(raw, &t)
	out[id] = colInfo{path: path}
	switch t.Type {
	case "struct":
		columns(t.Fields, path, out)
	case "list":
		addType(t.ElementID, path+".element", t.Element, out)
	case "map":
		addType(t.KeyID, path+".key", t.Key, out)
		addType(t.ValueID, path+".value", t.Value, out)
	}
}

// ErrNoSnapshot means the table (or the requested snapshot) has no data yet.
var ErrNoSnapshot = errors.New("the table has no snapshot")

// ErrOutsideTable means metadata points outside the table's location.
var ErrOutsideTable = errors.New("a manifest path is outside the table location")

// SplitS3 splits s3://bucket/key (also s3a/s3n).
func SplitS3(uri string) (bucket, key string, ok bool) {
	for _, p := range []string{"s3://", "s3a://", "s3n://"} {
		if rest, found := strings.CutPrefix(uri, p); found {
			b, k, ok := strings.Cut(rest, "/")
			return b, k, ok && b != "" && k != ""
		}
	}
	return "", "", false
}

// under reports whether path lies within the table location.
func under(location, path string) bool {
	lb, lk, ok1 := SplitS3(strings.TrimSuffix(location, "/") + "/x")
	pb, pk, ok2 := SplitS3(path)
	if !ok1 || !ok2 || lb != pb {
		return false
	}
	prefix := strings.TrimSuffix(lk, "x")
	return strings.HasPrefix(pk, prefix) && !strings.Contains(pk, "/../")
}

// ---------------------------------------------------------------- avro helpers

// unwrap resolves Avro union values, which the generic decoder returns as
// {"<branch type>": value}.
func unwrap(v any) any {
	m, ok := v.(map[string]any)
	if !ok || len(m) != 1 {
		return v
	}
	for k, x := range m {
		base := k
		if i := strings.IndexByte(k, '.'); i >= 0 {
			base = k[:i]
		}
		switch base {
		case "array", "map", "int", "long", "string", "bytes", "boolean", "float", "double", "fixed", "null":
			return x
		}
	}
	return v
}

func num(v any) int64 {
	switch x := unwrap(v).(type) {
	case int:
		return int64(x)
	case int32:
		return int64(x)
	case int64:
		return x
	case float64:
		return int64(x)
	}
	return 0
}

// optNum is num for optional fields: ok is false when the value is null or absent.
func optNum(v any) (int64, bool) {
	switch unwrap(v).(type) {
	case int, int32, int64, float64:
		return num(v), true
	}
	return 0, false
}

// bytesLen is the length of an optional binary field (0 when null or absent).
func bytesLen(v any) int {
	if b, ok := unwrap(v).([]byte); ok {
		return len(b)
	}
	return 0
}

func optPtr(v any) *int64 {
	if n, ok := optNum(v); ok {
		return &n
	}
	return nil
}

// kv decodes Iceberg's map<int, T> encoding: an array of {key, value} records.
func kv(v any) map[int]any {
	out := map[int]any{}
	switch x := unwrap(v).(type) {
	case []any:
		for _, e := range x {
			if r, ok := e.(map[string]any); ok {
				out[int(num(r["key"]))] = unwrap(r["value"])
			}
		}
	case map[string]any: // a real Avro map (string keys)
		for k, val := range x {
			var id int
			if _, err := fmt.Sscan(k, &id); err == nil {
				out[id] = unwrap(val)
			}
		}
	}
	return out
}

func records(ctx context.Context, fetch Fetch, uri string, lim Limits) ([]map[string]any, map[string][]byte, error) {
	b, k, ok := SplitS3(uri)
	if !ok {
		return nil, nil, fmt.Errorf("unsupported path %q", uri)
	}
	select {
	case decodeSlots <- struct{}{}:
		defer func() { <-decodeSlots }()
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
	raw, err := fetch(ctx, b, k)
	if err != nil {
		return nil, nil, err
	}
	if len(raw) > lim.MaxObjectBytes {
		return nil, nil, fmt.Errorf("%s is larger than %d bytes", uri, lim.MaxObjectBytes)
	}
	dec, err := ocf.NewDecoder(bytes.NewReader(trimTrailing(raw)), ocf.WithDecoderConfig(avroAPI))
	if err != nil {
		return nil, nil, fmt.Errorf("read %s: %w", uri, err)
	}
	var out []map[string]any
	for n := 0; dec.HasNext(); n++ {
		if n%1024 == 0 && ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		var v any
		if err := dec.Decode(&v); err != nil {
			return nil, nil, fmt.Errorf("decode %s: %w", uri, err)
		}
		if m, ok := v.(map[string]any); ok {
			out = append(out, m)
		}
	}
	if err := dec.Error(); err != nil {
		return nil, nil, fmt.Errorf("decode %s: %w", uri, err)
	}
	return out, dec.Metadata(), nil
}

// ---------------------------------------------------------------- inspection

type colAgg struct {
	values, nulls, nans, size int64
	hasV, hasN, hasNaN, hasS  bool
	lower, upper              *Value
	files                     int
	truncated                 bool
	geo                       *geoAgg    // geometry / geography
	variant                   variantAgg // variant
}

// Inspect summarises snapshot (empty = current) of a table given its
// LoadTable response.
func Inspect(ctx context.Context, loadResult []byte, snapshot string, fetch Fetch, lim Limits) (*Result, error) {
	var lr struct {
		Metadata tableMeta `json:"metadata"`
	}
	dec := json.NewDecoder(bytes.NewReader(loadResult))
	dec.UseNumber()
	if err := dec.Decode(&lr); err != nil {
		return nil, fmt.Errorf("table metadata: %w", err)
	}
	md := lr.Metadata
	if snapshot == "" {
		snapshot = md.CurrentSnapshot.String()
	}
	if snapshot == "" || snapshot == "-1" {
		return nil, ErrNoSnapshot
	}
	var manifestList string
	schemaID := md.CurrentSchemaID
	for _, s := range md.Snapshots {
		if s.ID.String() == snapshot {
			manifestList = s.ManifestList
			if s.SchemaID != nil {
				schemaID = *s.SchemaID
			}
		}
	}
	if manifestList == "" {
		return nil, fmt.Errorf("%w %s", ErrNoSnapshot, snapshot)
	}
	if !under(md.Location, manifestList) {
		return nil, ErrOutsideTable
	}

	// Field id → path/type: the snapshot's schema first, then older/newer ones.
	cols := map[int]colInfo{}
	var order []int
	for _, s := range md.Schemas {
		if s.SchemaID == schemaID {
			columns(s.Fields, "", cols)
		}
	}
	for id := range cols {
		order = append(order, id)
	}
	for _, s := range md.Schemas {
		extra := map[int]colInfo{}
		columns(s.Fields, "", extra)
		for id, c := range extra {
			if _, ok := cols[id]; !ok {
				cols[id] = c
			}
		}
	}
	type specField struct{ name, transform, source string }
	specs := map[int][]specField{}
	for _, sp := range md.Specs {
		for _, f := range sp.Fields {
			// The value of a multi-argument transform is shown as is: its
			// type is not one of the source columns' types.
			var source string
			if ids := f.Sources(); len(ids) == 1 {
				source = cols[ids[0]].typ
			}
			specs[sp.SpecID] = append(specs[sp.SpecID], specField{f.Name, f.Transform, source})
		}
	}

	res := &Result{SnapshotID: snapshot, ManifestList: manifestList, Manifests: []Manifest{}, Files: []File{}, Partitions: []Partition{}, Columns: []Column{}}
	mlist, _, err := records(ctx, fetch, manifestList, lim)
	if err != nil {
		return nil, err
	}
	for _, m := range mlist {
		content := "data"
		if num(m["content"]) == 1 {
			content = "deletes"
		}
		mf := Manifest{
			Path: fmt.Sprint(unwrap(m["manifest_path"])), Content: content, SpecID: int(num(m["partition_spec_id"])), Length: num(m["manifest_length"]),
			AddedFiles: num(m["added_files_count"]) + num(m["added_data_files_count"]), ExistingFiles: num(m["existing_files_count"]) + num(m["existing_data_files_count"]),
			DeletedFiles: num(m["deleted_files_count"]) + num(m["deleted_data_files_count"]), AddedRows: num(m["added_rows_count"]), ExistingRows: num(m["existing_rows_count"]),
			DeletedRows: num(m["deleted_rows_count"]), SequenceNumber: num(m["sequence_number"]), FirstRowID: optPtr(m["first_row_id"]),
			KeyMetadataSize: bytesLen(m["key_metadata"]),
		}
		if id := unwrap(m["added_snapshot_id"]); id != nil {
			mf.AddedSnapshotID = fmt.Sprint(id)
		}
		if !under(md.Location, mf.Path) {
			return nil, ErrOutsideTable
		}
		res.Manifests = append(res.Manifests, mf)
		if content == "data" {
			res.Summary.DataManifests++
		} else {
			res.Summary.DeleteManifests++
		}
	}
	res.Summary.Manifests = len(res.Manifests)

	toRead := res.Manifests
	if len(toRead) > lim.MaxManifests {
		toRead, res.Truncated = toRead[:lim.MaxManifests], true
	}

	// Stop the remaining reads at the first error or once the entry budget is spent.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		mu       sync.Mutex
		firstErr error
		aggs     = map[int]*colAgg{}
		parts    = map[string]*Partition{}
		entries  int
		files    []File
		puffins  = map[string]bool{}
		dvFiles  = map[string]bool{}  // data files that have a deletion vector
		posByRef = map[string]int64{} // position delete records per referenced data file
		posOther int64                // position delete records without a referenced data file
	)
	sem := make(chan struct{}, max(1, lim.Concurrency))
	var wg sync.WaitGroup
	for _, mf := range toRead {
		wg.Add(1)
		go func(mf Manifest) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if ctx.Err() != nil {
				return
			}
			rows, _, err := records(ctx, fetch, mf.Path, lim)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if firstErr == nil && !(errors.Is(err, context.Canceled) && res.Truncated) {
					firstErr = err
					cancel()
				}
				return
			}
			res.Summary.ManifestsScanned++
			// v3 first_row_id inheritance: a data file without one gets the
			// manifest's first_row_id plus the records of the preceding data
			// files that had none (deleted entries included, as in the spec).
			var inherited int64
			for _, e := range rows {
				df, _ := unwrap(e["data_file"]).(map[string]any)
				var firstRowID *int64
				fromManifest := false
				if df != nil && num(df["content"]) == 0 {
					firstRowID = optPtr(df["first_row_id"])
					if firstRowID == nil && mf.FirstRowID != nil {
						firstRowID, fromManifest = ptr(*mf.FirstRowID+inherited), true
						inherited += num(df["record_count"])
					}
				}
				if num(e["status"]) == 2 { // deleted in this snapshot
					continue
				}
				if entries >= lim.MaxEntries {
					res.Truncated = true
					cancel()
					return
				}
				entries++
				if df == nil {
					continue
				}
				f := fileOf(md.Location, mf, e, df)
				f.FirstRowID, f.FirstRowIDInherited = firstRowID, fromManifest
				if pv, ok := unwrap(df["partition"]).(map[string]any); ok && len(specs[mf.SpecID]) > 0 {
					for _, sf := range specs[mf.SpecID] {
						f.Partition = append(f.Partition, PartitionValue{sf.name, FormatPartition(sf.transform, sf.source, pv[sf.name])})
					}
				}
				key := fmt.Sprintf("%d|%s", mf.SpecID, partKey(f.Partition))
				p := parts[key]
				if p == nil {
					p = &Partition{SpecID: mf.SpecID, Values: f.Partition}
					if p.Values == nil {
						p.Values = []PartitionValue{}
					}
					parts[key] = p
				}
				s := &res.Summary
				if f.KeyMetadataSize > 0 {
					s.KeyMetadataFiles++
				}
				if f.Content == "data" {
					p.Files++
					p.Records += f.Records
					p.Size += f.Size
					s.DataFiles++
					s.Records += f.Records
					s.DataSize += f.Size
					aggregate(aggs, cols, df, s)
				} else {
					p.DeleteFiles++
					s.DeletedRecords += f.Records
				}
				switch f.Content {
				case "deletion-vector":
					s.DeletionVectors++
					s.DVRecords += f.Records
					if !puffins[f.Path] {
						puffins[f.Path] = true
						s.PuffinFiles++
						if f.ContentSize == nil {
							s.DeleteSize += f.Size // no blob size: count the file once
						}
					}
					if f.ContentSize != nil {
						s.DeleteSize += *f.ContentSize
					}
					dvFiles[f.ReferencedDataFile] = true
				case "position-deletes":
					s.PositionDeletes++
					s.PositionDeleteRecords += f.Records
					s.DeleteSize += f.Size
					if f.ReferencedDataFile != "" {
						posByRef[f.ReferencedDataFile] += f.Records
					} else {
						posOther += f.Records
					}
				case "equality-deletes":
					s.EqualityDeletes++
					s.EqualityDeleteRecords += f.Records
					s.DeleteSize += f.Size
				}
				files = append(files, f)
			}
		}(mf)
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	if ctx.Err() != nil {
		res.Truncated = true
	}
	res.Summary.EntriesScanned = entries
	// Readers ignore the position deletes of a data file that has a deletion
	// vector (the vector already includes them), so they are not subtracted.
	removed := res.Summary.DVRecords + posOther
	for ref, n := range posByRef {
		if !dvFiles[ref] {
			removed += n
		}
	}
	res.Summary.LiveRecords = max(0, res.Summary.Records-removed)
	res.Summary.LiveRecordsUpperBound = res.Summary.EqualityDeletes > 0

	sort.Slice(files, func(i, j int) bool {
		a, b := files[i], files[j]
		if a.Content != b.Content {
			return a.Content < b.Content
		}
		if a.Path != b.Path {
			return a.Path < b.Path
		}
		if a.ContentOffset != nil && b.ContentOffset != nil && *a.ContentOffset != *b.ContentOffset {
			return *a.ContentOffset < *b.ContentOffset
		}
		return a.ReferencedDataFile < b.ReferencedDataFile
	})
	if len(files) > lim.MaxFiles {
		files, res.FilesTruncated = files[:lim.MaxFiles], true
	}
	res.Files = files

	for _, p := range parts {
		res.Partitions = append(res.Partitions, *p)
	}
	sort.Slice(res.Partitions, func(i, j int) bool {
		a, b := res.Partitions[i], res.Partitions[j]
		if a.SpecID != b.SpecID {
			return a.SpecID < b.SpecID
		}
		return partKey(a.Values) < partKey(b.Values)
	})
	if len(res.Partitions) > lim.MaxPartitions {
		res.Partitions = res.Partitions[:lim.MaxPartitions]
		res.Truncated = true
	}

	// Columns in schema order (struct leaves included), then any others with stats.
	seen := map[int]bool{}
	var ids []int
	var walk func(fs []fieldJSON)
	for _, s := range md.Schemas {
		if s.SchemaID == schemaID {
			walk = func(fs []fieldJSON) {
				for _, f := range fs {
					sub := map[int]colInfo{}
					addType(f.ID, f.Name, f.Type, sub)
					keys := make([]int, 0, len(sub))
					for id := range sub {
						keys = append(keys, id)
					}
					sort.Ints(keys)
					for _, id := range keys {
						if cols[id].typ != "" && !seen[id] {
							seen[id] = true
							ids = append(ids, id)
						}
					}
				}
			}
			walk(s.Fields)
		}
	}
	for id := range aggs {
		if !seen[id] {
			ids = append(ids, id)
		}
	}
	for _, id := range ids {
		c := Column{ID: id, Path: cols[id].path, Type: cols[id].typ}
		if a := aggs[id]; a != nil {
			c.FilesWithStat = a.files
			if a.hasV {
				c.ValueCount = ptr(a.values)
			}
			if a.hasN {
				c.NullCount = ptr(a.nulls)
			}
			if a.hasNaN {
				c.NaNCount = ptr(a.nans)
			}
			if a.hasS {
				c.Size = ptr(a.size)
			}
			if a.lower != nil {
				c.Lower = a.lower.String()
			}
			if a.upper != nil {
				c.Upper = a.upper.String()
			}
			if a.geo != nil {
				c.BBox, c.Lower, c.Upper = a.geo.result()
			}
			if a.variant != nil {
				c.VariantBounds = a.variant.result()
				c.Lower, c.Upper = variantBoundsSummary(c.VariantBounds, false), variantBoundsSummary(c.VariantBounds, true)
			}
			c.BoundsTruncated = a.truncated
		}
		res.Columns = append(res.Columns, c)
	}
	_ = order
	return res, nil
}

func ptr(v int64) *int64 { return &v }

// fileOf decodes a manifest entry's data_file (partition and row ids aside).
func fileOf(location string, mf Manifest, e, df map[string]any) File {
	path := fmt.Sprint(unwrap(df["file_path"]))
	if !under(location, path) {
		// Registered tables may reference data elsewhere; only record it.
		path = "(outside table location) " + path
	}
	f := File{Path: path, Format: strings.ToLower(fmt.Sprint(unwrap(df["file_format"]))), SpecID: mf.SpecID, Records: num(df["record_count"]), Size: num(df["file_size_in_bytes"])}
	switch num(df["content"]) {
	case 1:
		// A v3 deletion vector is a position delete entry pointing at a
		// blob in a Puffin file.
		f.Content = "position-deletes"
		if f.Format == "puffin" {
			f.Content = "deletion-vector"
		}
	case 2:
		f.Content = "equality-deletes"
	default:
		f.Content = "data"
	}
	if num(e["status"]) == 1 {
		f.Status = "added"
	} else {
		f.Status = "existing"
	}
	// Null sequence numbers of added entries inherit the manifest's.
	f.Sequence = num(e["sequence_number"])
	if _, ok := optNum(e["sequence_number"]); !ok && f.Status == "added" {
		f.Sequence = mf.SequenceNumber
	}
	f.FileSequence = num(e["file_sequence_number"])
	if _, ok := optNum(e["file_sequence_number"]); !ok && f.Status == "added" {
		f.FileSequence = mf.SequenceNumber
	}
	if ref := unwrap(df["referenced_data_file"]); ref != nil {
		f.ReferencedDataFile = fmt.Sprint(ref)
	}
	f.ContentOffset, f.ContentSize = optPtr(df["content_offset"]), optPtr(df["content_size_in_bytes"])
	f.KeyMetadataSize = bytesLen(df["key_metadata"])
	if ids, ok := unwrap(df["equality_ids"]).([]any); ok {
		for _, id := range ids {
			f.EqualityIDs = append(f.EqualityIDs, int(num(id)))
		}
	}
	return f
}

func partKey(vs []PartitionValue) string {
	var b strings.Builder
	for _, v := range vs {
		b.WriteString(v.Name + "=" + v.Value + "/")
	}
	return b.String()
}

func aggregate(aggs map[int]*colAgg, cols map[int]colInfo, df map[string]any, sum *Summary) {
	values, nulls, nans, sizes := kv(df["value_counts"]), kv(df["null_value_counts"]), kv(df["nan_value_counts"]), kv(df["column_sizes"])
	lowers, uppers := kv(df["lower_bounds"]), kv(df["upper_bounds"])
	if len(values) == 0 && len(nulls) == 0 && len(lowers) == 0 {
		sum.FilesWithoutStats++
	}
	get := func(id int) *colAgg {
		a := aggs[id]
		if a == nil {
			a = &colAgg{}
			aggs[id] = a
		}
		return a
	}
	touched := map[int]bool{}
	for id, v := range values {
		a := get(id)
		a.values += num(v)
		a.hasV = true
		touched[id] = true
	}
	for id, v := range nulls {
		a := get(id)
		a.nulls += num(v)
		a.hasN = true
		touched[id] = true
	}
	for id, v := range nans {
		a := get(id)
		a.nans += num(v)
		a.hasNaN = true
	}
	for id, v := range sizes {
		a := get(id)
		a.size += num(v)
		a.hasS = true
	}
	// Geometry/geography and variant bounds are merged per dimension or path.
	mergeV3 := func(id int) {
		typ := cols[id].typ
		if !isGeo(typ) && typ != "variant" {
			return
		}
		lb, _ := lowers[id].([]byte)
		ub, _ := uppers[id].([]byte)
		lo, okL := DecodeBound(typ, lb)
		hi, okU := DecodeBound(typ, ub)
		a := get(id)
		switch {
		case isGeo(typ) && okL && okU:
			if a.geo == nil {
				a.geo = &geoAgg{}
			}
			a.geo.add(strings.HasPrefix(typ, "geography"), lo.pt, hi.pt)
		case typ == "variant":
			if a.variant == nil {
				a.variant = variantAgg{}
			}
			if okL {
				a.variant.add(lo.vb, false)
			}
			if okU {
				a.variant.add(hi.vb, true)
			}
		}
	}
	for id := range lowers {
		mergeV3(id)
	}
	for id := range uppers {
		if _, seen := lowers[id]; !seen {
			mergeV3(id)
		}
	}
	for id, v := range lowers {
		b, ok := v.([]byte)
		if !ok {
			continue
		}
		if val, ok := DecodeBound(cols[id].typ, b); ok && val.kind != kGeo && val.kind != kVariant {
			a := get(id)
			if a.lower == nil || val.Less(*a.lower) {
				a.lower = &val
			}
			if (val.kind == kString || val.kind == kBytes) && len(b) >= 16 {
				a.truncated = true
			}
		}
	}
	for id, v := range uppers {
		b, ok := v.([]byte)
		if !ok {
			continue
		}
		if val, ok := DecodeBound(cols[id].typ, b); ok && val.kind != kGeo && val.kind != kVariant {
			a := get(id)
			if a.upper == nil || a.upper.Less(val) {
				a.upper = &val
			}
			if (val.kind == kString || val.kind == kBytes) && len(b) >= 16 {
				a.truncated = true
			}
		}
	}
	for id := range touched {
		aggs[id].files++
	}
}

// trimTrailing drops bytes after the last block's sync marker. Some writers
// append stray bytes to manifest files, which strict decoders then try to
// read as another block ("invalid block").
func trimTrailing(raw []byte) []byte {
	sync, ok := syncMarker(raw)
	if !ok {
		return raw
	}
	if i := bytes.LastIndex(raw, sync); i >= 0 && i+16 < len(raw) {
		return raw[:i+16]
	}
	return raw
}

// syncMarker parses an Avro container header (magic, metadata map) and
// returns the 16-byte sync marker that follows it.
func syncMarker(b []byte) ([]byte, bool) {
	if len(b) < 4 || string(b[:4]) != "Obj\x01" {
		return nil, false
	}
	pos := 4
	long := func() (int64, bool) {
		var n uint64
		var shift uint
		for {
			if pos >= len(b) || shift > 63 {
				return 0, false
			}
			c := b[pos]
			pos++
			n |= uint64(c&0x7f) << shift
			if c&0x80 == 0 {
				break
			}
			shift += 7
		}
		return int64(n>>1) ^ -int64(n&1), true
	}
	skipBytes := func() bool {
		l, ok := long()
		if !ok || l < 0 || pos+int(l) > len(b) {
			return false
		}
		pos += int(l)
		return true
	}
	for {
		n, ok := long()
		if !ok {
			return nil, false
		}
		if n == 0 {
			break
		}
		if n < 0 {
			if _, ok := long(); !ok {
				return nil, false
			}
			n = -n
		}
		for i := int64(0); i < n; i++ {
			if !skipBytes() || !skipBytes() {
				return nil, false
			}
		}
	}
	if pos+16 > len(b) {
		return nil, false
	}
	return b[pos : pos+16], true
}
