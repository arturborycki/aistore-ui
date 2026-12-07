package source

import (
	"errors"
	"fmt"
	"strings"
)

// Defaults and absolute caps for Limits (docs/DATA_LOADING.md §8).
const (
	DefaultMaxColumns     = 1000
	DefaultMaxFieldBytes  = 1 << 20
	DefaultMaxNestedDepth = 32
	// AbsoluteMaxInflated caps decompressed gzip input whatever MaxInflated says.
	AbsoluteMaxInflated int64 = 4 << 30
	// MaxSampleRows is how many CSV data rows Infer looks at.
	MaxSampleRows = 10000
	// MaxPreviewRows is how many rows a Preview carries.
	MaxPreviewRows = 50
	// MaxParquetFooter bounds a Parquet footer (the preview sample cap).
	MaxParquetFooter = 16 << 20
	// maxBatchBytes flushes a CSV batch early when its text gets this large,
	// so wide rows cannot make one batch arbitrarily big.
	maxBatchBytes = 32 << 20
	// maxSampleInflated bounds how much of a gzip sample Infer decompresses.
	maxSampleInflated = 64 << 20
)

// ErrMapping marks a mapping that cannot be loaded (a blocking CheckMapping
// problem found by Open). Wrap it with details.
var ErrMapping = errors.New("mapping not usable")

func (l Limits) withDefaults() Limits {
	if l.MaxColumns <= 0 {
		l.MaxColumns = DefaultMaxColumns
	}
	if l.MaxFieldBytes <= 0 {
		l.MaxFieldBytes = DefaultMaxFieldBytes
	}
	if l.MaxInflated <= 0 || l.MaxInflated > AbsoluteMaxInflated {
		l.MaxInflated = AbsoluteMaxInflated
	}
	if l.MaxNestedDepth <= 0 || l.MaxNestedDepth > DefaultMaxNestedDepth {
		l.MaxNestedDepth = DefaultMaxNestedDepth
	}
	return l
}

// csvConfig is CSVOptions validated and with defaults applied.
type csvConfig struct {
	delim, quote, escape byte
	noQuote              bool
	header               bool
	nulls                []string
	trim                 bool
	dateFormat, tsFormat string
	tsFormatHasZone      bool
}

func (o CSVOptions) config() (csvConfig, error) {
	c := csvConfig{delim: ',', quote: '"', header: true, trim: o.TrimSpace,
		dateFormat: o.DateFormat, tsFormat: o.TimestampFormat}
	switch o.Delimiter {
	case "", ",":
	case ";", "\t", "|":
		c.delim = o.Delimiter[0]
	case `\t`, "tab":
		c.delim = '\t'
	default:
		return c, fmt.Errorf("%w: delimiter must be one of , ; tab |", ErrFormat)
	}
	switch {
	case o.Quote == "":
	case o.Quote == "none":
		c.noQuote = true
	case len(o.Quote) == 1 && isQuoteChar(o.Quote[0]):
		c.quote = o.Quote[0]
	default:
		return c, fmt.Errorf("%w: quote must be a single \" or ' character", ErrFormat)
	}
	c.escape = c.quote
	switch {
	case o.Escape == "":
	case len(o.Escape) == 1 && (o.Escape[0] == '\\' || isQuoteChar(o.Escape[0])):
		c.escape = o.Escape[0]
	default:
		return c, fmt.Errorf("%w: escape must be \\ or the quote character", ErrFormat)
	}
	if c.delim == c.quote && !c.noQuote {
		return c, fmt.Errorf("%w: delimiter and quote must differ", ErrFormat)
	}
	if o.Header != nil {
		c.header = *o.Header
	}
	if o.NullMarkers == nil {
		c.nulls = []string{"", `\N`}
	} else {
		c.nulls = o.NullMarkers
	}
	if c.tsFormat != "" {
		c.tsFormatHasZone = strings.Contains(c.tsFormat, "Z07") || strings.Contains(c.tsFormat, "-07") ||
			strings.Contains(c.tsFormat, "MST")
	}
	return c, nil
}

func isQuoteChar(b byte) bool { return b == '"' || b == '\'' }

// isNull reports whether an unquoted field is a null marker. Quoted fields
// are never null: `""` is the empty string.
func (c *csvConfig) isNull(s string, quoted bool) bool {
	if quoted {
		return false
	}
	for _, m := range c.nulls {
		if s == m {
			return true
		}
	}
	return false
}
