package inspect

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/iskorotkov/avro/v2/ocf"
)

// v3 manifest list and manifest entry schemas, reduced to the fields
// inspection reads (with the optional v3 delete and row-lineage fields).
const testListSchema = `{"type":"record","name":"manifest_file","fields":[
 {"name":"manifest_path","type":"string","field-id":500},
 {"name":"manifest_length","type":"long","field-id":501},
 {"name":"partition_spec_id","type":"int","field-id":502},
 {"name":"content","type":"int","field-id":517},
 {"name":"sequence_number","type":"long","field-id":515},
 {"name":"added_snapshot_id","type":"long","field-id":503},
 {"name":"added_files_count","type":"int","field-id":504},
 {"name":"added_rows_count","type":"long","field-id":512},
 {"name":"first_row_id","type":["null","long"],"default":null,"field-id":520}]}`

const testEntrySchema = `{"type":"record","name":"manifest_entry","fields":[
 {"name":"status","type":"int","field-id":0},
 {"name":"snapshot_id","type":["null","long"],"default":null,"field-id":1},
 {"name":"sequence_number","type":["null","long"],"default":null,"field-id":3},
 {"name":"file_sequence_number","type":["null","long"],"default":null,"field-id":4},
 {"name":"data_file","field-id":2,"type":{"type":"record","name":"r2","fields":[
  {"name":"content","type":"int","field-id":134},
  {"name":"file_path","type":"string","field-id":100},
  {"name":"file_format","type":"string","field-id":101},
  {"name":"partition","field-id":102,"type":{"type":"record","name":"r102","fields":[]}},
  {"name":"record_count","type":"long","field-id":103},
  {"name":"file_size_in_bytes","type":"long","field-id":104},
  {"name":"equality_ids","type":["null",{"type":"array","items":"int","element-id":136}],"default":null,"field-id":135},
  {"name":"first_row_id","type":["null","long"],"default":null,"field-id":142},
  {"name":"referenced_data_file","type":["null","string"],"default":null,"field-id":143},
  {"name":"content_offset","type":["null","long"],"default":null,"field-id":144},
  {"name":"content_size_in_bytes","type":["null","long"],"default":null,"field-id":145}]}}]}`

func avroFile(t *testing.T, schema string, rows ...map[string]any) []byte {
	t.Helper()
	var buf bytes.Buffer
	enc, err := ocf.NewEncoder(schema, &buf)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if err := enc.Encode(r); err != nil {
			t.Fatal(err)
		}
	}
	if err := enc.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func long(v int64) map[string]any { return map[string]any{"long": v} }

// entry builds a manifest entry; nil optional values are written as null.
func entry(status int, content int, path, format string, records, size int64, opt map[string]any) map[string]any {
	df := map[string]any{
		"content": content, "file_path": path, "file_format": format, "partition": map[string]any{},
		"record_count": records, "file_size_in_bytes": size,
		"equality_ids": nil, "first_row_id": nil, "referenced_data_file": nil, "content_offset": nil, "content_size_in_bytes": nil,
	}
	for k, v := range opt {
		df[k] = v
	}
	return map[string]any{"status": status, "snapshot_id": long(7), "sequence_number": nil, "file_sequence_number": nil, "data_file": df}
}

func TestDeleteFilesAndDeletionVectors(t *testing.T) {
	const loc = "s3://wh/ns/t"
	a, b, c := loc+"/data/a.parquet", loc+"/data/b.parquet", loc+"/data/c.parquet"
	puffin := loc + "/data/dv-1.puffin"
	objects := map[string][]byte{
		"ns/t/metadata/data.avro": avroFile(t, testEntrySchema,
			entry(1, 0, a, "PARQUET", 100, 10_000, nil),
			entry(1, 0, b, "PARQUET", 50, 5_000, map[string]any{"first_row_id": long(5)}), // assigned explicitly
			entry(1, 0, c, "PARQUET", 25, 2_500, nil),
		),
		"ns/t/metadata/deletes.avro": avroFile(t, testEntrySchema,
			// A position delete file for a (superseded by its DV) and one for several files.
			entry(1, 1, loc+"/data/pos-a.parquet", "PARQUET", 5, 1_000, map[string]any{"referenced_data_file": map[string]any{"string": a}}),
			entry(1, 1, loc+"/data/pos-many.parquet", "PARQUET", 3, 900, nil),
			// Three deletion vectors in one Puffin file.
			entry(1, 1, puffin, "PUFFIN", 6, 500, map[string]any{"referenced_data_file": map[string]any{"string": c}, "content_offset": long(94), "content_size_in_bytes": long(60)}),
			entry(1, 1, puffin, "PUFFIN", 2, 500, map[string]any{"referenced_data_file": map[string]any{"string": a}, "content_offset": long(4), "content_size_in_bytes": long(40)}),
			entry(1, 1, puffin, "PUFFIN", 4, 500, map[string]any{"referenced_data_file": map[string]any{"string": b}, "content_offset": long(44), "content_size_in_bytes": long(50)}),
			entry(1, 2, loc+"/data/eq.parquet", "PARQUET", 7, 800, map[string]any{"equality_ids": map[string]any{"array": []any{1, 2}}}),
			// Removed in this snapshot: not counted.
			entry(2, 2, loc+"/data/eq-old.parquet", "PARQUET", 70, 8_000, map[string]any{"equality_ids": map[string]any{"array": []any{1}}}),
		),
	}
	objects["ns/t/metadata/list.avro"] = avroFile(t, testListSchema,
		map[string]any{"manifest_path": loc + "/metadata/data.avro", "manifest_length": int64(len(objects["ns/t/metadata/data.avro"])), "partition_spec_id": 0, "content": 0,
			"sequence_number": int64(3), "added_snapshot_id": int64(7), "added_files_count": 3, "added_rows_count": int64(175), "first_row_id": long(1000)},
		map[string]any{"manifest_path": loc + "/metadata/deletes.avro", "manifest_length": int64(len(objects["ns/t/metadata/deletes.avro"])), "partition_spec_id": 0, "content": 1,
			"sequence_number": int64(3), "added_snapshot_id": int64(7), "added_files_count": 6, "added_rows_count": int64(27), "first_row_id": nil},
	)
	md := `{"metadata":{"format-version":3,"location":"` + loc + `","current-snapshot-id":7,"current-schema-id":0,
		"schemas":[{"schema-id":0,"fields":[{"id":1,"name":"id","type":"long"},{"id":2,"name":"region","type":"string"}]}],
		"partition-specs":[{"spec-id":0,"fields":[]}],
		"snapshots":[{"snapshot-id":7,"manifest-list":"` + loc + `/metadata/list.avro"}]}}`
	fetch := func(_ context.Context, bucket, key string) ([]byte, error) {
		if bucket != "wh" || objects[key] == nil {
			t.Fatalf("unexpected fetch %s/%s", bucket, key)
		}
		return objects[key], nil
	}
	res, err := Inspect(context.Background(), []byte(md), "", fetch, DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	s := res.Summary
	check := func(name string, got, want int64) {
		t.Helper()
		if got != want {
			t.Errorf("%s = %d, want %d", name, got, want)
		}
	}
	check("dataFiles", int64(s.DataFiles), 3)
	check("records", s.Records, 175)
	check("positionDeleteFiles", int64(s.PositionDeletes), 2)
	check("equalityDeleteFiles", int64(s.EqualityDeletes), 1)
	check("deletionVectors", int64(s.DeletionVectors), 3)
	check("puffinFiles", int64(s.PuffinFiles), 1)
	check("positionDeleteRecords", s.PositionDeleteRecords, 8)
	check("equalityDeleteRecords", s.EqualityDeleteRecords, 7)
	check("deletionVectorRecords", s.DVRecords, 12)
	check("deleteFileRecords", s.DeletedRecords, 27)
	// Delete files by size, deletion vectors by blob size (the Puffin file is not counted per vector).
	check("deleteSize", s.DeleteSize, 1_000+900+800+40+50+60)
	// 175 − 12 (vectors) − 3 (multi-file position deletes); pos-a is merged into a's vector.
	check("liveRecords", s.LiveRecords, 160)
	if !s.LiveRecordsUpperBound {
		t.Error("equality deletes present: live records must be an upper bound")
	}

	if res.Manifests[0].FirstRowID == nil || *res.Manifests[0].FirstRowID != 1000 || res.Manifests[1].FirstRowID != nil {
		t.Errorf("manifest first_row_id: %+v %+v", res.Manifests[0].FirstRowID, res.Manifests[1].FirstRowID)
	}
	byPath := map[string][]File{}
	for _, f := range res.Files {
		byPath[f.Path] = append(byPath[f.Path], f)
	}
	rowID := func(p string) (int64, bool) {
		f := byPath[p][0]
		if f.FirstRowID == nil {
			t.Fatalf("%s has no first_row_id", p)
		}
		return *f.FirstRowID, f.FirstRowIDInherited
	}
	// a inherits the manifest's 1000; b keeps its own; c inherits 1000 + a's 100 rows (b had one).
	if id, inh := rowID(a); id != 1000 || !inh {
		t.Errorf("a: %d %v", id, inh)
	}
	if id, inh := rowID(b); id != 5 || inh {
		t.Errorf("b: %d %v", id, inh)
	}
	if id, inh := rowID(c); id != 1100 || !inh {
		t.Errorf("c: %d %v", id, inh)
	}
	dvs := byPath[puffin]
	if len(dvs) != 3 {
		t.Fatalf("deletion vectors listed: %d", len(dvs))
	}
	for i, want := range []struct {
		ref    string
		offset int64
	}{{a, 4}, {b, 44}, {c, 94}} {
		f := dvs[i]
		if f.Content != "deletion-vector" || f.Format != "puffin" || f.ReferencedDataFile != want.ref || f.ContentOffset == nil || *f.ContentOffset != want.offset || f.ContentSize == nil {
			t.Errorf("dv %d: %+v", i, f)
		}
		if f.Sequence != 3 || f.FileSequence != 3 {
			t.Errorf("dv %d: sequence numbers not inherited from the manifest: %d %d", i, f.Sequence, f.FileSequence)
		}
		if f.FirstRowID != nil {
			t.Errorf("delete files have no first_row_id: %+v", f)
		}
	}
	eq := byPath[loc+"/data/eq.parquet"]
	if len(eq) != 1 || eq[0].Content != "equality-deletes" || len(eq[0].EqualityIDs) != 2 || eq[0].EqualityIDs[1] != 2 {
		t.Errorf("equality delete: %+v", eq)
	}
	if pa := byPath[loc+"/data/pos-a.parquet"]; len(pa) != 1 || pa[0].Content != "position-deletes" || pa[0].ReferencedDataFile != a {
		t.Errorf("position delete: %+v", pa)
	}
	// The JSON the frontend reads.
	raw, _ := json.Marshal(res)
	for _, k := range []string{`"deletionVectors":3`, `"puffinFiles":1`, `"liveRecords":160`, `"liveRecordsUpperBound":true`, `"content":"deletion-vector"`, `"contentSizeInBytes":60`, `"equalityIds":[1,2]`, `"firstRowId":1100`, `"firstRowIdInherited":true`} {
		if !strings.Contains(string(raw), k) {
			t.Errorf("JSON lacks %s", k)
		}
	}
}

func TestLiveRecordsWithoutEqualityDeletesIsExact(t *testing.T) {
	const loc = "s3://wh/t"
	objects := map[string][]byte{
		"t/m/data.avro":    avroFile(t, testEntrySchema, entry(1, 0, loc+"/d/a.parquet", "PARQUET", 10, 100, nil)),
		"t/m/deletes.avro": avroFile(t, testEntrySchema, entry(1, 1, loc+"/d/pos.parquet", "PARQUET", 4, 100, nil)),
	}
	objects["t/m/list.avro"] = avroFile(t, testListSchema,
		map[string]any{"manifest_path": loc + "/m/data.avro", "manifest_length": int64(1), "partition_spec_id": 0, "content": 0, "sequence_number": int64(1), "added_snapshot_id": int64(1), "added_files_count": 1, "added_rows_count": int64(10), "first_row_id": nil},
		map[string]any{"manifest_path": loc + "/m/deletes.avro", "manifest_length": int64(1), "partition_spec_id": 0, "content": 1, "sequence_number": int64(2), "added_snapshot_id": int64(2), "added_files_count": 1, "added_rows_count": int64(4), "first_row_id": nil},
	)
	md := `{"metadata":{"location":"` + loc + `","current-snapshot-id":2,"schemas":[],"snapshots":[{"snapshot-id":2,"manifest-list":"` + loc + `/m/list.avro"}]}}`
	res, err := Inspect(context.Background(), []byte(md), "", func(_ context.Context, _, key string) ([]byte, error) { return objects[key], nil }, DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	if s := res.Summary; s.LiveRecords != 6 || s.LiveRecordsUpperBound || s.DeleteSize != 100 || s.PositionDeletes != 1 || s.DeletionVectors != 0 {
		t.Fatalf("summary: %+v", s)
	}
	for _, f := range res.Files {
		if f.FirstRowID != nil {
			t.Errorf("pre-v3 file with first_row_id: %+v", f)
		}
	}
}
