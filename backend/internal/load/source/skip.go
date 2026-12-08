package source

import (
	"fmt"
	"slices"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
)

// Skip-bad-rows mode (Options.SkipBadRows, docs/DATA_LOADING.md §7).
//
// Every reader builds a batch with all of its rows, a bad value becoming a
// null, and reports row errors to an errSink. Without skip mode the sink
// keeps the first MaxRowErrors and the reader fails. In skip mode the sink
// keeps the first error of each bad row of the current batch; at the end of
// the batch the reader hands them to its skipper, which counts them against
// the limit, and drops those rows from the batch (keepRows), so every
// column of a returned batch has the same length.
//
// What can be skipped: rows with a value that cannot be converted, a null
// in a required column or field, a CSV line with the wrong number of
// fields, and an NDJSON line that is not a JSON object (or not JSON at
// all). What still fails the load: CSV quoting errors (the reader cannot
// resynchronise), invalid UTF-8 and NUL bytes, limits, gzip corruption and
// Parquet page errors.

// skipper counts skipped rows and implements SkipReport for a reader.
type skipper struct {
	on     bool
	max    int64
	n      int64
	sample []RowError
}

func newSkipper(opts Options) skipper {
	s := skipper{on: opts.SkipBadRows, max: opts.MaxSkippedRows}
	if s.max <= 0 {
		s.max = DefaultMaxSkippedRows
	}
	return s
}

// SkippedRows is how many rows were left out.
func (s *skipper) SkippedRows() int64 { return s.n }

// SkippedSample is up to MaxRowErrors of the reasons, in file order.
func (s *skipper) SkippedSample() []RowError { return slices.Clone(s.sample) }

// absorb counts the bad rows of one batch (in file order). It returns the
// error that fails the load once a row is one more than the limit allows.
func (s *skipper) absorb(bad []RowError) *RowErrors {
	for _, e := range bad {
		if s.n >= s.max {
			return &RowErrors{Errors: []RowError{
				{Line: e.Line, Row: e.Row, Message: fmt.Sprintf("more than %d rows had bad values: the skip limit was reached, so the load stops here", s.max)},
				e,
			}}
		}
		s.n++
		if len(s.sample) < MaxRowErrors {
			s.sample = append(s.sample, e)
		}
	}
	return nil
}

// keepRows returns cols without the rows at the (ascending, in-batch)
// indices drop, as a new batch owned by the caller; nil when no row is
// left. cols are not released.
func keepRows(mem memory.Allocator, sc *arrow.Schema, cols []arrow.Array, n int, drop []int) (arrow.RecordBatch, error) {
	type run struct{ from, to int }
	var runs []run
	start := 0
	for _, d := range drop {
		if d > start {
			runs = append(runs, run{start, d})
		}
		start = d + 1
	}
	if start < n {
		runs = append(runs, run{start, n})
	}
	kept := 0
	for _, r := range runs {
		kept += r.to - r.from
	}
	if kept == 0 {
		return nil, nil
	}
	out := make([]arrow.Array, len(cols))
	defer func() {
		for _, a := range out {
			if a != nil {
				a.Release()
			}
		}
	}()
	parts := make([]arrow.Array, len(runs))
	for i, c := range cols {
		for k, r := range runs {
			parts[k] = array.NewSlice(c, int64(r.from), int64(r.to))
		}
		// Concatenate copies even a single run, so the batch does not keep
		// the dropped rows' memory alive and starts at offset 0.
		a, err := array.Concatenate(parts, mem)
		for k := range parts {
			parts[k].Release()
			parts[k] = nil
		}
		if err != nil {
			return nil, fmt.Errorf("dropping skipped rows: %w", err)
		}
		out[i] = a
	}
	return array.NewRecordBatch(sc, out, int64(kept)), nil
}

// filterBatch applies the skip mode to a finished batch: it counts the
// batch's bad rows (first is the batch's first row number, 1-based) and
// returns the batch without them. It takes ownership of rec. A nil batch
// and nil error mean every row was dropped.
func filterBatch(mem memory.Allocator, rec arrow.RecordBatch, first int64, sink *errSink, skip *skipper) (arrow.RecordBatch, error) {
	bad := sink.takeBad()
	if len(bad) == 0 {
		return rec, nil
	}
	if fail := skip.absorb(bad); fail != nil {
		rec.Release()
		return nil, fail
	}
	drop := make([]int, len(bad))
	for i, e := range bad {
		drop[i] = int(e.Row - first)
	}
	defer rec.Release()
	return keepRows(mem, rec.Schema(), rec.Columns(), int(rec.NumRows()), drop)
}
