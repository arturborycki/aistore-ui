package aistortest

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math/rand"
	"strconv"
)

// Table statistics the fake seeds on format v3 tables, as engines write them
// with ANALYZE / compute_table_stats: a Puffin file of theta sketches for the
// current snapshot and an earlier one, registered in the table metadata
// `statistics`, plus a partition statistics file for the current snapshot.

// puffin builds a Puffin file (puffin-spec.md): Magic, the blobs, then the
// footer Magic FooterPayload FooterPayloadSize Flags Magic with an
// uncompressed JSON payload. It returns the file and the footer size.
func puffin(blobs [][]byte, payload map[string]any) ([]byte, int) {
	var file bytes.Buffer
	file.WriteString("PFA1")
	for _, b := range blobs {
		file.Write(b)
	}
	p, _ := json.Marshal(payload)
	start := file.Len()
	file.WriteString("PFA1")
	file.Write(p)
	_ = binary.Write(&file, binary.LittleEndian, int32(len(p)))
	file.Write([]byte{0, 0, 0, 0})
	file.WriteString("PFA1")
	return file.Bytes(), file.Len() - start
}

// statsFile builds the Puffin statistics file of one snapshot: an
// apache-datasketches-theta-v1 blob (placeholder bytes) per field.
func statsFile(r *rand.Rand, snapshotID int64, seq int, fields []int, writer string) (file []byte, footer int, blobMeta []any) {
	var blobs [][]byte
	var footerBlobs []any
	offset := 4
	for _, id := range fields {
		blob := bytes.Repeat([]byte{byte(id)}, 24+r.Intn(40))
		ndv := strconv.Itoa(10 + r.Intn(100000))
		meta := map[string]any{"type": "apache-datasketches-theta-v1", "snapshot-id": snapshotID, "sequence-number": seq, "fields": []int{id}, "properties": map[string]any{"ndv": ndv}}
		blobMeta = append(blobMeta, meta)
		fb := map[string]any{"offset": offset, "length": len(blob)}
		for k, v := range meta {
			fb[k] = v
		}
		footerBlobs = append(footerBlobs, fb)
		blobs = append(blobs, blob)
		offset += len(blob)
	}
	file, footer = puffin(blobs, map[string]any{"blobs": footerBlobs, "properties": map[string]any{"created-by": writer}})
	return file, footer, blobMeta
}

// seedStatistics adds statistics, partition statistics and (for some tables)
// encryption keys to v3 table metadata md, and returns the Puffin objects to
// store (path → bytes).
func seedStatistics(md map[string]any, snaps []any, ix int, loc string) map[string][]byte {
	r := seeded(loc, "statistics")
	objects := map[string][]byte{}
	var stats, parts []any
	n := len(snaps)
	for k, si := range []int{n - 1, n - 3} {
		if si < 0 {
			continue
		}
		s := snaps[si].(map[string]any)
		id := s["snapshot-id"].(int64)
		writer := "Trino version 476"
		if k == 1 {
			writer = "Spark 3.5.4 (compute_table_stats)"
		}
		file, footer, blobs := statsFile(r, id, s["sequence-number"].(int), []int{1, 2}, writer)
		path := fmt.Sprintf("%s/metadata/%d-%s.stats", loc, id, fakeUUID(loc + strconv.Itoa(si))[:8])
		objects[path] = file
		stats = append(stats, map[string]any{"snapshot-id": id, "statistics-path": path, "file-size-in-bytes": len(file), "file-footer-size-in-bytes": footer, "blob-metadata": blobs})
		if k == 0 {
			parts = append(parts, map[string]any{"snapshot-id": id, "statistics-path": fmt.Sprintf("%s/metadata/partition-stats-%d.parquet", loc, id), "file-size-in-bytes": 2048 + r.Intn(4096)})
		}
	}
	md["statistics"], md["partition-statistics"] = stats, parts
	// Table encryption keys (v3): metadata only; key material stays opaque.
	if ix%3 == 1 {
		key := make([]byte, 48)
		r.Read(key)
		md["encryption-keys"] = []any{
			map[string]any{"key-id": "tk-" + fakeUUID(loc)[:8], "encrypted-key-metadata": base64.StdEncoding.EncodeToString(key), "encrypted-by-id": "aistor-kms-master",
				"properties": map[string]any{"kms": "aistor"}},
		}
		for _, s := range snaps[max(0, n-2):] {
			s.(map[string]any)["key-id"] = "tk-" + fakeUUID(loc)[:8]
		}
	}
	return objects
}

// statisticsUpdate applies remove-statistics and remove-partition-statistics.
func statisticsUpdate(md, up map[string]any) error {
	key := "statistics"
	if up["action"] == "remove-partition-statistics" {
		key = "partition-statistics"
	}
	id, ok := num(up["snapshot-id"])
	if !ok {
		return fmt.Errorf("snapshot-id is required")
	}
	out := []any{}
	for _, e := range arr(md[key]) {
		if v, _ := num(obj(e)["snapshot-id"]); v != id {
			out = append(out, e)
		}
	}
	md[key] = out
	return nil
}
