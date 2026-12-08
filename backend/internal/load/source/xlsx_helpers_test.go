package source

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/iceberg-go"
	"github.com/xuri/excelize/v2"
)

// rawBook writes a workbook from hand-written XML, for the cell forms a
// spreadsheet library does not write on request (cached formula values,
// error cells, inline strings with phonetic runs, the 1904 date system...).
type rawBook struct {
	sheets   []rawSheet
	sst      []string // <si> inner XML
	numFmts  string   // <numFmt/> elements
	xfs      []int    // numFmtId of each cellXfs entry (style index = position)
	date1904 bool
	extra    map[string]string // more parts
}

type rawSheet struct {
	name string
	data string // inside <sheetData>
	tail string // after </sheetData> (mergeCells...)
	head string // before <sheetData> (dimension...)
}

type zipPart struct {
	name string
	data []byte
	// store writes the part uncompressed.
	store bool
}

func zipOf(t testing.TB, parts []zipPart) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, p := range parts {
		m := zip.Deflate
		if p.store {
			m = zip.Store
		}
		w, err := zw.CreateHeader(&zip.FileHeader{Name: p.name, Method: m})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(p.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func (b rawBook) parts() []zipPart {
	var rels, sheets strings.Builder
	var out []zipPart
	for i, s := range b.sheets {
		fmt.Fprintf(&rels, `<Relationship Id="rId%d" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet%d.xml"/>`, i+1, i+1)
		fmt.Fprintf(&sheets, `<sheet name="%s" sheetId="%d" r:id="rId%d"/>`, s.name, i+1, i+1)
		out = append(out, zipPart{name: fmt.Sprintf("xl/worksheets/sheet%d.xml", i+1), data: []byte(
			`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` +
				`<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">` +
				s.head + `<sheetData>` + s.data + `</sheetData>` + s.tail + `</worksheet>`)})
	}
	rels.WriteString(`<Relationship Id="rIdS" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/styles" Target="styles.xml"/>`)
	if b.sst != nil {
		rels.WriteString(`<Relationship Id="rIdT" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/sharedStrings" Target="/xl/sharedStrings.xml"/>`)
		var sst strings.Builder
		fmt.Fprintf(&sst, `<sst xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" count="%d" uniqueCount="%d">`, len(b.sst), len(b.sst))
		for _, s := range b.sst {
			sst.WriteString("<si>" + s + "</si>")
		}
		sst.WriteString("</sst>")
		out = append(out, zipPart{name: "xl/sharedStrings.xml", data: []byte(sst.String())})
	}
	var xfs strings.Builder
	xfs.WriteString(`<cellXfs>`)
	for _, id := range append([]int{0}, b.xfs...) {
		fmt.Fprintf(&xfs, `<xf numFmtId="%d" fontId="0"/>`, id)
	}
	xfs.WriteString(`</cellXfs>`)
	out = append(out, zipPart{name: "xl/styles.xml", data: []byte(`<styleSheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">` +
		`<numFmts>` + b.numFmts + `</numFmts><cellStyleXfs><xf numFmtId="14"/></cellStyleXfs>` + xfs.String() + `</styleSheet>`)})
	pr := ""
	if b.date1904 {
		pr = `<workbookPr date1904="1"/>`
	}
	out = append(out,
		zipPart{name: "[Content_Types].xml", data: []byte(`<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"/>`)},
		zipPart{name: "_rels/.rels", data: []byte(`<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="xl/workbook.xml"/></Relationships>`)},
		zipPart{name: "xl/workbook.xml", data: []byte(`<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">` + pr + `<sheets>` + sheets.String() + `</sheets></workbook>`)},
		zipPart{name: "xl/_rels/workbook.xml.rels", data: []byte(`<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">` + rels.String() + `</Relationships>`)},
	)
	for name, data := range b.extra {
		out = append(out, zipPart{name: name, data: []byte(data)})
	}
	return out
}

func (b rawBook) build(t testing.TB) []byte {
	t.Helper()
	return zipOf(t, b.parts())
}

// newExcel returns an excelize workbook and a function that writes it.
func newExcel(t testing.TB) (*excelize.File, func() []byte) {
	t.Helper()
	f := excelize.NewFile()
	t.Cleanup(func() { _ = f.Close() })
	return f, func() []byte {
		buf, err := f.WriteToBuffer()
		if err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func inferXLSXBytes(t testing.TB, data []byte, x XLSXOptions, fv int) (*Preview, error) {
	t.Helper()
	return Infer(context.Background(), Options{Format: XLSX, XLSX: x, FormatVersion: fv}, data, int64(len(data)), Limits{})
}

// openXLSXBytes reads a workbook into target with the default mapping by
// the preview's column names.
func openXLSXBytes(t *testing.T, data []byte, target *iceberg.Schema, opts Options, columns []string) ([]string, error) {
	t.Helper()
	mem := memory.NewCheckedAllocator(memory.NewGoAllocator())
	defer mem.AssertSize(t, 0)
	opts.Format = XLSX
	if opts.FormatVersion == 0 {
		opts.FormatVersion = 2
	}
	rdr, err := Open(context.Background(), opts, Input{ReaderAt: bytes.NewReader(data), Size: int64(len(data))}, target,
		DefaultMapping(target, columns), mem, Limits{}, 3)
	if err != nil {
		return nil, err
	}
	return readAll(t, rdr)
}

// openXLSXReader opens a reader (the caller drains and releases it).
func openXLSXReader(t *testing.T, data []byte, target *iceberg.Schema, opts Options, columns []string) (array.RecordReader, error) {
	t.Helper()
	opts.Format = XLSX
	if opts.FormatVersion == 0 {
		opts.FormatVersion = 2
	}
	return Open(context.Background(), opts, Input{ReaderAt: bytes.NewReader(data), Size: int64(len(data))}, target,
		DefaultMapping(target, columns), memory.DefaultAllocator, Limits{}, 3)
}

func row(r int, cells ...string) string {
	return fmt.Sprintf(`<row r="%d">%s</row>`, r, strings.Join(cells, ""))
}

func cellN(ref, v string) string { return `<c r="` + ref + `"><v>` + v + `</v></c>` }
func cellS(ref string, i int) string {
	return fmt.Sprintf(`<c r="%s" t="s"><v>%d</v></c>`, ref, i)
}
func cellStyled(ref string, style int, v string) string {
	return fmt.Sprintf(`<c r="%s" s="%d"><v>%s</v></c>`, ref, style, v)
}
func cellInline(ref, text string) string {
	return `<c r="` + ref + `" t="inlineStr"><is><t>` + text + `</t></is></c>`
}
