package load

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/iceberg-go"
	icebergio "github.com/apache/iceberg-go/io"
	"github.com/apache/iceberg-go/table"
	"github.com/google/uuid"

	"github.com/arturborycki/aistore-ui/backend/internal/load/source"
)

// written is what writeData produced: the data files to commit and what the
// result reports about them.
type written struct {
	files    []iceberg.DataFile
	rows     int64 // rows in the data files (= rows the reader yielded)
	bytes    int64
	warnings []source.Warning
	// skipped / sample: rows left out with Plan.SkipBadRows (SkipReport).
	skipped int64
	sample  []source.RowError
}

// writeData reads every batch of rdr and writes the table's data files
// (partitioned, and sorted when the table has a sort order). It never
// returns files for part of the file: the partition limit and the row count
// are checked after iceberg-go's writer finishes. Skipped rows (Plan.
// SkipBadRows) are not rows read: the reader never yields them, so the row
// check compares the files with the rows it did yield.
func (j *job) writeData(ctx context.Context, cancelWrite context.CancelFunc, tbl *table.Table, rdr array.RecordReader, opts source.Options, loadUUID uuid.UUID) (*written, error) {
	out := &written{}
	var rowsRead atomic.Int64
	writeTbl := tbl
	batches := retainedBatches(rdr, &rowsRead)
	wopts := []table.WriteRecordOption{table.WithWriteUUID(loadUUID), table.WithParquetRowGroupLimit(rowGroupLimit)}
	var sp *sortPlan
	claim := false
	if sp = planSort(tbl.Metadata(), rdr.Schema()); sp != nil {
		out.warnings = append(out.warnings, sp.warnings...)
		ut, err := unsortedTable(tbl, j.io, j.cat)
		if err != nil {
			return nil, fmt.Errorf("preparing the sorted write: %w", err)
		}
		writeTbl = ut
		first, err := fillWindow(rdr, &rowsRead)
		if err != nil {
			return nil, err
		}
		claim = sp.exact && !first.full
		if sp.exact && first.full {
			out.warnings = append(out.warnings, source.Warning{Message: fmt.Sprintf(
				"the file holds more rows than this server sorts at once (%d MiB); rows are sorted in blocks, and data files are not marked as sorted", sortWindowBytes>>20)})
		}
		if claim {
			// One fanout worker keeps every partition's rows in sorted order.
			wopts = append(wopts, table.WithMaxWriteWorkers(1))
		}
		batches = sp.sortedBatches(ctx, rdr, first, &rowsRead)
	}

	if j.shredVariants {
		// Keep load.maxPartitions enforced as rows arrive (partitionCounter):
		// count partitions here, or, when the counter cannot compute this
		// spec's partitions, infer from one row so every file opens at once.
		rows := shredInferenceRows
		if limit := j.h.Config.MaxPartitions; limit > 0 && !writeTbl.Spec().IsUnpartitioned() {
			if pc, err := newPartitionCounter(writeTbl.Spec(), writeTbl.Schema(), rdr.Schema(), limit); err != nil {
				rows = 1
			} else {
				batches = countPartitions(pc, batches, j.io.markTooManyPartitions)
			}
		}
		st, err := shreddingTable(writeTbl, j.io, j.cat, rows)
		if err != nil {
			return nil, fmt.Errorf("preparing the shredded write: %w", err)
		}
		writeTbl = st
	}

	var werr error
	for df, err := range table.WriteRecords(ctx, writeTbl, rdr.Schema(), batches, wopts...) {
		if err != nil {
			werr = err
			break
		}
		out.files = append(out.files, df)
		out.rows += df.Count()
		out.bytes += df.FileSizeBytes()
	}
	// iceberg-go's partitioned writer can drop the error of a file it could
	// not create (the partition limit, for one), and finish with the other
	// partitions' files. Never commit part of a file: check the limit and
	// that every row read was written.
	if werr == nil && j.io.tooManyPartitions() {
		werr = errTooManyPartitions
	}
	if werr == nil && rdr.Err() == nil && out.rows != rowsRead.Load() {
		werr = fmt.Errorf("the data files hold %d of the %d rows read", out.rows, rowsRead.Load())
	}
	if werr != nil {
		cancelWrite()
		// Prefer the reader's own error (row errors keep their details).
		if rerr := rdr.Err(); rerr != nil {
			werr = rerr
		}
		if j.io.tooManyPartitions() {
			werr = fmt.Errorf("%w: the file has rows for more than %d partitions", errTooManyPartitions, j.h.Config.MaxPartitions)
		}
		return nil, werr
	}
	if err := rdr.Err(); err != nil {
		return nil, err
	}

	if claim && len(out.files) > 0 {
		if err := assignSortOrderID(out.files, sp.orderID); err != nil {
			return nil, err
		}
		j.param("sortOrderId", strconv.Itoa(sp.orderID))
	}
	j.skipReport(rdr, opts, out)
	return out, nil
}

// skipReport adds the reader's skipped rows (Plan.SkipBadRows) to the
// result, the audit record and the snapshot summary.
func (j *job) skipReport(rdr array.RecordReader, opts source.Options, out *written) {
	if !opts.SkipBadRows {
		return
	}
	sr, ok := rdr.(source.SkipReport)
	if !ok {
		// A reader that cannot skip fails on the first bad row instead, so
		// none was left out.
		out.warnings = append(out.warnings, source.Warning{Message: fmt.Sprintf("skipping bad rows is not available for %s files on this server; no row was skipped", opts.Format)})
		return
	}
	out.skipped = sr.SkippedRows()
	if out.skipped <= 0 {
		out.skipped = 0
		return
	}
	out.sample = sr.SkippedSample()
	if len(out.sample) > source.MaxRowErrors {
		out.sample = out.sample[:source.MaxRowErrors]
	}
	n := strconv.FormatInt(out.skipped, 10)
	j.param("skippedRows", n)
	if j.summary == nil {
		j.summary = map[string]string{}
	}
	j.summary[SummarySkippedRows] = n
	msg := n + " row(s) with values that could not be loaded were skipped"
	if len(out.sample) > 0 {
		msg += "; first: " + describeRowError(out.sample[0])
	}
	out.warnings = append(out.warnings, source.Warning{Message: msg})
}

func describeRowError(e source.RowError) string {
	var parts []string
	if e.Line > 0 {
		parts = append(parts, "line "+strconv.FormatInt(e.Line, 10))
	}
	if e.Column != "" {
		parts = append(parts, "column "+strconv.Quote(e.Column))
	}
	parts = append(parts, e.Message)
	return strings.Join(parts, " ")
}

// retainedBatches yields the reader's batches, each retained for the
// consumer (table.WriteRecords releases every batch it receives).
func retainedBatches(rdr array.RecordReader, rowsRead *atomic.Int64) func(yield func(arrow.RecordBatch, error) bool) {
	return func(yield func(arrow.RecordBatch, error) bool) {
		for rdr.Next() {
			rec := rdr.RecordBatch()
			rec.Retain()
			rowsRead.Add(rec.NumRows())
			if !yield(rec, nil) {
				return
			}
		}
		if err := rdr.Err(); err != nil {
			yield(nil, err)
		}
	}
}

// shredInferenceRows is how many rows of each data file iceberg-go buffers
// to infer the file's shredding layout (its default is 100). A file is
// created only once its buffer is full or the input ends (see
// partitionCounter).
const shredInferenceRows = 1000

// shreddingTable is tbl with iceberg-go's variant shredding turned on, in
// memory only (like writeProps, never committed): each data file's
// top-level variant columns get a layout inferred from the file's first
// inferenceRows rows (table/internal AnalyzeVariantShredding: object
// fields present in at least 10% of the sampled values with one type
// family, nested objects and arrays included, at most 300 fields per object
// and 50 levels). Values that do not fit stay in the residual `value`, as
// parquet-format VariantShredding.md requires. iceberg-go v0.8.0 takes no
// caller-supplied layout: shredded arrays given to WriteRecords are
// unshredded by its projection, so the table property is the only way in.
func shreddingTable(tbl *table.Table, fsys icebergio.IO, cat table.CatalogIO, inferenceRows int) (*table.Table, error) {
	b, err := table.MetadataBuilderFromBase(tbl.Metadata(), tbl.MetadataLocation())
	if err != nil {
		return nil, err
	}
	if err := b.SetProperties(iceberg.Properties{
		table.ParquetShredVariantsKey:     "true",
		table.ParquetVariantBufferSizeKey: strconv.Itoa(inferenceRows),
	}); err != nil {
		return nil, err
	}
	meta, err := b.Build()
	if err != nil {
		return nil, err
	}
	return table.New(tbl.Identifier(), meta, tbl.MetadataLocation(), func(context.Context) (icebergio.IO, error) { return fsys, nil }, cat), nil
}

// mapsTopLevelVariant reports whether the mapping (added columns included)
// feeds a top-level variant column of sc from a file column, as the UI's
// loadsVariant does. iceberg-go shreds only top-level variant columns; a
// variant inside a struct, list or map is written unshredded.
func mapsTopLevelVariant(sc *iceberg.Schema, mapping []source.ColumnMapping) bool {
	variants := map[string]bool{}
	for _, f := range sc.Fields() {
		if _, ok := f.Type.(iceberg.VariantType); ok {
			variants[f.Name] = true
		}
	}
	for _, m := range mapping {
		if m.File != "" && variants[m.Table] {
			return true
		}
	}
	return false
}
