package source

import (
	"io"

	"github.com/apache/arrow-go/v18/parquet/metadata"
)

// ReadParquetFooter reads and checks the head and footer of a Parquet file
// of size bytes through r, with the same bounds as a load (PAR1 at both
// ends, a footer length that fits the file and MaxParquetFooter, and the
// pre-scan of schema elements, row groups, column chunks and nesting before
// the metadata is decoded). Adding existing Parquet files (Phase 3) uses it
// to read an object's footer with ranged GETs without reading its data.
func ReadParquetFooter(r io.ReaderAt, size int64, lim Limits) (*metadata.FileMetaData, error) {
	return readFooter(Input{ReaderAt: r, Size: size}, lim)
}
