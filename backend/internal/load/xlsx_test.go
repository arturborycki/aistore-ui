package load

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"

	"github.com/xuri/excelize/v2"

	"github.com/arturborycki/aistore-ui/backend/internal/load/source"
)

// ordersWorkbook writes rows of testSchema on sheet "Orders" (the second
// sheet), with ts as Excel date-times; bad makes row 3's amount text.
func ordersWorkbook(t *testing.T, n int, bad bool) []byte {
	t.Helper()
	f := excelize.NewFile()
	defer f.Close()
	ts, err := f.NewStyle(&excelize.Style{NumFmt: 22})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.NewSheet("Orders"); err != nil {
		t.Fatal(err)
	}
	if err := f.SetCellValue("Sheet1", "A1", "notes"); err != nil {
		t.Fatal(err)
	}
	sw, err := f.NewStreamWriter("Orders")
	if err != nil {
		t.Fatal(err)
	}
	if err := sw.SetRow("A1", []any{"id", "name", "amount", "ts", "region"}); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= n; i++ {
		var amount any = float64(i) * 1.25
		if bad && i == 2 {
			amount = "lots"
		}
		cell, _ := excelize.CoordinatesToCellName(1, i+1)
		if err := sw.SetRow(cell, []any{i, fmt.Sprintf("customer-%d", i), amount,
			excelize.Cell{StyleID: ts, Value: 46023 + float64(i%30) + 0.5}, []string{"eu", "us", "ap"}[i%3]}); err != nil {
			t.Fatal(err)
		}
	}
	if err := sw.Flush(); err != nil {
		t.Fatal(err)
	}
	buf, err := f.WriteToBuffer()
	if err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func (e *env) preview(opts PreviewOptions, sample []byte) (loadResp, PreviewResponse) {
	e.t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	oj, _ := json.Marshal(opts)
	ow, _ := mw.CreateFormField("options")
	_, _ = ow.Write(oj)
	sw, _ := mw.CreateFormFile("sample", "sample")
	_, _ = sw.Write(sample)
	_ = mw.Close()
	req, _ := http.NewRequest(http.MethodPost, e.srv.URL+"/c/dev/wh/shop/ns/sales/load/preview", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set(testUserHeader, "alice")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	out := loadResp{status: resp.StatusCode}
	var pr PreviewResponse
	if resp.StatusCode != 200 {
		_ = json.Unmarshal(raw, &out.errBody)
		return out, pr
	}
	if err := json.Unmarshal(raw, &pr); err != nil {
		e.t.Fatal(err)
	}
	return out, pr
}

func TestXLSXPreviewAndLoad(t *testing.T) {
	e := newEnv(t)
	e.h.Source = RealSource()
	e.createTable("orders", 2, testSchema(), nil)
	data := ordersWorkbook(t, 2000, false)

	// Preview of an append: the whole file, then the same as one range.
	opts := PreviewOptions{Format: source.XLSX, FileSize: int64(len(data)), Table: "orders", XLSX: source.XLSXOptions{Sheet: "Orders"}}
	r, pr := e.preview(opts, data)
	if r.status != 200 {
		t.Fatalf("preview: %s", r)
	}
	if strings.Join(pr.Sheets, ",") != "Sheet1,Orders" || pr.Sheet != "Orders" || strings.Join(pr.Columns, ",") != "id,name,amount,ts,region" ||
		len(pr.Mapping) != 5 || len(pr.Rows) != 50 || pr.RowCount != -1 {
		t.Fatalf("preview: %+v", pr)
	}
	if !strings.Contains(string(pr.Schema), `{"type":"timestamp","id":4,"name":"ts"`) {
		t.Fatalf("schema %s", pr.Schema)
	}
	for _, p := range pr.Problems {
		if p.Blocking {
			t.Fatalf("problems %v", pr.Problems)
		}
	}
	opts.Ranges = []source.ByteRange{{Offset: 0, Length: int64(len(data))}}
	if r, pr2 := e.preview(opts, data); r.status != 200 || len(pr2.Rows) != 50 {
		t.Fatalf("ranges: %s", r)
	}
	// The first sheet by default; a prefix without ranges; ranges on CSV.
	if r, pr2 := e.preview(PreviewOptions{Format: source.XLSX, FileSize: int64(len(data))}, data); r.status != 200 || pr2.Sheet != "Sheet1" {
		t.Fatalf("default sheet: %s %+v", r, pr2)
	}
	if r, _ := e.preview(PreviewOptions{Format: source.XLSX, FileSize: int64(len(data))}, data[:100]); r.status != 422 {
		t.Fatalf("prefix: %s", r)
	}
	if r, _ := e.preview(PreviewOptions{Format: source.XLSX}, data); r.status != 400 {
		t.Fatalf("no size: %s", r)
	}
	if r, _ := e.preview(PreviewOptions{Format: source.CSV, Ranges: []source.ByteRange{{Offset: 0, Length: 1}}}, []byte("a")); r.status != 400 {
		t.Fatalf("csv ranges: %s", r)
	}

	// The load stages the workbook, reads it with ranged GETs, removes it.
	plan := planFor(0, source.XLSX)
	plan.XLSX.Sheet = "Orders"
	plan.FileSize = int64(len(data))
	plan.FileSchema = pr.Schema
	res := e.load("alice", "orders", plan, data)
	if res.status != 200 || res.result.Rows != 2000 {
		t.Fatalf("load: %s", res)
	}
	var staged, ranged int
	for _, q := range e.fake.ObjectRequests {
		if strings.Contains(q.RawPath, "/_staging/") {
			if strings.HasSuffix(q.RawPath, ".xlsx") && q.Method == http.MethodPut {
				staged++
			}
			if q.Header.Get("Range") != "" {
				ranged++
			}
		}
	}
	if staged == 0 || ranged == 0 {
		t.Errorf("staging: %d puts, %d ranged reads", staged, ranged)
	}
	for _, k := range e.dataKeys("orders") {
		if strings.Contains(k, "_staging") {
			t.Errorf("staging object left: %s", k)
		}
	}
	got := column(t, e.scan("orders"), "ts")
	if len(got) != 2000 || !strings.HasPrefix(got[0], "2026-01-02T12:00:00") {
		t.Fatalf("ts %v", got[:3])
	}
	if a := e.audits[len(e.audits)-1]; a.Params["format"] != "xlsx" {
		t.Errorf("audit %+v", a)
	}
	if e.openUploads() != 0 {
		t.Errorf("open uploads left")
	}
}

func TestXLSXRowErrorsAndSkip(t *testing.T) {
	e := newEnv(t)
	e.h.Source = RealSource()
	e.createTable("orders", 2, testSchema(), nil)
	data := ordersWorkbook(t, 10, true)

	plan := planFor(0, source.XLSX)
	plan.XLSX.Sheet = "Orders"
	r := e.load("alice", "orders", plan, data)
	if r.status != 422 || r.errBody.Error.Type != "LoadRejected" {
		t.Fatalf("bad row: %s", r)
	}
	var body RowErrorsBody
	if err := json.Unmarshal(r.errBody.Error.Details, &body); err != nil || len(body.Errors) != 1 ||
		body.Errors[0].Line != 3 || body.Errors[0].Row != 3 || body.Errors[0].Column != "amount" {
		t.Fatalf("row errors %s", r.errBody.Error.Details)
	}
	if len(e.snapshots("orders")) != 0 {
		t.Fatal("a rejected load committed")
	}

	plan = planFor(0, source.XLSX)
	plan.XLSX.Sheet = "Orders"
	plan.SkipBadRows = true
	r = e.load("alice", "orders", plan, data)
	if r.status != 200 || r.result.Rows != 9 || r.result.SkippedRows != 1 || r.result.Skipped[0].Line != 3 {
		t.Fatalf("skip: %s %+v", r, r.result)
	}

	// Not a workbook: 422, nothing left behind.
	plan = planFor(0, source.XLSX)
	r = e.load("alice", "orders", plan, []byte("id,name\n1,a\n"))
	if r.status != 422 || !strings.Contains(r.errBody.Error.Message, "not an .xlsx workbook") {
		t.Fatalf("not a workbook: %s", r)
	}
	if e.openUploads() != 0 {
		t.Errorf("open uploads left")
	}
}
