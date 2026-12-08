package source

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"runtime"
	"sort"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/iceberg-go"
	"github.com/xuri/excelize/v2"
)

// allocated returns the bytes fn allocates.
func allocated(fn func()) uint64 {
	var a, b runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&a)
	fn()
	runtime.ReadMemStats(&b)
	return b.TotalAlloc - a.TotalAlloc
}

var oneCol = schemaOf(opt("a", iceberg.PrimitiveTypes.String))

func openErr(data []byte, lim Limits, header bool) error {
	h := header
	rdr, err := Open(context.Background(), Options{Format: XLSX, FormatVersion: 2, XLSX: XLSXOptions{Header: &h}},
		Input{ReaderAt: bytes.NewReader(data), Size: int64(len(data))}, oneCol,
		[]ColumnMapping{{Table: "a", File: map[bool]string{true: "a", false: "col_1"}[header]}}, memory.DefaultAllocator, lim, 0)
	if err != nil {
		return err
	}
	defer rdr.Release()
	for rdr.Next() {
	}
	return rdr.Err()
}

// patchCentral rewrites a field of the central directory entry of a part.
func patchCentral(t *testing.T, data []byte, name string, off int, v uint32) []byte {
	t.Helper()
	out := bytes.Clone(data)
	for i := 0; i+46 < len(out); i++ {
		if binary.LittleEndian.Uint32(out[i:]) != 0x02014b50 {
			continue
		}
		n := int(binary.LittleEndian.Uint16(out[i+28:]))
		if string(out[i+46:i+46+n]) == name {
			binary.LittleEndian.PutUint32(out[i+off:], v)
			return out
		}
	}
	t.Fatalf("no central entry %s", name)
	return nil
}

func TestXLSXHostile(t *testing.T) {
	header := row(1, cellInline("A1", "a"))

	t.Run("bomb: declared size over the cap", func(t *testing.T) {
		// 64 MiB of markup deflates to ~64 KiB.
		data := rawBook{sheets: []rawSheet{{name: "S", data: header + strings.Repeat("<x/>", 16<<20)}}}.build(t)
		if len(data) > 1<<20 {
			t.Fatalf("bomb is %d bytes", len(data))
		}
		var err error
		n := allocated(func() { err = openErr(data, Limits{MaxInflated: 8 << 20}, true) })
		if !errors.Is(err, ErrLimit) || !strings.Contains(err.Error(), "decompresses to") {
			t.Fatalf("%v", err)
		}
		if n > 4<<20 {
			t.Fatalf("allocated %d bytes before refusing", n)
		}
	})

	t.Run("bomb: entry lies about its size", func(t *testing.T) {
		data := rawBook{sheets: []rawSheet{{name: "S", data: header + strings.Repeat("<x/>", 1<<20)}}}.build(t)
		data = patchCentral(t, data, "xl/worksheets/sheet1.xml", 24, 4096) // uncompressed size
		var err error
		n := allocated(func() { err = openErr(data, Limits{}, true) })
		if !errors.Is(err, ErrFormat) || !strings.Contains(err.Error(), "larger than its zip entry says") {
			t.Fatalf("%v", err)
		}
		if n > 4<<20 {
			t.Fatalf("allocated %d bytes", n)
		}
	})

	t.Run("bomb: total over the cap across parts", func(t *testing.T) {
		b := rawBook{sheets: []rawSheet{{name: "S", data: header + strings.Repeat("<x/>", 1<<20)}},
			sst: []string{"<t>" + strings.Repeat("y", 1000) + "</t>"}}
		b.sst = append(b.sst, strings.Split(strings.Repeat("<t>z</t>,", 1<<18), ",")...)
		data := b.build(t)
		if err := openErr(data, Limits{MaxInflated: 5 << 20}, true); !errors.Is(err, ErrLimit) {
			t.Fatalf("%v", err)
		}
	})

	t.Run("too many entries", func(t *testing.T) {
		parts := rawBook{sheets: []rawSheet{{name: "S", data: header}}}.parts()
		for i := range maxZipEntries {
			parts = append(parts, zipPart{name: fmt.Sprintf("xl/media/x%d", i), store: true})
		}
		data := zipOf(t, parts)
		if _, err := inferXLSXBytes(t, data, XLSXOptions{}, 2); !errors.Is(err, ErrLimit) || !strings.Contains(err.Error(), "parts") {
			t.Fatalf("%v", err)
		}
	})

	t.Run("forged directory claims", func(t *testing.T) {
		good := rawBook{sheets: []rawSheet{{name: "S", data: header}}}.build(t)
		eocd := bytes.LastIndex(good, []byte{0x50, 0x4b, 0x05, 0x06})
		for name, patch := range map[string]func(b []byte){
			"entries": func(b []byte) {
				binary.LittleEndian.PutUint16(b[eocd+8:], 60000)
				binary.LittleEndian.PutUint16(b[eocd+10:], 60000)
			},
			"directory size": func(b []byte) { binary.LittleEndian.PutUint32(b[eocd+12:], 1<<30) },
			"zip64 entries": func(b []byte) {
				// A zip64 end record claiming 2^40 entries.
				binary.LittleEndian.PutUint16(b[eocd+10:], 0xFFFF)
			},
		} {
			data := bytes.Clone(good)
			patch(data)
			var err error
			n := allocated(func() { _, err = inferXLSXBytes(t, data, XLSXOptions{}, 2) })
			if !errors.Is(err, ErrLimit) && !errors.Is(err, ErrFormat) {
				t.Errorf("%s: %v", name, err)
			}
			if n > 1<<20 {
				t.Errorf("%s: allocated %d bytes", name, n)
			}
		}
		// A real zip64 end record with a huge count is refused by the count.
		data := bytes.Clone(good)
		binary.LittleEndian.PutUint16(data[eocd+10:], 0xFFFF)
		z64 := make([]byte, 56)
		binary.LittleEndian.PutUint32(z64, 0x06064b50)
		binary.LittleEndian.PutUint64(z64[32:], 1<<40)
		binary.LittleEndian.PutUint64(z64[40:], 100)
		loc := make([]byte, 20)
		binary.LittleEndian.PutUint32(loc, 0x07064b50)
		binary.LittleEndian.PutUint64(loc[8:], uint64(eocd))
		data = append(append(append(data[:eocd:eocd], z64...), loc...), data[eocd:]...)
		if _, err := inferXLSXBytes(t, data, XLSXOptions{}, 2); !errors.Is(err, ErrLimit) {
			t.Errorf("zip64: %v", err)
		}
	})

	t.Run("shared strings over the cap", func(t *testing.T) {
		defer func(a, b, c int) { maxSharedStringsText, maxSharedStrings, maxSampleSharedText = a, b, c }(maxSharedStringsText, maxSharedStrings, maxSampleSharedText)
		maxSharedStringsText, maxSampleSharedText = 4096, 4096
		sst := []string{"<t>a</t>"}
		for i := range 2000 {
			sst = append(sst, fmt.Sprintf("<t>value %d</t>", i))
		}
		data := rawBook{sst: sst, sheets: []rawSheet{{name: "S", data: row(1, cellS("A1", 0)) + row(2, cellS("A2", 1)) + row(3, cellS("A3", 1999))}}}.build(t)
		if err := openErr(data, Limits{}, true); !errors.Is(err, ErrLimit) || !strings.Contains(err.Error(), "shared strings") {
			t.Fatalf("open: %v", err)
		}
		// A preview keeps what fits and ends at the first string it lacks.
		p, err := inferXLSXBytes(t, data, XLSXOptions{}, 2)
		if err != nil || len(p.Rows) != 1 {
			t.Fatalf("preview: %v %v", p, err)
		}
		maxSharedStrings = 100
		if err := openErr(data, Limits{}, true); !errors.Is(err, ErrLimit) {
			t.Fatalf("count: %v", err)
		}
	})

	t.Run("claims are not allocated", func(t *testing.T) {
		data := rawBook{
			sst: []string{"<t>a</t>"},
			sheets: []rawSheet{{name: "S", head: `<dimension ref="A1:XFD1048576"/>`,
				data: row(1, cellS("A1", 0)) + row(1048576, `<c r="A1048576" t="inlineStr"><is><t>far</t></is></c>`)}},
			extra: map[string]string{},
		}.parts()
		for i, p := range data {
			if p.name == "xl/sharedStrings.xml" {
				data[i].data = bytes.Replace(p.data, []byte(`uniqueCount="1"`), []byte(`uniqueCount="4000000000"`), 1)
			}
		}
		file := zipOf(t, data)
		var out []string
		var err error
		n := allocated(func() {
			out, err = openXLSXBytes(t, file, oneCol, Options{}, []string{"a"})
		})
		if err != nil || strings.Join(out, ",") != "far" {
			t.Fatalf("%v %v", out, err)
		}
		if n > 8<<20 {
			t.Fatalf("allocated %d bytes", n)
		}
		wide := rawBook{sheets: []rawSheet{{name: "S", data: row(1, cellInline("A1", "a"), cellInline("XFD1", "z"))}}}.build(t)
		if _, err := inferXLSXBytes(t, wide, XLSXOptions{}, 2); !errors.Is(err, ErrLimit) {
			t.Fatalf("wide header: %v", err)
		}
	})

	t.Run("long value and deep nesting", func(t *testing.T) {
		long := rawBook{sheets: []rawSheet{{name: "S", data: header + row(2, `<c r="A2" t="str"><v>`+strings.Repeat("v", 2<<20)+`</v></c>`)}}}.build(t)
		if err := openErr(long, Limits{}, true); !errors.Is(err, ErrLimit) {
			t.Fatalf("long: %v", err)
		}
		deep := rawBook{sheets: []rawSheet{{name: "S", data: header + strings.Repeat("<x>", 100) + strings.Repeat("</x>", 100)}}}.build(t)
		if err := openErr(deep, Limits{}, true); !errors.Is(err, ErrLimit) {
			t.Fatalf("deep: %v", err)
		}
		// An entity declaration is not expanded (encoding/xml has no DTD support).
		ent := rawBook{sheets: []rawSheet{{name: "S", data: header + row(2, `<c r="A2" t="str"><v>&lol;</v></c>`)}}}.build(t)
		if err := openErr(ent, Limits{}, true); !errors.Is(err, ErrFormat) {
			t.Fatalf("entity: %v", err)
		}
	})

	t.Run("unsupported compression and encryption", func(t *testing.T) {
		parts := rawBook{sheets: []rawSheet{{name: "S", data: header}}}.parts()
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		for _, p := range parts {
			h := &zip.FileHeader{Name: p.name, Method: zip.Deflate}
			if strings.Contains(p.name, "worksheets") {
				h = &zip.FileHeader{Name: p.name, Method: 12, CRC32: crc32.ChecksumIEEE(p.data),
					CompressedSize64: uint64(len(p.data)), UncompressedSize64: uint64(len(p.data))}
				w, err := zw.CreateRaw(h)
				must(t, err)
				_, _ = w.Write(p.data)
				continue
			}
			w, err := zw.CreateHeader(h)
			must(t, err)
			_, _ = w.Write(p.data)
		}
		must(t, zw.Close())
		if _, err := inferXLSXBytes(t, buf.Bytes(), XLSXOptions{}, 2); !errors.Is(err, ErrFormat) || !strings.Contains(err.Error(), "compression method") {
			t.Fatalf("%v", err)
		}
	})
}

// xlsxSampleOf mimics the browser (frontend/src/lib/load.ts xlsxSample): the
// first bytes, the zip directory, the small parts whole, and the start of
// the shared strings and of each worksheet.
func xlsxSampleOf(t *testing.T, data []byte, sstBudget, sheetBudget int64) ([]byte, []ByteRange) {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	must(t, err)
	size := int64(len(data))
	type rg struct{ from, to int64 }
	var rs []rg
	rs = append(rs, rg{0, min(size, 1024)})
	for _, f := range zr.File {
		off, err := f.DataOffset()
		must(t, err)
		name := strings.ToLower(f.Name)
		budget := int64(f.CompressedSize64)
		switch {
		case strings.Contains(name, "worksheets/"):
			budget = min(budget, sheetBudget)
		case strings.HasSuffix(name, "sharedstrings.xml"):
			budget = min(budget, sstBudget)
		case strings.HasSuffix(name, ".rels"), strings.HasSuffix(name, "workbook.xml"), strings.HasSuffix(name, "styles.xml"):
		default:
			continue
		}
		start := localHeaderOffset(t, data, f.Name)
		rs = append(rs, rg{start, off + budget})
	}
	rs = append(rs, rg{max(0, size-66<<10), size})
	sort.Slice(rs, func(i, j int) bool { return rs[i].from < rs[j].from })
	var merged []rg
	for _, r := range rs {
		if n := len(merged); n > 0 && r.from <= merged[n-1].to {
			merged[n-1].to = max(merged[n-1].to, r.to)
			continue
		}
		merged = append(merged, r)
	}
	var sample []byte
	var ranges []ByteRange
	for _, r := range merged {
		sample = append(sample, data[r.from:r.to]...)
		ranges = append(ranges, ByteRange{Offset: r.from, Length: r.to - r.from})
	}
	return sample, ranges
}

func localHeaderOffset(t *testing.T, data []byte, name string) int64 {
	t.Helper()
	for i := 0; i+46 < len(data); i++ {
		if binary.LittleEndian.Uint32(data[i:]) == 0x02014b50 {
			n := int(binary.LittleEndian.Uint16(data[i+28:]))
			if string(data[i+46:i+46+n]) == name {
				return int64(binary.LittleEndian.Uint32(data[i+42:]))
			}
		}
	}
	t.Fatalf("no entry %s", name)
	return 0
}

func TestXLSXSparseSample(t *testing.T) {
	f, write := newExcel(t)
	sw, err := f.NewStreamWriter("Sheet1")
	must(t, err)
	must(t, sw.SetRow("A1", []any{"id", "name", "amount", "ok"}))
	for i := 2; i <= 60000; i++ {
		cell, _ := excelize.CoordinatesToCellName(1, i)
		must(t, sw.SetRow(cell, []any{i, fmt.Sprintf("name %d with some text", i), float64(i) / 4, i%2 == 0}))
	}
	must(t, sw.Flush())
	data := write()
	sample, ranges := xlsxSampleOf(t, data, 64<<10, 32<<10)
	if len(sample) >= len(data)/2 {
		t.Fatalf("sample %d of %d bytes", len(sample), len(data))
	}
	p, err := Infer(context.Background(), Options{Format: XLSX, FormatVersion: 2, SampleRanges: ranges}, sample, int64(len(data)), Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(fieldsOf(p.Schema), " "); got != "id:long name:string amount:double ok:boolean" || len(p.Rows) != MaxPreviewRows {
		t.Fatalf("schema %s rows %d", got, len(p.Rows))
	}

	// Broken range lists are refused.
	for name, rs := range map[string][]ByteRange{
		"overlap": {{0, 10}, {5, 10}},
		"outside": {{int64(len(data)) - 5, 10}},
		"short":   {{0, 10}},
		"empty":   {{0, 0}},
	} {
		if _, err := Infer(context.Background(), Options{Format: XLSX, SampleRanges: rs}, sample, int64(len(data)), Limits{}); !errors.Is(err, ErrFormat) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Without ranges, a preview needs the whole file.
	if _, err := Infer(context.Background(), Options{Format: XLSX}, data[:1000], int64(len(data)), Limits{}); !errors.Is(err, ErrFormat) {
		t.Errorf("prefix: %v", err)
	}
	// Only the head and the directory: the preview says what is missing.
	size := int64(len(data))
	tail := size - 66<<10
	part := append(bytes.Clone(data[:1024]), data[tail:]...)
	_, err = Infer(context.Background(), Options{Format: XLSX, SampleRanges: []ByteRange{{0, 1024}, {tail, size - tail}}}, part, size, Limits{})
	if !errors.Is(err, ErrFormat) || !strings.Contains(err.Error(), "preview sample does not include") {
		t.Errorf("no parts: %v", err)
	}
}

func TestSparseReaderAt(t *testing.T) {
	sample := []byte("abcdefXYZ")
	s, err := newSparse(sample, []ByteRange{{0, 3}, {3, 3}, {10, 3}}, 13)
	must(t, err)
	if len(s.segs) != 2 {
		t.Fatalf("segments %d", len(s.segs))
	}
	buf := make([]byte, 4)
	if n, err := s.ReadAt(buf, 2); n != 4 || err != nil || string(buf) != "cdef" {
		t.Fatalf("%d %v %q", n, err, buf)
	}
	if n, err := s.ReadAt(buf, 4); n != 2 || !errors.Is(err, errSampleEnd) {
		t.Fatalf("gap: %d %v", n, err)
	}
	if n, err := s.ReadAt(buf, 11); n != 2 || err == nil || errors.Is(err, errSampleEnd) {
		t.Fatalf("end: %d %v", n, err)
	}
	if _, err := s.ReadAt(buf, 7); !errors.Is(err, errSampleEnd) {
		t.Fatalf("hole: %v", err)
	}
}
