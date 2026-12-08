package aistortest

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math/big"
	"math/rand"
	"strconv"
	"strings"
	"time"

	"github.com/iskorotkov/avro/v2/ocf"
)

// Iceberg v2/v3 manifest list and manifest entry schemas (with field ids, as
// written by the Java and Python implementations).
func manifestListSchema(v3 bool) string {
	extra := ""
	if v3 {
		extra = `,
 {"name":"first_row_id","type":["null","long"],"default":null,"field-id":520}`
	}
	return manifestListFields + extra + "]}"
}

const manifestListFields = `{"type":"record","name":"manifest_file","fields":[
 {"name":"manifest_path","type":"string","field-id":500},
 {"name":"manifest_length","type":"long","field-id":501},
 {"name":"partition_spec_id","type":"int","field-id":502},
 {"name":"content","type":"int","field-id":517},
 {"name":"sequence_number","type":"long","field-id":515},
 {"name":"min_sequence_number","type":"long","field-id":516},
 {"name":"added_snapshot_id","type":"long","field-id":503},
 {"name":"added_files_count","type":"int","field-id":504},
 {"name":"existing_files_count","type":"int","field-id":505},
 {"name":"deleted_files_count","type":"int","field-id":506},
 {"name":"added_rows_count","type":"long","field-id":512},
 {"name":"existing_rows_count","type":"long","field-id":513},
 {"name":"deleted_rows_count","type":"long","field-id":514}`

func manifestEntrySchema(partFields []specField, v3 bool) string {
	var pf []string
	for _, f := range partFields {
		pf = append(pf, fmt.Sprintf(`{"name":%q,"type":["null","int"],"default":null,"field-id":%d}`, f.Name, f.FieldID))
	}
	kv := func(name string, id int, val string) string {
		return fmt.Sprintf(`{"name":%q,"type":["null",{"type":"array","logicalType":"map","items":{"type":"record","name":"k%d_v%d","fields":[{"name":"key","type":"int","field-id":%d},{"name":"value","type":%q,"field-id":%d}]}}],"default":null,"field-id":%d}`,
			name, id, id+1, id, val, id+1, id-2)
	}
	v3Fields := ""
	if v3 {
		v3Fields = `,
  {"name":"first_row_id","type":["null","long"],"default":null,"field-id":142},
  {"name":"content_offset","type":["null","long"],"default":null,"field-id":144},
  {"name":"content_size_in_bytes","type":["null","long"],"default":null,"field-id":145}`
	}
	return `{"type":"record","name":"manifest_entry","fields":[
 {"name":"status","type":"int","field-id":0},
 {"name":"snapshot_id","type":["null","long"],"default":null,"field-id":1},
 {"name":"sequence_number","type":["null","long"],"default":null,"field-id":3},
 {"name":"file_sequence_number","type":["null","long"],"default":null,"field-id":4},
 {"name":"data_file","field-id":2,"type":{"type":"record","name":"r2","fields":[
  {"name":"content","type":"int","field-id":134},
  {"name":"file_path","type":"string","field-id":100},
  {"name":"file_format","type":"string","field-id":101},
  {"name":"partition","field-id":102,"type":{"type":"record","name":"r102","fields":[` + strings.Join(pf, ",") + `]}},
  {"name":"record_count","type":"long","field-id":103},
  {"name":"file_size_in_bytes","type":"long","field-id":104},
  ` + kv("column_sizes", 117, "long") + `,
  ` + kv("value_counts", 119, "long") + `,
  ` + kv("null_value_counts", 121, "long") + `,
  ` + kv("nan_value_counts", 138, "long") + `,
  ` + kv("lower_bounds", 126, "bytes") + `,
  ` + kv("upper_bounds", 129, "bytes") + `,
  {"name":"equality_ids","type":["null",{"type":"array","items":"int","element-id":136}],"default":null,"field-id":135},
  {"name":"referenced_data_file","type":["null","string"],"default":null,"field-id":143}` + v3Fields + `]}}]}`
}

type specField struct {
	Name      string `json:"name"`
	Transform string `json:"transform"`
	SourceID  int    `json:"source-id"`
	FieldID   int    `json:"field-id"`
}

type mdView struct {
	FormatVersion int    `json:"format-version"`
	Location      string `json:"location"`
	Schemas       []struct {
		SchemaID int               `json:"schema-id"`
		Fields   []json.RawMessage `json:"fields"`
	} `json:"schemas"`
	DefaultSpec int `json:"default-spec-id"`
	Specs       []struct {
		SpecID int         `json:"spec-id"`
		Fields []specField `json:"fields"`
	} `json:"partition-specs"`
	Snapshots []struct {
		ID           json.Number       `json:"snapshot-id"`
		Sequence     int64             `json:"sequence-number"`
		Timestamp    int64             `json:"timestamp-ms"`
		ManifestList string            `json:"manifest-list"`
		SchemaID     int               `json:"schema-id"`
		Summary      map[string]string `json:"summary"`
		FirstRowID   *int64            `json:"first-row-id"`
	} `json:"snapshots"`
}

type leaf struct {
	id       int
	typ      string
	required bool
}

func leaves(raw []json.RawMessage, out *[]leaf) {
	for _, r := range raw {
		var f struct {
			ID       int             `json:"id"`
			Required bool            `json:"required"`
			Type     json.RawMessage `json:"type"`
		}
		_ = json.Unmarshal(r, &f)
		var prim string
		if json.Unmarshal(f.Type, &prim) == nil {
			*out = append(*out, leaf{f.ID, prim, f.Required})
			continue
		}
		var st struct {
			Type   string            `json:"type"`
			Fields []json.RawMessage `json:"fields"`
		}
		_ = json.Unmarshal(f.Type, &st)
		if st.Type == "struct" {
			leaves(st.Fields, out)
		}
	}
}

// bound serialises a synthetic value for field type t (Iceberg single-value encoding).
func bound(t string, x int64, ts time.Time) []byte {
	le := func(n int, v uint64) []byte {
		b := make([]byte, 8)
		binary.LittleEndian.PutUint64(b, v)
		return b[:n]
	}
	switch {
	case t == "int":
		return le(4, uint64(uint32(int32(x))))
	case t == "long":
		return le(8, uint64(x))
	case t == "date":
		return le(4, uint64(uint32(int32(ts.Unix()/86400))))
	case strings.HasPrefix(t, "timestamp"):
		return le(8, uint64(ts.UnixMicro()))
	case t == "string":
		return []byte(fmt.Sprintf("value-%06d", x))
	case t == "uuid":
		b := make([]byte, 16)
		binary.BigEndian.PutUint64(b[8:], uint64(x))
		return b
	case t == "boolean":
		return []byte{byte(x % 2)}
	case strings.HasPrefix(t, "decimal"):
		return big.NewInt(x * 137).Bytes()
	case t == "double":
		return le(8, uint64(x)) // arbitrary but well-formed
	}
	return nil
}

// WriteManifests writes Avro manifest lists and manifests for every seeded
// table's snapshots into objs (one bucket per warehouse), so that file,
// partition and column-statistics views work against the test server.
func (c *Catalog) WriteManifests(objs *ObjectStore) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for whName, wh := range c.warehouses {
		objs.CreateBucket(whName, true)
		for _, ns := range wh.namespaces {
			for _, t := range ns.tbl {
				if err := writeTableManifests(objs, whName, t); err != nil {
					return fmt.Errorf("%s: %w", t.name, err)
				}
				for path, b := range t.extra {
					objs.Put(whName, strings.TrimPrefix(path, "s3://"+whName+"/"), b)
				}
			}
		}
	}
	return nil
}

// dataFileRef is a data file written by the fake, for delete files to reference.
type dataFileRef struct {
	path    string
	records int64
	part    map[string]any
}

func writeTableManifests(objs *ObjectStore, wh string, t *tableState) error {
	raw, _ := json.Marshal(t.metadata)
	var md mdView
	if err := json.Unmarshal(raw, &md); err != nil {
		return err
	}
	var spec []specField
	for _, s := range md.Specs {
		if s.SpecID == md.DefaultSpec {
			spec = s.Fields
		}
	}
	v3 := md.FormatVersion >= 3
	fv := []byte(strconv.Itoa(max(2, md.FormatVersion)))
	r := rand.New(rand.NewSource(int64(len(t.name)) * 7919))
	key := func(uri string) string { return strings.TrimPrefix(uri, "s3://"+wh+"/") }
	type written struct {
		path              string
		length            int64
		snapshot          string
		content           int
		seq, files, added int64
		firstRowID        *int64
	}
	var manifests []written
	var dataFiles []dataFileRef
	hasDV := map[string]bool{}
	// entryOf fills the optional fields the encoder needs, as null.
	entryOf := func(s int64, seq int64, df map[string]any) map[string]any {
		for _, k := range []string{"column_sizes", "value_counts", "null_value_counts", "nan_value_counts", "lower_bounds", "upper_bounds", "equality_ids", "referenced_data_file"} {
			if _, ok := df[k]; !ok {
				df[k] = nil
			}
		}
		if v3 {
			for _, k := range []string{"first_row_id", "content_offset", "content_size_in_bytes"} {
				if _, ok := df[k]; !ok {
					df[k] = nil
				}
			}
		}
		return map[string]any{"status": 1, "snapshot_id": map[string]any{"long": s}, "sequence_number": map[string]any{"long": seq}, "file_sequence_number": map[string]any{"long": seq}, "data_file": df}
	}
	writeManifest := func(content string, entries []map[string]any) ([]byte, error) {
		var buf bytes.Buffer
		enc, err := ocf.NewEncoder(manifestEntrySchema(spec, v3), &buf, ocf.WithMetadata(map[string][]byte{"format-version": fv, "content": []byte(content)}))
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if err := enc.Encode(e); err != nil {
				return nil, err
			}
		}
		if err := enc.Close(); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	}
	for si, s := range md.Snapshots {
		var cols []leaf
		for _, sc := range md.Schemas {
			if sc.SchemaID == s.SchemaID {
				leaves(sc.Fields, &cols)
			}
		}
		count := func(k string) int64 {
			n, _ := strconv.ParseInt(s.Summary[k], 10, 64)
			return n
		}
		addedRecords := count("added-records")
		nFiles := int64(0)
		if addedRecords > 0 {
			nFiles = min(int64(1+r.Intn(6)), 8)
			if si == 0 && t.bulkFiles > 0 {
				nFiles = int64(t.bulkFiles)
			}
		}
		ts := time.UnixMilli(s.Timestamp).UTC()
		var entries []map[string]any
		var newFiles []dataFileRef
		for f := int64(0); f < nFiles; f++ {
			recs := addedRecords / nFiles
			part := map[string]any{}
			for _, pf := range spec {
				switch {
				case pf.Transform == "day" && t.bulkFiles > 0:
					part[pf.Name] = int(ts.Unix()/86400) - int(f%1500)
				case pf.Transform == "day":
					part[pf.Name] = int(ts.Unix()/86400) - int(f%2)
				case strings.HasPrefix(pf.Transform, "bucket"):
					part[pf.Name] = int((f + int64(si)) % 16)
				default:
					part[pf.Name] = int(f)
				}
			}
			sizes, values, nulls, lows, ups := []any{}, []any{}, []any{}, []any{}, []any{}
			base := int64(si)*1_000_000 + f*10_000
			for _, c := range cols {
				nullCount := int64(0)
				if !c.required {
					nullCount = recs / int64(20+c.id)
				}
				sizes = append(sizes, map[string]any{"key": c.id, "value": recs * 4})
				values = append(values, map[string]any{"key": c.id, "value": recs})
				nulls = append(nulls, map[string]any{"key": c.id, "value": nullCount})
				if lo := bound(c.typ, base, ts.Add(-time.Duration(f+1)*time.Hour)); lo != nil {
					lows = append(lows, map[string]any{"key": c.id, "value": lo})
					ups = append(ups, map[string]any{"key": c.id, "value": bound(c.typ, base+9_999, ts.Add(-time.Duration(f)*time.Hour))})
				}
			}
			path := fmt.Sprintf("%s/data/snap-%d/%05d.parquet", md.Location, si, f)
			// first_row_id stays null: data files inherit it from the manifest (v3).
			entries = append(entries, entryOf(mustInt(s.ID), s.Sequence, map[string]any{
				"content": 0, "file_path": path, "file_format": "PARQUET",
				"partition": nullableInts(part), "record_count": recs, "file_size_in_bytes": recs*int64(len(cols))*3 + 4096,
				"column_sizes": map[string]any{"array": sizes}, "value_counts": map[string]any{"array": values}, "null_value_counts": map[string]any{"array": nulls},
				"lower_bounds": map[string]any{"array": lows}, "upper_bounds": map[string]any{"array": ups},
			}))
			newFiles = append(newFiles, dataFileRef{path, recs, part})
		}
		b, err := writeManifest("data", entries)
		if err != nil {
			return err
		}
		mpath := fmt.Sprintf("%s/metadata/%s-m%d.avro", md.Location, s.ID.String(), si)
		objs.Put(wh, key(mpath), b)
		manifests = append(manifests, written{mpath, int64(len(b)), s.ID.String(), 0, s.Sequence, nFiles, addedRecords, s.FirstRowID})

		// Delete files of this snapshot, from its summary counters: position
		// deletes (deletion vectors in one Puffin file on v3) and equality deletes.
		var deletes []map[string]any
		var deleteRecords int64
		if n := count("added-position-deletes"); n > 0 && len(dataFiles) > 0 {
			last := dataFiles[len(dataFiles)-1]
			if dvs := count("added-dvs"); v3 && dvs > 0 {
				// At most one vector per data file: pick files without one.
				var targets []dataFileRef
				for _, df := range dataFiles {
					if !hasDV[df.path] && int64(len(targets)) < dvs {
						targets = append(targets, df)
					}
				}
				puffin := fmt.Sprintf("%s/data/snap-%d/%s-deletes.puffin", md.Location, si, s.ID.String())
				offset := int64(4) // after the Puffin magic
				var blobs []map[string]any
				for k, df := range targets {
					recs := n / int64(len(targets))
					if k == len(targets)-1 {
						recs = n - recs*int64(len(targets)-1)
					}
					size := 40 + recs/8
					hasDV[df.path] = true
					blobs = append(blobs, map[string]any{
						"content": 1, "file_path": puffin, "file_format": "PUFFIN", "partition": nullableInts(df.part), "record_count": recs,
						"referenced_data_file": map[string]any{"string": df.path},
						"content_offset":       map[string]any{"long": offset}, "content_size_in_bytes": map[string]any{"long": size},
					})
					offset += size
				}
				for _, bl := range blobs {
					bl["file_size_in_bytes"] = offset + 256 // blobs plus the footer
					deletes = append(deletes, entryOf(mustInt(s.ID), s.Sequence, bl))
				}
			} else {
				deletes = append(deletes, entryOf(mustInt(s.ID), s.Sequence, map[string]any{
					"content": 1, "file_path": fmt.Sprintf("%s/data/snap-%d/%s-pos-deletes.parquet", md.Location, si, s.ID.String()), "file_format": "PARQUET",
					"partition": nullableInts(last.part), "record_count": n, "file_size_in_bytes": n*12 + 2048,
				}))
			}
			deleteRecords += n
		}
		if n := count("added-equality-deletes"); n > 0 && len(dataFiles) > 0 {
			deletes = append(deletes, entryOf(mustInt(s.ID), s.Sequence, map[string]any{
				"content": 2, "file_path": fmt.Sprintf("%s/data/snap-%d/%s-eq-deletes.parquet", md.Location, si, s.ID.String()), "file_format": "PARQUET",
				"partition": nullableInts(dataFiles[len(dataFiles)-1].part), "record_count": n, "file_size_in_bytes": n*8 + 2048,
				"equality_ids": map[string]any{"array": []any{1}},
			}))
			deleteRecords += n
		}
		if len(deletes) > 0 {
			b, err := writeManifest("deletes", deletes)
			if err != nil {
				return err
			}
			dpath := fmt.Sprintf("%s/metadata/%s-d%d.avro", md.Location, s.ID.String(), si)
			objs.Put(wh, key(dpath), b)
			manifests = append(manifests, written{dpath, int64(len(b)), s.ID.String(), 1, s.Sequence, int64(len(deletes)), deleteRecords, nil})
		}
		dataFiles = append(dataFiles, newFiles...)

		// Manifest list: every manifest written so far (a simplification of
		// Iceberg's rewrite rules that keeps each snapshot self-consistent).
		var lb bytes.Buffer
		le, err := ocf.NewEncoder(manifestListSchema(v3), &lb, ocf.WithMetadata(map[string][]byte{"snapshot-id": []byte(s.ID.String()), "format-version": fv}))
		if err != nil {
			return err
		}
		for _, m := range manifests {
			sid, _ := strconv.ParseInt(m.snapshot, 10, 64)
			rec := map[string]any{
				"manifest_path": m.path, "manifest_length": m.length, "partition_spec_id": md.DefaultSpec, "content": m.content,
				"sequence_number": m.seq, "min_sequence_number": m.seq, "added_snapshot_id": sid,
				"added_files_count": int(m.files), "existing_files_count": 0, "deleted_files_count": 0,
				"added_rows_count": m.added, "existing_rows_count": int64(0), "deleted_rows_count": int64(0),
			}
			if v3 {
				// A data manifest keeps the first_row_id assigned by its snapshot.
				rec["first_row_id"] = nil
				if m.firstRowID != nil && m.content == 0 {
					rec["first_row_id"] = map[string]any{"long": *m.firstRowID}
				}
			}
			if err := le.Encode(rec); err != nil {
				return err
			}
		}
		if err := le.Close(); err != nil {
			return err
		}
		objs.Put(wh, key(s.ManifestList), lb.Bytes())
	}
	return nil
}

func nullableInts(m map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range m {
		out[k] = map[string]any{"int": v}
	}
	return out
}

func mustInt(n json.Number) int64 {
	v, _ := n.Int64()
	return v
}
