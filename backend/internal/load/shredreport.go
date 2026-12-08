package load

import (
	"context"
	"fmt"
	"sort"

	"github.com/apache/arrow-go/v18/parquet/file"
	"github.com/apache/arrow-go/v18/parquet/schema"
	"github.com/apache/iceberg-go"

	"github.com/arturborycki/aistore-ui/backend/internal/load/source"
)

// SummaryShredVariants is the snapshot summary property marking a load
// written with Plan.ShredVariants (absent otherwise).
const SummaryShredVariants = "aistor-ui.shred-variants"

const (
	// maxShredReportFiles bounds the data files whose footers are read back
	// for the shredding report (two ranged GETs each).
	maxShredReportFiles = 64
	// maxShredReportFields bounds the fields listed per column.
	maxShredReportFields = 10
)

// shredReport reads back the footers of the data files just written
// (up to maxShredReportFiles) and reports, for each shredded column, what
// iceberg-go did: which top-level object fields got typed columns, in how
// many files, or that it shredded nothing. Its layout is chosen per file
// from the file's first rows (§16), so this is the only place to learn it.
func (j *job) shredReport(ctx context.Context, files []iceberg.DataFile, columns []string) ([]VariantShredding, error) {
	type colAgg struct {
		r      VariantShredding
		fields map[string]int
		whole  map[string]bool
	}
	aggs := make([]*colAgg, len(columns))
	for i, c := range columns {
		aggs[i] = &colAgg{r: VariantShredding{Column: c, TotalFiles: len(files)}, fields: map[string]int{}, whole: map[string]bool{}}
	}
	for n, df := range files {
		if n == maxShredReportFiles {
			break
		}
		b, k, ok := splitS3(df.FilePath())
		if !ok {
			return nil, fmt.Errorf("data file %s is not an s3:// path", df.FilePath())
		}
		rf := &remoteFile{o: j.io, ctx: ctx, bucket: b, key: k, size: df.FileSizeBytes()}
		pf, err := file.NewParquetReader(rf)
		if err != nil {
			return nil, fmt.Errorf("reading the footer of %s: %w", df.FilePath(), err)
		}
		root := pf.MetaData().Schema.Root()
		for _, a := range aggs {
			a.r.Files++
			i := root.FieldIndexByName(a.r.Column)
			if i < 0 {
				continue
			}
			g, ok := root.Field(i).(*schema.GroupNode)
			if !ok {
				continue
			}
			ti := g.FieldIndexByName("typed_value")
			if ti < 0 {
				continue
			}
			a.r.ShreddedFiles++
			switch tv := g.Field(ti).(type) {
			case *schema.GroupNode:
				if lt := tv.LogicalType(); lt != nil && lt.String() == "List" {
					a.whole["array"] = true
					continue
				}
				// An object: one group per shredded field
				// (parquet-format VariantShredding.md).
				for f := range tv.NumFields() {
					a.fields[tv.Field(f).Name()]++
				}
			case *schema.PrimitiveNode:
				a.whole[primitiveName(tv)] = true
			}
		}
		_ = pf.Close()
	}
	out := make([]VariantShredding, len(aggs))
	for i, a := range aggs {
		names := make([]string, 0, len(a.fields))
		for f := range a.fields {
			names = append(names, f)
		}
		// The fields shredded in the most files first, then by name.
		sort.Slice(names, func(x, y int) bool {
			if a.fields[names[x]] != a.fields[names[y]] {
				return a.fields[names[x]] > a.fields[names[y]]
			}
			return names[x] < names[y]
		})
		if len(names) > maxShredReportFields {
			a.r.MoreFields = len(names) - maxShredReportFields
			names = names[:maxShredReportFields]
		}
		a.r.Fields = names
		for w := range a.whole {
			a.r.Whole = append(a.r.Whole, w)
		}
		sort.Strings(a.r.Whole)
		out[i] = a.r
	}
	return out, nil
}

// primitiveName names a shredded primitive layout: its logical type when
// it has one (String, Date, Decimal(...)), else its physical type.
func primitiveName(n *schema.PrimitiveNode) string {
	if lt := n.LogicalType(); lt != nil && lt.String() != "None" {
		return lt.String()
	}
	return n.PhysicalType().String()
}

// shredColumns are the top-level variant columns the mapping (added columns
// included) feeds from a file column, as the UI's loadsVariant: the columns
// Plan.ShredVariants applies to. iceberg-go shreds only top-level variant
// columns; a variant inside a struct, list or map is written unshredded.
func shredColumns(sc *iceberg.Schema, mapping []source.ColumnMapping) []string {
	fed := map[string]bool{}
	for _, m := range mapping {
		if m.File != "" {
			fed[m.Table] = true
		}
	}
	var out []string
	for _, f := range sc.Fields() {
		if _, ok := f.Type.(iceberg.VariantType); ok && fed[f.Name] {
			out = append(out, f.Name)
		}
	}
	return out
}
