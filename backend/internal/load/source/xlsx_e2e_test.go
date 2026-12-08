package source

import (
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

// e2eWorkbook is a small workbook written with excelize: numbers, text,
// booleans, Excel dates and date-times, an error cell and a merged range.
func e2eWorkbook(t testing.TB) []byte {
	f, write := newExcel(t)
	dateStyle, err := f.NewStyle(&excelize.Style{NumFmt: 14})
	must(t, err)
	tsStyle, err := f.NewStyle(&excelize.Style{NumFmt: 22})
	must(t, err)
	must(t, f.SetSheetName("Sheet1", "Orders"))
	must(t, f.SetSheetRow("Orders", "A1", &[]any{"id", "customer", "amount", "ordered", "at", "paid", "note"}))
	must(t, f.SetSheetRow("Orders", "A2", &[]any{1, "Zoë, \"quoted\"", 12.5, 46023, 46023.4375, true, "merged"}))
	must(t, f.SetSheetRow("Orders", "A3", &[]any{2, "b", 0.75, 46024, 46024.0, false}))
	must(t, f.SetSheetRow("Orders", "A5", &[]any{3, nil, -3, 46025, 46025.999988426}))
	must(t, f.MergeCell("Orders", "G2", "G3"))
	for _, r := range []int{2, 3, 5} {
		must(t, f.SetCellStyle("Orders", fmt.Sprintf("D%d", r), fmt.Sprintf("D%d", r), dateStyle))
		must(t, f.SetCellStyle("Orders", fmt.Sprintf("E%d", r), fmt.Sprintf("E%d", r), tsStyle))
	}
	return write()
}

// Feeds Open's batches into iceberg-go's Transaction.Append (v2 and v3), as
// the CSV, Parquet and NDJSON cases in e2e_test.go do, and reads them back.
func TestEndToEndAppendXLSX(t *testing.T) {
	data := e2eWorkbook(t)
	for _, fv := range []int{2, 3} {
		t.Run(fmt.Sprintf("v%d", fv), func(t *testing.T) {
			ctx := context.Background()
			p, err := Infer(ctx, Options{Format: XLSX, FormatVersion: fv}, data, int64(len(data)), Limits{})
			if err != nil {
				t.Fatal(err)
			}
			want := "id:long customer:string amount:double ordered:date at:timestamp paid:boolean note:string"
			if got := schemaStr(p.Schema); got != want {
				t.Fatalf("schema %s", got)
			}
			fields := p.Schema.Fields()
			fields[0].Required = true
			fields[2].Type = iceberg.MustDecimalTypeOf(10, 2) // the user picks a decimal
			sc := iceberg.NewSchema(0, fields...)
			mem := memory.NewCheckedAllocator(memory.NewGoAllocator())
			out := appendToTable(t, sc, fv, func(target *iceberg.Schema) (array.RecordReader, error) {
				if problems := CheckMapping(target, p.Schema, DefaultMapping(target, p.Columns), fv); blocking(problems) != nil {
					t.Fatalf("problems %v", problems)
				}
				return Open(ctx, Options{Format: XLSX, FormatVersion: fv}, Input{ReaderAt: bytes.NewReader(data), Size: int64(len(data))},
					target, DefaultMapping(target, p.Columns), mem, Limits{}, 2)
			})
			got := tableRows(out)
			wantRows := []string{
				`1|Zoë, "quoted"|12.5|2026-01-01|2026-01-01T10:30:00|true|merged`,
				`2|b|0.75|2026-01-02|2026-01-02T00:00:00|false|null`,
				`3|null|-3|2026-01-03|2026-01-03T23:59:59|null|null`,
			}
			if strings.Join(got, "\n") != strings.Join(wantRows, "\n") {
				t.Fatalf("rows\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(wantRows, "\n"))
			}
			mem.AssertSize(t, 0)
		})
	}
}

// FuzzXLSX: the zip container, the XML parts, inference and the reader
// never panic or leak, and fail only with the documented error kinds. The
// seeds are whole workbooks, so minimizing a new input takes long; run with
// -fuzzminimizetime=1s.
func FuzzXLSX(f *testing.F) {
	f.Add(e2eWorkbook(f), uint8(0))
	header := row(1, cellInline("A1", "a"), cellInline("B1", "b"), cellInline("C1", "c"), cellInline("D1", "d"), cellInline("E1", "e"), cellInline("F1", "f"))
	f.Add(rawBook{xfs: []int{14, 22}, sst: []string{"<t>x</t>", "<r><t>y</t></r><rPh><t>z</t></rPh>"},
		sheets: []rawSheet{{name: "S", data: header + row(2, cellS("A2", 1), cellN("B2", "7"), cellN("C2", "1.25"), cellStyled("D2", 2, "45000.5"),
			`<c r="E2" t="b"><v>1</v></c>`, cellStyled("F2", 1, "45000")) +
			row(3, cellS("A3", 0), `<c r="B3" t="e"><v>#N/A</v></c>`, `<c r="C3" t="str"><f>1</f><v>x</v></c>`, `<c r="D3" t="d"><v>2026-01-01T00:00:00Z</v></c>`, `<c r="E3"><f>1</f></c>`) +
			`<row><c t="inlineStr"><is><t>q_x000D_</t></is></c></row>`, tail: `<mergeCells><mergeCell ref="A2:B2"/></mergeCells>`}}}.build(f), uint8(1))
	f.Add(rawBook{date1904: true, sheets: []rawSheet{{name: "S", data: row(1, cellN("A1", "1"), cellN("F1", "2"))}}}.build(f), uint8(3))
	f.Add([]byte("PK\x03\x04garbage"), uint8(0))
	f.Fuzz(func(t *testing.T, data []byte, mode uint8) {
		lim := Limits{MaxColumns: 16, MaxFieldBytes: 256, MaxInflated: 4 << 20}
		x := XLSXOptions{ErrorsAsNull: mode&1 != 0}
		names := []string{"a", "b", "c", "d", "e", "f"}
		if mode&2 != 0 {
			no := false
			x.Header = &no
			names = []string{"col_1", "col_2", "col_3", "col_4", "col_5", "col_6"}
		}
		ctx := context.Background()
		if _, err := Infer(ctx, Options{Format: XLSX, XLSX: x, FormatVersion: int(mode%3) + 1}, data, int64(len(data)), lim); err != nil {
			checkKind(t, err)
		}
		if len(data) == 0 {
			return
		}
		mem := memory.NewCheckedAllocator(memory.NewGoAllocator())
		defer mem.AssertSize(t, 0)
		mapping := make([]ColumnMapping, len(names))
		for i, n := range names {
			mapping[i] = ColumnMapping{Table: fuzzTarget.Field(i).Name, File: n}
		}
		rdr, err := Open(ctx, Options{Format: XLSX, XLSX: x, SkipBadRows: mode&4 != 0, MaxSkippedRows: 2}, Input{ReaderAt: bytes.NewReader(data), Size: int64(len(data))},
			fuzzTarget, mapping, mem, lim, 3)
		if err != nil {
			checkKind(t, err)
			return
		}
		defer rdr.Release()
		for rdr.Next() {
			if rdr.RecordBatch().NumCols() != 6 {
				t.Fatal("wrong width")
			}
		}
		if err := rdr.Err(); err != nil {
			checkKind(t, err)
		}
	})
}
