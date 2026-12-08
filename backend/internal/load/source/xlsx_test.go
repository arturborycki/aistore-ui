package source

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/apache/iceberg-go"
	"github.com/xuri/excelize/v2"
)

func TestXLSXInferGenerated(t *testing.T) {
	f, write := newExcel(t)
	dateStyle, err := f.NewStyle(&excelize.Style{NumFmt: 14})
	must(t, err)
	tsStyle, err := f.NewStyle(&excelize.Style{NumFmt: 22})
	must(t, err)
	custom := "yyyy-mm-dd hh:mm"
	customStyle, err := f.NewStyle(&excelize.Style{CustomNumFmt: &custom})
	must(t, err)
	must(t, f.SetSheetRow("Sheet1", "A1", &[]any{"id", "name", "price", "ok", "day", "at", "seen", "code", "ratio", "big"}))
	rows := [][]any{
		{1, "Kraków, \"PL\"", 1.5, true, 45000, 45000.5, 45001.25, "00123", 0.1, 1e20},
		{2, "b", 2.5, false, 45001, 45001.75, 45002, "x1", 1.0 / 3, 2e20},
		{3, "", 10, true, 45002, 45002, 45003.5, "007", 0.25, 3},
	}
	for i, r := range rows {
		cell, _ := excelize.CoordinatesToCellName(1, i+2)
		must(t, f.SetSheetRow("Sheet1", cell, &r))
		n := i + 2
		must(t, f.SetCellStyle("Sheet1", ref("E", n), ref("E", n), dateStyle))
		must(t, f.SetCellStyle("Sheet1", ref("F", n), ref("F", n), tsStyle))
		must(t, f.SetCellStyle("Sheet1", ref("G", n), ref("G", n), customStyle))
	}
	_, err = f.NewSheet("Other")
	must(t, err)
	must(t, f.SetSheetRow("Other", "B3", &[]any{"k", "v"}))
	must(t, f.SetSheetRow("Other", "B4", &[]any{"a", 1}))
	data := write()

	p, err := inferXLSXBytes(t, data, XLSXOptions{}, 2)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(p.Sheets, ",") != "Sheet1,Other" || p.Sheet != "Sheet1" || p.RowCount != -1 {
		t.Fatalf("sheets %v %q rowCount %d", p.Sheets, p.Sheet, p.RowCount)
	}
	want := []string{"id:long", "name:string", "price:decimal(9, 1)", "ok:boolean", "day:date", "at:timestamp", "seen:timestamp",
		"code:string", "ratio:double", "big:double"}
	got := fieldsOf(p.Schema)
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("schema\n got %v\nwant %v", got, want)
	}
	if len(p.Rows) != 3 || *p.Rows[0][1] != `Kraków, "PL"` || *p.Rows[0][4] != "2023-03-15" || *p.Rows[0][5] != "2023-03-15T12:00:00" ||
		*p.Rows[0][3] != "true" || *p.Rows[1][8] != "0.333333333333333" || p.Rows[2][1] != nil || *p.Rows[2][5] != "2023-03-17T00:00:00" {
		t.Fatalf("rows %v", texts(p.Rows))
	}

	// The second sheet by name; its header starts in B3.
	p, err = inferXLSXBytes(t, data, XLSXOptions{Sheet: "Other"}, 2)
	if err != nil {
		t.Fatal(err)
	}
	if p.Sheet != "Other" || strings.Join(fieldsOf(p.Schema), " ") != "col_1:string k:string v:long" {
		t.Fatalf("other sheet: %v %v", fieldsOf(p.Schema), p.Warnings)
	}
	if _, err := inferXLSXBytes(t, data, XLSXOptions{Sheet: "nope"}, 2); !errors.Is(err, ErrFormat) {
		t.Fatalf("unknown sheet: %v", err)
	}

	// Load it.
	sc := schemaOf(req("id", iceberg.PrimitiveTypes.Int64), opt("name", iceberg.PrimitiveTypes.String), opt("price", iceberg.MustDecimalTypeOf(9, 1)),
		opt("ok", iceberg.PrimitiveTypes.Bool), opt("day", iceberg.PrimitiveTypes.Date), opt("at", iceberg.PrimitiveTypes.Timestamp),
		opt("seen", iceberg.PrimitiveTypes.String), opt("code", iceberg.PrimitiveTypes.String), opt("ratio", iceberg.PrimitiveTypes.Float64),
		opt("big", iceberg.PrimitiveTypes.Float32))
	out, err := openXLSXBytes(t, data, sc, Options{}, p0(t, data).Columns)
	if err != nil {
		t.Fatal(err)
	}
	wantRows := []string{
		`1|Kraków, "PL"|1.5|true|2023-03-15|2023-03-15T12:00:00|2023-03-16T06:00:00|00123|0.1|1e+20`,
		`2|b|2.5|false|2023-03-16|2023-03-16T18:00:00|2023-03-17T00:00:00|x1|0.333333333333333|2e+20`,
		`3|null|10|true|2023-03-17|2023-03-17T00:00:00|2023-03-18T12:00:00|007|0.25|3`,
	}
	if strings.Join(out, "\n") != strings.Join(wantRows, "\n") {
		t.Fatalf("rows\n%s\nwant\n%s", strings.Join(out, "\n"), strings.Join(wantRows, "\n"))
	}
}

func p0(t *testing.T, data []byte) *Preview {
	t.Helper()
	p, err := inferXLSXBytes(t, data, XLSXOptions{}, 2)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func ref(col string, row int) string { return col + strconv.Itoa(row) }

func fieldsOf(s *iceberg.Schema) []string {
	var out []string
	for _, f := range s.Fields() {
		out = append(out, f.Name+":"+f.Type.String())
	}
	return out
}

func texts(rows [][]*string) [][]string {
	var out [][]string
	for _, r := range rows {
		var o []string
		for _, c := range r {
			if c == nil {
				o = append(o, "<nil>")
			} else {
				o = append(o, *c)
			}
		}
		out = append(out, o)
	}
	return out
}

func TestXLSXSerials(t *testing.T) {
	for _, c := range []struct {
		v     float64
		kind  styleKind
		d1904 bool
		want  string
	}{
		{1, styleDate, false, "1900-01-01"},
		{0, styleDate, false, "1899-12-31"},
		{59, styleDate, false, "1900-02-28"},
		{60, styleDate, false, "!1900-02-29"},
		{61, styleDate, false, "1900-03-01"},
		{45000, styleDate, false, "2023-03-15"},
		{45000.5, styleDate, false, "2023-03-15T12:00:00"},
		{45000, styleDateTime, false, "2023-03-15T00:00:00"},
		{45000.25 + 0.001/86400, styleDateTime, false, "2023-03-15T06:00:00.001"},
		{0.75, styleTime, false, "18:00:00"},
		{1.75, styleTime, false, "1900-01-01T18:00:00"},
		{0, styleDate, true, "1904-01-01"},
		{43538, styleDate, true, "2023-03-15"},
		{60, styleDate, true, "1904-03-01"},
		{2958465, styleDate, false, "9999-12-31"},
		{2958466, styleDate, false, "!out"},
		{-1, styleDate, false, "!out"},
	} {
		got, why := serialText(c.v, c.kind, c.d1904)
		if strings.HasPrefix(c.want, "!") {
			if why == "" {
				t.Errorf("%v: want an error, got %q", c.v, got)
			}
			continue
		}
		if got != c.want || why != "" {
			t.Errorf("serial %v kind %d 1904=%v: %q %q, want %q", c.v, c.kind, c.d1904, got, why, c.want)
		}
	}
}

func TestXLSXFormats(t *testing.T) {
	for code, want := range map[string]styleKind{
		"General":                   styleNumber,
		"0.00":                      styleNumber,
		"#,##0.00 \"days\"":         styleNumber,
		"0.00E+00":                  styleNumber,
		"@":                         styleNumber,
		"yyyy-mm-dd":                styleDate,
		"d/m/yyyy;@":                styleDate,
		"mmm yy":                    styleDate,
		"[$-409]mmmm d, yyyy":       styleDate,
		"[Red]dd.mm.yyyy":           styleDate,
		"h:mm":                      styleTime,
		"mm:ss.0":                   styleTime,
		"h:mm AM/PM":                styleTime,
		"[h]:mm:ss":                 styleNumber,
		"yyyy-mm-dd hh:mm:ss":       styleDateTime,
		"m/d/yy h:mm":               styleDateTime,
		"\"date\" 0":                styleNumber,
		"0 \\d":                     styleNumber,
		"yyyy\\-mm\\-dd\\ hh:mm":    styleDateTime,
		"[$€-407] #,##0.00;-0.00 d": styleNumber,
	} {
		if got := classifyFormat(code); got != want {
			t.Errorf("%q: %d, want %d", code, got, want)
		}
	}
	for id, want := range map[int]styleKind{0: styleNumber, 2: styleNumber, 14: styleDate, 22: styleDateTime, 20: styleTime, 46: styleNumber, 49: styleNumber} {
		if got := builtinFormat(id); got != want {
			t.Errorf("builtin %d: %d, want %d", id, got, want)
		}
	}
}

func TestXLSXNumberText(t *testing.T) {
	for v, want := range map[float64]string{
		42: "42", -7: "-7", 0.1 + 0.2: "0.3", 1.5: "1.5", 1.0 / 3: "0.333333333333333", 1e20: "1e+20",
		1e-12: "1e-12", 123456789012.5: "123456789012.5", 9007199254740991: "9007199254740991",
	} {
		if got := numberText(v); got != want {
			t.Errorf("%v: %q, want %q", v, got, want)
		}
	}
}

// Cached formula results, errors, inline and rich strings, phonetic runs,
// escapes, ISO date cells, merged cells, empty rows and missing references.
func TestXLSXCells(t *testing.T) {
	b := rawBook{
		sst: []string{`<t>name</t>`, `<t>n</t>`, `<r><t>Rich </t></r><r><rPr><b/></rPr><t xml:space="preserve">text</t></r><rPh sb="0" eb="1"><t>ignored</t></rPh>`,
			`<t>line_x000D_break</t>`, `<t>when</t>`, `<t>flag</t>`, `<t></t>`},
		xfs: []int{14},
		sheets: []rawSheet{{name: "Data", head: `<dimension ref="A1:XFD1048576"/>`, data: row(1, cellS("A1", 0), cellS("B1", 1), cellS("C1", 4), cellS("D1", 5)) +
			row(3, cellS("A3", 2), `<c r="B3"><f>1+1</f><v>2</v></c>`, `<c r="C3" t="d"><v>2026-01-31T10:00:00</v></c>`, `<c r="D3" t="b"><f>TRUE()</f><v>1</v></c>`) +
			// merged A4:A5 keeps its value in A4; B4 is a cached formula string
			row(4, cellS("A4", 3), `<c r="B4" t="str"><f>"7"</f><v>7</v></c>`, `<c r="C4" s="1"><v>45000</v></c>`) +
			// no r attributes: A5, B5...
			`<row>` + `<c t="inlineStr"><is><t>inline</t><rPh><t>x</t></rPh></is></c><c><f>NOW()</f></c><c t="e"><f>1/0</f><v>#DIV/0!</v></c><c t="b"><v>0</v></c>` + `</row>` +
			row(7, `<c r="A7" s="0"/>`, cellS("B7", 6)) + // empty: skipped
			row(9, cellInline("A9", "last"), `<c r="B9" t="e"><v>#N/A</v></c>`),
			tail: `<mergeCells count="1"><mergeCell ref="A4:A5"/></mergeCells>`}},
	}
	data := b.build(t)
	p, err := inferXLSXBytes(t, data, XLSXOptions{}, 2)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(fieldsOf(p.Schema), " "); got != "name:string n:long when:timestamp flag:boolean" {
		t.Fatalf("schema %s", got)
	}
	if got := texts(p.Rows); len(got) != 4 || strings.Join(got[0], "|") != "Rich text|2|2026-01-31T10:00:00|true" ||
		strings.Join(got[1], "|") != "line\rbreak|7|2023-03-15|<nil>" || strings.Join(got[2], "|") != "inline|<nil>|#DIV/0!|false" ||
		strings.Join(got[3], "|") != "last|#N/A|<nil>|<nil>" {
		t.Fatalf("rows %q", got)
	}
	ws := warningText(p.Warnings)
	if !strings.Contains(ws, "column `n`: 1 sampled cells hold formulas without a saved result") ||
		!strings.Contains(ws, "column `when`: 1 sampled cells hold Excel errors (such as #DIV/0!); the load fails on them") ||
		!strings.Contains(ws, "column `n`: 1 sampled cells hold Excel errors (such as #N/A)") {
		t.Fatalf("warnings %s", ws)
	}
	// Error cells and formulas matter whatever the column loads into: they
	// are not inference warnings (the UI hides only those for variant and
	// geometry targets).
	for _, w := range p.Warnings {
		if w.Inference && (strings.Contains(w.Message, "Excel errors") || strings.Contains(w.Message, "formulas")) {
			t.Errorf("marked as inference: %+v", w)
		}
	}

	sc := schemaOf(opt("name", iceberg.PrimitiveTypes.String), opt("n", iceberg.PrimitiveTypes.Int64),
		opt("when", iceberg.PrimitiveTypes.String), opt("flag", iceberg.PrimitiveTypes.Bool))
	_, err = openXLSXBytes(t, data, sc, Options{}, p.Columns)
	var re *RowErrors
	// The reader finishes the batch (3 rows) with the first error, then stops.
	if !errors.As(err, &re) || len(re.Errors) != 1 || re.Errors[0].Line != 5 || re.Errors[0].Row != 5 || re.Errors[0].Column != "when" ||
		!strings.Contains(re.Errors[0].Message, "C5 holds the Excel error \"#DIV/0!\"") {
		t.Fatalf("errors: %v", err)
	}
	out, err := openXLSXBytes(t, data, sc, Options{XLSX: XLSXOptions{ErrorsAsNull: true}}, p.Columns)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(out, "\n"); got != "Rich text|2|2026-01-31T10:00:00|true\nline\rbreak|7|2023-03-15|null\ninline|null|null|false\nlast|null|null|null" {
		t.Fatalf("errors as null:\n%s", got)
	}
	// Skip mode leaves the two rows out and reports sheet rows.
	opts := Options{Format: XLSX, SkipBadRows: true}
	rdr, err := openXLSXReader(t, data, sc, opts, p.Columns)
	if err != nil {
		t.Fatal(err)
	}
	out, err = readAll(t, rdr)
	if err != nil || len(out) != 2 {
		t.Fatalf("skip: %v %v", out, err)
	}
	rep := rdr.(SkipReport)
	if rep.SkippedRows() != 2 || rep.SkippedSample()[0].Row != 5 || rep.SkippedSample()[1].Row != 9 {
		t.Fatalf("skipped %d %v", rep.SkippedRows(), rep.SkippedSample())
	}
}

func warningText(ws []Warning) string {
	var b strings.Builder
	for _, w := range ws {
		b.WriteString(w.Message + "\n")
	}
	return b.String()
}

func TestXLSXDate1904AndHeaderless(t *testing.T) {
	b := rawBook{date1904: true, xfs: []int{14, 22},
		sheets: []rawSheet{{name: "S", data: row(2, cellStyled("A2", 1, "43538"), cellN("C2", "5")) + row(3, cellStyled("A3", 2, "43538.5"), cellN("C3", "6.25"))}}}
	data := b.build(t)
	no := false
	p, err := inferXLSXBytes(t, data, XLSXOptions{Header: &no}, 3)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(fieldsOf(p.Schema), " "); got != "col_1:timestamp col_2:unknown col_3:decimal(9, 2)" {
		t.Fatalf("schema %s", got)
	}
	sc := schemaOf(opt("col_1", iceberg.PrimitiveTypes.Timestamp), opt("col_3", iceberg.MustDecimalTypeOf(9, 2)))
	out, err := openXLSXBytes(t, data, sc, Options{XLSX: XLSXOptions{Header: &no}}, p.Columns)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(out, "\n"); got != "2023-03-15T00:00:00|5\n2023-03-15T12:00:00|6.25" {
		t.Fatalf("rows\n%s", got)
	}
}

func TestXLSXRowErrors(t *testing.T) {
	b := rawBook{xfs: []int{14}, sheets: []rawSheet{{name: "S", data: row(1, cellInline("A1", "id"), cellInline("B1", "d")) +
		row(2, cellN("A2", "1"), cellStyled("B2", 1, "60")) + // 1900-02-29
		row(3, cellN("A3", "1.5"), cellStyled("B3", 1, "45000")) + // not a long
		row(4, cellN("A4", "4"), cellN("B4", "7"), cellInline("D4", "note")) + // beyond the header
		row(5, cellInline("A5", "5"), cellStyled("B5", 1, "45001"))}}}
	data := b.build(t)
	sc := schemaOf(req("id", iceberg.PrimitiveTypes.Int64), opt("d", iceberg.PrimitiveTypes.Date))
	_, err := openXLSXBytes(t, data, sc, Options{}, []string{"id", "d"})
	var re *RowErrors
	if !errors.As(err, &re) || len(re.Errors) != 4 {
		t.Fatalf("%v", err)
	}
	for i, want := range []string{"B2: date serial 60 is 1900-02-29", `"1.5" is not a whole number`, "D4 holds a value to the right", `"7" is not a date`} {
		if !strings.Contains(re.Errors[i].Message, want) || re.Errors[i].Line != int64(min(i, 2)+2) || re.Errors[i].Row != re.Errors[i].Line {
			t.Errorf("error %d: %+v, want %q", i, re.Errors[i], want)
		}
	}
	out, err := openXLSXBytes(t, data, sc, Options{SkipBadRows: true}, []string{"id", "d"})
	if err != nil || strings.Join(out, ",") != "5|2023-03-16" {
		t.Fatalf("skip: %v %v", out, err)
	}
	// One more than the limit fails the load.
	if _, err := openXLSXBytes(t, data, sc, Options{SkipBadRows: true, MaxSkippedRows: 2}, []string{"id", "d"}); !errors.As(err, &re) {
		t.Fatalf("limit: %v", err)
	}
}

func TestXLSXNotAWorkbook(t *testing.T) {
	for name, data := range map[string][]byte{
		"text":   []byte("id,name\n1,a\n"),
		"xls":    append([]byte{0xD0, 0xCF, 0x11, 0xE0, 0xA1, 0xB1, 0x1A, 0xE1}, make([]byte, 600)...),
		"zip":    zipOf(t, []zipPart{{name: "a.txt", data: []byte("x")}}),
		"empty":  rawBook{sheets: []rawSheet{{name: "S"}}}.build(t),
		"badxml": rawBook{sheets: []rawSheet{{name: "S", data: "<row><c><v>1</c></row>"}}}.build(t),
		"order":  rawBook{sheets: []rawSheet{{name: "S", data: row(2, cellN("A2", "1")) + row(1, cellN("A1", "1"))}}}.build(t),
		"badref": rawBook{sheets: []rawSheet{{name: "S", data: row(1, cellN("ZZZZ1", "1"))}}}.build(t),
		"nosst":  rawBook{sheets: []rawSheet{{name: "S", data: row(1, cellS("A1", 3))}}}.build(t),
		"truncated": func() []byte {
			d := rawBook{sheets: []rawSheet{{name: "S", data: row(1, cellN("A1", "1"))}}}.build(t)
			return d[:len(d)-30]
		}(),
	} {
		if _, err := inferXLSXBytes(t, data, XLSXOptions{}, 2); !errors.Is(err, ErrFormat) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
