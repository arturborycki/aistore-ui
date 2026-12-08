package inspect

import (
	"bytes"
	"encoding/binary"
	"errors"
	"strings"
	"testing"

	"github.com/pierrec/lz4/v4"
)

// puffinFile builds a Puffin file: Magic, blob bytes, then the footer
// Magic FooterPayload FooterPayloadSize Flags Magic (puffin-spec.md).
func puffinFile(blobs []byte, payload []byte, flags byte) (file []byte, footerSize int) {
	var footer bytes.Buffer
	footer.WriteString(puffinMagic)
	footer.Write(payload)
	_ = binary.Write(&footer, binary.LittleEndian, int32(len(payload)))
	footer.Write([]byte{flags, 0, 0, 0})
	footer.WriteString(puffinMagic)
	return cat([]byte(puffinMagic), blobs, footer.Bytes()), footer.Len()
}

const thetaPayload = `{"blobs":[{"type":"apache-datasketches-theta-v1","fields":[1],"snapshot-id":1152921504606846977,"sequence-number":3,"offset":4,"length":10,"properties":{"ndv":"42"}},
 {"type":"apache-datasketches-theta-v1","fields":[2],"snapshot-id":1152921504606846977,"sequence-number":3,"offset":14,"length":6,"compression-codec":"zstd"}],
 "properties":{"created-by":"Trino version 476"}}`

func TestParseStatistics(t *testing.T) {
	ts, err := ParseStatistics([]byte(`{"metadata":{"location":"s3://wh/ns/t","statistics":[{"snapshot-id":1152921504606846977,"statistics-path":"s3://wh/ns/t/metadata/s.stats","file-size-in-bytes":120,"file-footer-size-in-bytes":96,"key-metadata":"AAE=",
		"blob-metadata":[{"type":"apache-datasketches-theta-v1","snapshot-id":1152921504606846977,"sequence-number":3,"fields":[1,2],"properties":{"ndv":"42"}}]}],
		"partition-statistics":[{"snapshot-id":1152921504606846977,"statistics-path":"s3://wh/ns/t/metadata/p.parquet","file-size-in-bytes":512}]}}`))
	if err != nil {
		t.Fatal(err)
	}
	s, ok := ts.Find("s3://wh/ns/t/metadata/s.stats")
	if !ok || s.SnapshotID.String() != "1152921504606846977" || s.FileSize != 120 || s.FooterSize != 96 || len(s.BlobMetadata) != 1 || s.BlobMetadata[0].Properties["ndv"] != "42" || len(s.BlobMetadata[0].Fields) != 2 {
		t.Fatalf("statistics: %+v", s)
	}
	if _, ok := ts.Find("s3://wh/ns/t/metadata/p.parquet"); ok {
		t.Fatal("a partition statistics file is not a Puffin statistics file")
	}
	if len(ts.PartitionStatistics) != 1 || ts.PartitionStatistics[0].FileSize != 512 {
		t.Fatalf("partition statistics: %+v", ts.PartitionStatistics)
	}
	empty, err := ParseStatistics([]byte(`{"metadata":{"location":"s3://wh/t"}}`))
	if err != nil || len(empty.Statistics) != 0 || len(empty.PartitionStatistics) != 0 {
		t.Fatalf("no statistics: %+v %v", empty, err)
	}
	if _, err := ParseStatistics([]byte(`{"metadata":{"statistics":{}}}`)); err == nil {
		t.Fatal("malformed statistics accepted")
	}
}

func TestParsePuffinFooter(t *testing.T) {
	file, fs := puffinFile(make([]byte, 16), []byte(thetaPayload), 0)
	f, err := ParsePuffinFooter(file[len(file)-fs:], int64(len(file)))
	if err != nil {
		t.Fatal(err)
	}
	if f.Compressed || f.PayloadSize != len(thetaPayload) || len(f.Blobs) != 2 || f.Properties["created-by"] != "Trino version 476" || len(f.Problems) != 0 {
		t.Fatalf("footer: %+v", f)
	}
	b := f.Blobs[0]
	if b.SnapshotID != "1152921504606846977" || b.SequenceNumber != "3" || b.Offset != 4 || b.Length != 10 || b.Properties["ndv"] != "42" || f.Blobs[1].CompressionCodec != "zstd" {
		t.Fatalf("blob: %+v", b)
	}

	// An LZ4-compressed payload (flag bit 0), as a single LZ4 frame.
	var z bytes.Buffer
	w := lz4.NewWriter(&z)
	_, _ = w.Write([]byte(thetaPayload))
	_ = w.Close()
	file, fs = puffinFile(make([]byte, 16), z.Bytes(), 1)
	f, err = ParsePuffinFooter(file[len(file)-fs:], int64(len(file)))
	if err != nil || !f.Compressed || len(f.Blobs) != 2 {
		t.Fatalf("compressed footer: %+v %v", f, err)
	}

	// A blob beyond the blob area and reserved flags are reported, not fatal.
	file, fs = puffinFile(make([]byte, 4), []byte(thetaPayload), 0x80)
	f, err = ParsePuffinFooter(file[len(file)-fs:], int64(len(file)))
	if err != nil || len(f.Problems) != 3 || !strings.Contains(strings.Join(f.Problems, ";"), "outside the file's blob area") {
		t.Fatalf("problems: %+v %v", f, err)
	}
}

func TestParsePuffinFooterHostile(t *testing.T) {
	good, fs := puffinFile(make([]byte, 16), []byte(thetaPayload), 0)
	footer := good[len(good)-fs:]
	mod := func(f func(b []byte)) []byte {
		b := append([]byte(nil), footer...)
		f(b)
		return b
	}
	var bomb bytes.Buffer
	w := lz4.NewWriter(&bomb)
	_, _ = w.Write(bytes.Repeat([]byte{' '}, maxPuffinPayload+1024))
	_ = w.Close()
	_, bombSize := puffinFile(nil, bomb.Bytes(), 1)
	bombFile, _ := puffinFile(nil, bomb.Bytes(), 1)
	cases := map[string]struct {
		footer   []byte
		fileSize int64
	}{
		"too short":                {footer[:12], 100},
		"too long":                 {make([]byte, MaxPuffinFooter+1), MaxPuffinFooter + 100},
		"file smaller":             {footer, int64(len(footer)) + 3},
		"leading magic":            {mod(func(b []byte) { b[0] = 'X' }), int64(len(good))},
		"trailing magic":           {mod(func(b []byte) { b[len(b)-1] = 'X' }), int64(len(good))},
		"payload size too big":     {mod(func(b []byte) { binary.LittleEndian.PutUint32(b[len(b)-12:], uint32(len(b))) }), int64(len(good))},
		"negative payload size":    {mod(func(b []byte) { binary.LittleEndian.PutUint32(b[len(b)-12:], 0xffffffff) }), int64(len(good))},
		"not JSON":                 {mod(func(b []byte) { b[4] = '[' }), int64(len(good))},
		"compressed flag, not LZ4": {mod(func(b []byte) { b[len(b)-8] = 1 }), int64(len(good))},
		"decompression bomb":       {bombFile[len(bombFile)-bombSize:], int64(len(bombFile))},
	}
	for name, c := range cases {
		if _, err := ParsePuffinFooter(c.footer, c.fileSize); !errors.Is(err, ErrBadFooter) {
			t.Errorf("%s: got %v", name, err)
		}
	}
	noBlobs, n := puffinFile(nil, []byte(`{"properties":{}}`), 0)
	if _, err := ParsePuffinFooter(noBlobs[len(noBlobs)-n:], int64(len(noBlobs))); !errors.Is(err, ErrBadFooter) {
		t.Errorf("no blobs list: %v", err)
	}
	for _, r := range []struct{ file, footer int64 }{{100, 15}, {100, MaxPuffinFooter + 1}, {19, 16}, {-1, 16}} {
		if CheckFooterRange(r.file, r.footer) == nil {
			t.Errorf("range %+v accepted", r)
		}
	}
	if CheckFooterRange(20, 16) != nil {
		t.Error("minimal file refused")
	}
}
