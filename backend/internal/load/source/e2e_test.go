package source

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/iceberg-go"
)

const e2eCSV = "id,name,amount,ts,tsz,d,flag,u,score\n" +
	"1,\"quoted, with comma\",12.50,2026-01-31T10:00:00.123456789,2026-01-31T10:00:00Z,2026-01-31,true,123e4567-e89b-12d3-a456-426614174000,1.5\n" +
	"2,,,,,,,,\n" +
	"3,c,-0.01,2026-02-01 00:00,2026-02-01T01:00:00+01:00,2026-02-01,no,,7\n"

const e2eNDJSON = `{"id":1,"name":"a, \"b\"","amount":12.50,"ts":"2026-01-31T10:00:00.123456789","tags":["x","y"],"addr":{"city":"Kraków","geo":{"lat":50.06,"lon":19.94}},"u":"123e4567-e89b-12d3-a456-426614174000","ok":true}` + "\n" +
	`{"id":2,"name":"c","amount":-0.01,"ts":"2026-02-01 00:00","tags":[],"addr":{"geo":null},"ok":false}` + "\n" +
	"\n" +
	`{"id":3}` + "\n"

// Feeds Open's batches into iceberg-go's Transaction.Append, which runs its
// Arrow schema compatibility check and writes data files, for a v2 and a v3
// table; then reads the rows back.
func TestEndToEndAppend(t *testing.T) {
	for _, fv := range []int{2, 3} {
		t.Run(fmt.Sprintf("csv v%d", fv), func(t *testing.T) {
			ctx := context.Background()
			p, err := Infer(ctx, Options{Format: CSV, FormatVersion: fv}, []byte(e2eCSV), int64(len(e2eCSV)), Limits{})
			if err != nil {
				t.Fatal(err)
			}
			// The user marks id required, as in the schema builder.
			fields := p.Schema.Fields()
			fields[0].Required = true
			sc := iceberg.NewSchema(0, fields...)
			if fv == 3 && !sc.Field(3).Type.Equals(iceberg.PrimitiveTypes.TimestampNs) {
				t.Fatalf("ts on v3 is %s", sc.Field(3).Type)
			}
			mem := memory.NewCheckedAllocator(memory.NewGoAllocator())
			out := appendToTable(t, sc, fv, func(target *iceberg.Schema) (array.RecordReader, error) {
				return Open(ctx, Options{Format: CSV, FormatVersion: fv}, Input{Reader: strings.NewReader(e2eCSV)}, target,
					DefaultMapping(target, p.Columns), mem, Limits{}, 2)
			})
			if out.NumRows() != 3 || out.NumCols() != 9 {
				t.Fatalf("read back %d rows %d cols", out.NumRows(), out.NumCols())
			}
			got := tableRows(out)
			wantTS := "2026-01-31T10:00:00.123456"
			if fv == 3 {
				wantTS = "2026-01-31T10:00:00.123456789"
			}
			if !strings.Contains(got[0], "quoted, with comma") || !strings.Contains(got[0], "12.5") || !strings.Contains(got[0], wantTS) {
				t.Fatalf("row 0 %q", got[0])
			}
			if got[1] != "2|null|null|null|null|null|null|null|null" {
				t.Fatalf("row 1 %q", got[1])
			}
			mem.AssertSize(t, 0)
		})
	}

	for _, fv := range []int{2, 3} {
		t.Run(fmt.Sprintf("parquet v%d", fv), func(t *testing.T) {
			ctx := context.Background()
			rec := richRecord(t)
			defer rec.Release()
			data := writeParquet(t, rec, false)
			p, err := Infer(ctx, Options{Format: Parquet, FormatVersion: fv}, footerOf(data), int64(len(data)), Limits{})
			if err != nil {
				t.Fatal(err)
			}
			mem := memory.NewCheckedAllocator(memory.NewGoAllocator())
			out := appendToTable(t, p.Schema, fv, func(target *iceberg.Schema) (array.RecordReader, error) {
				if problems := CheckMapping(target, p.Schema, DefaultMapping(target, p.Columns), fv); blocking(problems) != nil {
					t.Fatalf("problems %v", problems)
				}
				return Open(ctx, Options{Format: Parquet, FormatVersion: fv}, Input{ReaderAt: bytes.NewReader(data), Size: int64(len(data))},
					target, DefaultMapping(target, p.Columns), mem, Limits{}, 2)
			})
			if out.NumRows() != 3 || int(out.NumCols()) != len(p.Columns) {
				t.Fatalf("read back %d rows %d cols", out.NumRows(), out.NumCols())
			}
			mem.AssertSize(t, 0)
		})
	}

	for _, fv := range []int{2, 3} {
		for _, skip := range []bool{false, true} {
			t.Run(fmt.Sprintf("ndjson v%d skip=%v", fv, skip), func(t *testing.T) {
				ctx := context.Background()
				text := e2eNDJSON
				if skip {
					text += "{\"id\":9,\"amount\":\"lots\"}\nnot json\n"
				}
				p, err := Infer(ctx, Options{Format: NDJSON, FormatVersion: fv}, []byte(e2eNDJSON), int64(len(e2eNDJSON)), Limits{})
				if err != nil {
					t.Fatal(err)
				}
				want := "id:long name:string amount:decimal(9, 2) ts:timestamp tags:list<string> addr:struct<city:string,geo:struct<lat:decimal(9, 2),lon:decimal(9, 2)>> u:uuid ok:boolean"
				if fv == 3 {
					want = strings.Replace(want, "ts:timestamp", "ts:timestamp_ns", 1)
				}
				if got := schemaStr(p.Schema); got != want {
					t.Fatalf("schema %s", got)
				}
				fields := p.Schema.Fields()
				fields[0].Required = true
				sc := iceberg.NewSchema(0, fields...)
				mem := memory.NewCheckedAllocator(memory.NewGoAllocator())
				var rdr array.RecordReader
				out := appendToTable(t, sc, fv, func(target *iceberg.Schema) (array.RecordReader, error) {
					if problems := CheckMapping(target, p.Schema, DefaultMapping(target, p.Columns), fv); blocking(problems) != nil {
						t.Fatalf("problems %v", problems)
					}
					r, err := Open(ctx, Options{Format: NDJSON, FormatVersion: fv, SkipBadRows: skip}, Input{Reader: strings.NewReader(text)},
						target, DefaultMapping(target, p.Columns), mem, Limits{}, 2)
					if err == nil {
						r.Retain()
						rdr = r
					}
					return r, err
				})
				defer rdr.Release()
				if out.NumRows() != 3 || out.NumCols() != 8 {
					t.Fatalf("read back %d rows %d cols", out.NumRows(), out.NumCols())
				}
				got := tableRows(out)
				wantTS := "2026-01-31T10:00:00.123456"
				if fv == 3 {
					wantTS += "789"
				}
				if !strings.Contains(got[0], wantTS) || !strings.Contains(got[0], `"city":"Kraków"`) || !strings.Contains(got[0], "12.5") {
					t.Fatalf("row 0 %q", got[0])
				}
				if got[2] != "3|null|null|null|null|null|null|null" {
					t.Fatalf("row 2 %q", got[2])
				}
				if sr := rdr.(SkipReport); skip && sr.SkippedRows() != 2 {
					t.Fatalf("skipped %d", sr.SkippedRows())
				}
				mem.AssertSize(t, 0)
			})
		}
	}

	t.Run("v3 unknown column stays null", func(t *testing.T) {
		ctx := context.Background()
		text := "a,empty\n1,\n2,\n"
		p, err := Infer(ctx, Options{Format: CSV, FormatVersion: 3}, []byte(text), int64(len(text)), Limits{})
		if err != nil || !p.Schema.Field(1).Type.Equals(iceberg.PrimitiveTypes.Unknown) {
			t.Fatalf("schema %v err %v", p.Schema, err)
		}
		// An unknown column cannot take a file column; left unmapped it is null.
		if blocking(CheckMapping(p.Schema, p.Schema, DefaultMapping(p.Schema, p.Columns), 3)) == nil {
			t.Fatal("mapping a file column to an unknown column should block")
		}
		out := appendToTable(t, p.Schema, 3, func(target *iceberg.Schema) (array.RecordReader, error) {
			return Open(ctx, Options{Format: CSV, FormatVersion: 3}, Input{Reader: strings.NewReader(text)}, target,
				[]ColumnMapping{{Table: "a", File: "a"}, {Table: "empty"}}, memory.DefaultAllocator, Limits{}, 0)
		})
		if out.NumRows() != 2 {
			t.Fatalf("rows %d", out.NumRows())
		}
	})
}

func tableRows(tbl arrow.Table) []string {
	tr := array.NewTableReader(tbl, 1<<20)
	defer tr.Release()
	var rows []string
	for tr.Next() {
		rec := tr.RecordBatch()
		for i := range int(rec.NumRows()) {
			var cells []string
			for _, c := range rec.Columns() {
				if c.IsNull(i) {
					cells = append(cells, "null")
				} else {
					cells = append(cells, c.ValueStr(i))
				}
			}
			rows = append(rows, strings.Join(cells, "|"))
		}
	}
	return rows
}
