package inspect

// Table statistics files (Puffin) registered in table metadata, and the
// reading of a Puffin file's footer.
//
// Puffin layout (puffin-spec.md): Magic Blob₁ … Blobₙ Footer, where
// Footer = Magic FooterPayload FooterPayloadSize Flags Magic; Magic is
// "PFA1"; FooterPayloadSize and Flags are 4-byte little-endian integers;
// bit 0 of the first Flags byte marks an LZ4-compressed payload (a single
// LZ4 frame); the payload is UTF-8 JSON {"blobs": [...], "properties": {...}}.
// The table metadata records file-footer-size-in-bytes ("Total size of the
// statistics file's footer (not the footer payload size)"), so the footer is
// read with one range request of exactly that size from the end of the file.

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/pierrec/lz4/v4"
)

const puffinMagic = "PFA1"

// puffinFooterOverhead is the footer without its payload: two magics, the
// payload size and the flags.
const puffinFooterOverhead = 4 + 4 + 4 + 4

// MaxPuffinFooter bounds the footer read from storage, and
// maxPuffinPayload the decompressed payload. Statistics footers list a few
// blobs per column, typically well under 64 KiB.
const (
	MaxPuffinFooter  = 1 << 20
	maxPuffinPayload = 4 << 20
)

// BlobMetadata describes one blob, as table metadata (blob-metadata) and the
// Puffin footer list it.
type BlobMetadata struct {
	Type             string            `json:"type"`
	SnapshotID       json.Number       `json:"snapshot-id"`
	SequenceNumber   json.Number       `json:"sequence-number"`
	Fields           []int             `json:"fields"`
	Properties       map[string]string `json:"properties,omitempty"`
	Offset           *int64            `json:"offset,omitempty"`            // footer only
	Length           *int64            `json:"length,omitempty"`            // footer only
	CompressionCodec string            `json:"compression-codec,omitempty"` // footer only
}

// StatisticsFile is an entry of table metadata `statistics`.
type StatisticsFile struct {
	SnapshotID   json.Number    `json:"snapshot-id"`
	Path         string         `json:"statistics-path"`
	FileSize     int64          `json:"file-size-in-bytes"`
	FooterSize   int64          `json:"file-footer-size-in-bytes"`
	KeyMetadata  string         `json:"key-metadata,omitempty"`
	BlobMetadata []BlobMetadata `json:"blob-metadata"`
}

// PartitionStatisticsFile is an entry of table metadata `partition-statistics`.
type PartitionStatisticsFile struct {
	SnapshotID json.Number `json:"snapshot-id"`
	Path       string      `json:"statistics-path"`
	FileSize   int64       `json:"file-size-in-bytes"`
}

// TableStatistics is what table metadata says about statistics files.
type TableStatistics struct {
	Location            string                    `json:"location"`
	Statistics          []StatisticsFile          `json:"statistics"`
	PartitionStatistics []PartitionStatisticsFile `json:"partition-statistics"`
}

// ParseStatistics reads the statistics and partition-statistics lists of a
// LoadTable response. Absent lists are empty.
func ParseStatistics(loadResult []byte) (*TableStatistics, error) {
	var lr struct {
		Metadata TableStatistics `json:"metadata"`
	}
	dec := json.NewDecoder(bytes.NewReader(loadResult))
	dec.UseNumber()
	if err := dec.Decode(&lr); err != nil {
		return nil, fmt.Errorf("table metadata: %w", err)
	}
	return &lr.Metadata, nil
}

// Find returns the statistics file registered under path.
func (t *TableStatistics) Find(path string) (StatisticsFile, bool) {
	for _, s := range t.Statistics {
		if s.Path == path {
			return s, true
		}
	}
	return StatisticsFile{}, false
}

// PuffinFooter is a decoded Puffin footer.
type PuffinFooter struct {
	Blobs       []PuffinBlob      `json:"blobs"`
	Properties  map[string]string `json:"properties,omitempty"`
	PayloadSize int               `json:"payloadSize"`
	Compressed  bool              `json:"compressed"`
	// Problems are inconsistencies that do not prevent reading the footer,
	// e.g. a blob that lies outside the file.
	Problems []string `json:"problems,omitempty"`
}

// PuffinBlob is a footer blob as returned to the browser (snapshot id as a
// string: it is 64-bit).
type PuffinBlob struct {
	Type             string            `json:"type"`
	Fields           []int             `json:"fields"`
	SnapshotID       string            `json:"snapshotId"`
	SequenceNumber   string            `json:"sequenceNumber"`
	Offset           int64             `json:"offset"`
	Length           int64             `json:"length"`
	CompressionCodec string            `json:"compressionCodec,omitempty"`
	Properties       map[string]string `json:"properties,omitempty"`
}

// ErrBadFooter means the bytes are not a valid Puffin footer.
var ErrBadFooter = errors.New("not a valid Puffin footer")

func badFooter(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrBadFooter, fmt.Sprintf(format, a...))
}

// CheckFooterRange validates the sizes recorded in table metadata before
// anything is read or allocated: the footer must be at least the fixed
// overhead, at most MaxPuffinFooter, and fit in the file after the leading
// magic.
func CheckFooterRange(fileSize, footerSize int64) error {
	switch {
	case footerSize < puffinFooterOverhead:
		return badFooter("the recorded footer size %d is smaller than the minimum of %d bytes", footerSize, puffinFooterOverhead)
	case footerSize > MaxPuffinFooter:
		return badFooter("the recorded footer size %d is larger than the %d bytes this server reads", footerSize, MaxPuffinFooter)
	case fileSize < footerSize+int64(len(puffinMagic)):
		return badFooter("the recorded file size %d cannot hold a %d-byte footer", fileSize, footerSize)
	}
	return nil
}

// ParsePuffinFooter decodes footer, the last footerSize bytes of a Puffin
// file of fileSize bytes (both as recorded in table metadata).
func ParsePuffinFooter(footer []byte, fileSize int64) (*PuffinFooter, error) {
	if err := CheckFooterRange(fileSize, int64(len(footer))); err != nil {
		return nil, err
	}
	n := len(footer)
	if string(footer[:4]) != puffinMagic || string(footer[n-4:]) != puffinMagic {
		return nil, badFooter("magic bytes missing (the recorded footer size may be wrong)")
	}
	size := int64(int32(binary.LittleEndian.Uint32(footer[n-12:])))
	flags := footer[n-8 : n-4]
	if size != int64(n-puffinFooterOverhead) {
		return nil, badFooter("payload size %d does not match the recorded footer size %d", size, n)
	}
	out := &PuffinFooter{PayloadSize: int(size), Compressed: flags[0]&1 == 1, Blobs: []PuffinBlob{}}
	if flags[0]&^1 != 0 || flags[1] != 0 || flags[2] != 0 || flags[3] != 0 {
		out.Problems = append(out.Problems, "reserved footer flags are set")
	}
	payload := footer[4 : 4+size]
	if out.Compressed {
		r := io.LimitReader(lz4.NewReader(bytes.NewReader(payload)), maxPuffinPayload+1)
		p, err := io.ReadAll(r)
		if err != nil {
			return nil, badFooter("LZ4 payload: %v", err)
		}
		if len(p) > maxPuffinPayload {
			return nil, badFooter("the decompressed payload is larger than %d bytes", maxPuffinPayload)
		}
		payload = p
	}
	var fm struct {
		Blobs      []BlobMetadata    `json:"blobs"`
		Properties map[string]string `json:"properties"`
	}
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.UseNumber()
	if err := dec.Decode(&fm); err != nil {
		return nil, badFooter("payload JSON: %v", err)
	}
	if fm.Blobs == nil {
		return nil, badFooter("payload has no blobs list")
	}
	out.Properties = fm.Properties
	blobArea := fileSize - int64(n) // blobs lie between the leading magic and the footer
	for i, b := range fm.Blobs {
		pb := PuffinBlob{Type: b.Type, Fields: b.Fields, SnapshotID: b.SnapshotID.String(), SequenceNumber: b.SequenceNumber.String(), CompressionCodec: b.CompressionCodec, Properties: b.Properties}
		if pb.Fields == nil {
			pb.Fields = []int{}
		}
		if b.Offset == nil || b.Length == nil {
			out.Problems = append(out.Problems, fmt.Sprintf("blob %d (%s) has no offset or length", i, b.Type))
		} else {
			pb.Offset, pb.Length = *b.Offset, *b.Length
			if pb.Offset < int64(len(puffinMagic)) || pb.Length < 0 || pb.Offset > blobArea-pb.Length {
				out.Problems = append(out.Problems, fmt.Sprintf("blob %d (%s) at offset %d, length %d lies outside the file's blob area", i, b.Type, pb.Offset, pb.Length))
			}
		}
		out.Blobs = append(out.Blobs, pb)
	}
	return out, nil
}
