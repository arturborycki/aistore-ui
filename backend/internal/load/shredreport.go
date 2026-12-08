package load

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/apache/arrow-go/v18/parquet"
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
	// shredReportWorkers footers are read at a time, all within
	// shredReportTimeout.
	shredReportWorkers = 8
	shredReportTimeout = 15 * time.Second
)

// shredReport reads back the footers of the data files just written
// (up to maxShredReportFiles, shredReportWorkers at a time, all within
// shredReportTimeout so the report never holds up the commit for long) and
// reports, for each shredded column, what iceberg-go did: which top-level
// object fields got typed columns, in how many files, or that it shredded
// nothing. Its layout is chosen per file from the file's first rows (§16),
// so this is the only place to learn it. A footer that cannot be read is
// counted (VariantShredding.Unchecked); the report covers the others.
func (j *job) shredReport(ctx context.Context, files []iceberg.DataFile, columns []string) []VariantShredding {
	ctx, cancel := context.WithTimeout(ctx, shredReportTimeout)
	defer cancel()
	check := files[:min(len(files), maxShredReportFiles)]
	roots := make([]*schema.GroupNode, len(check))
	var wg sync.WaitGroup
	sem := make(chan struct{}, shredReportWorkers)
	for n, df := range check {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			roots[n] = j.footerSchema(ctx, df)
		}()
	}
	wg.Wait()

	type colAgg struct {
		r      VariantShredding
		fields map[string]int
		whole  map[string]bool
	}
	aggs := make([]*colAgg, len(columns))
	for i, c := range columns {
		aggs[i] = &colAgg{r: VariantShredding{Column: c, TotalFiles: len(files)}, fields: map[string]int{}, whole: map[string]bool{}}
	}
	for _, root := range roots {
		if root == nil {
			for _, a := range aggs {
				a.r.Unchecked++
			}
			continue
		}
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
	return out
}

// footerSchema reads a data file's Parquet schema from its footer (the
// file's size is known, so no HEAD); nil if it cannot be read.
func (j *job) footerSchema(ctx context.Context, df iceberg.DataFile) *schema.GroupNode {
	b, k, ok := splitS3(df.FilePath())
	if !ok {
		return nil
	}
	rf := &remoteFile{o: j.io, ctx: ctx, bucket: b, key: k, size: df.FileSizeBytes()}
	pf, err := file.NewParquetReader(rf)
	if err != nil {
		return nil
	}
	defer pf.Close()
	return pf.MetaData().Schema.Root()
}

// primitiveName names a shredded primitive layout in short, Iceberg-like
// words (string, int32, timestamptz, decimal(9,2)...): from its logical
// type when it has one, else from its physical type. arrow-go's own
// String() forms ("Int(bitWidth=64, isSigned=true)") are not for people.
func primitiveName(n *schema.PrimitiveNode) string {
	switch lt := n.LogicalType().(type) {
	case schema.StringLogicalType:
		return "string"
	case schema.IntLogicalType:
		if lt.BitWidth() <= 32 {
			return "int32"
		}
		return "int64"
	case schema.DecimalLogicalType:
		return fmt.Sprintf("decimal(%d,%d)", lt.Precision(), lt.Scale())
	case schema.DateLogicalType:
		return "date"
	case schema.TimeLogicalType:
		return "time"
	case schema.TimestampLogicalType:
		name := "timestamp"
		if lt.IsAdjustedToUTC() {
			name = "timestamptz"
		}
		if lt.TimeUnit() == schema.TimeUnitNanos {
			name += "_ns"
		}
		return name
	case schema.UUIDLogicalType:
		return "uuid"
	}
	switch n.PhysicalType() {
	case parquet.Types.Boolean:
		return "boolean"
	case parquet.Types.Int32:
		return "int32"
	case parquet.Types.Int64:
		return "int64"
	case parquet.Types.Float:
		return "float"
	case parquet.Types.Double:
		return "double"
	case parquet.Types.FixedLenByteArray:
		return "fixed"
	}
	return "binary"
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
