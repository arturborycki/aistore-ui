package source

import (
	"bufio"
	"compress/flate"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
)

// cappedReader fails with ErrLimit once more than max bytes were read.
type cappedReader struct {
	r   io.Reader
	n   int64
	max int64
	// soft ends the stream quietly at the cap instead (preview samples).
	soft bool
}

func (c *cappedReader) Read(p []byte) (int, error) {
	if c.n >= c.max {
		if c.soft {
			return 0, io.EOF
		}
		// Look one byte further: input of exactly max bytes is fine.
		var one [1]byte
		n, err := c.r.Read(one[:])
		if n == 0 && err != nil {
			return 0, err
		}
		return 0, fmt.Errorf("%w: the file decompresses to more than %d bytes", ErrLimit, c.max)
	}
	if rem := c.max - c.n; int64(len(p)) > rem {
		p = p[:rem]
	}
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// gzipMagic starts every gzip member (RFC 1952).
var gzipMagic = []byte{0x1f, 0x8b}

// decompress returns r, transparently gunzipped when it starts with the gzip
// magic bytes. Decompressed bytes are capped at max: beyond it, the reader
// fails with ErrLimit, or with soft just ends (a preview sample).
func decompress(r io.Reader, max int64, soft bool) (io.Reader, bool, error) {
	br := bufio.NewReaderSize(r, 64<<10)
	head, err := br.Peek(2)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, false, err
	}
	if len(head) < 2 || head[0] != gzipMagic[0] || head[1] != gzipMagic[1] {
		return br, false, nil
	}
	zr, err := gzip.NewReader(br)
	if err != nil {
		return nil, true, fmt.Errorf("%w: gzip header: %v", ErrFormat, err)
	}
	return &gzipErrReader{&cappedReader{r: zr, max: max, soft: soft}}, true, nil
}

// gzipErrReader marks gzip stream corruption as ErrFormat.
type gzipErrReader struct{ r io.Reader }

func (g *gzipErrReader) Read(p []byte) (int, error) {
	n, err := g.r.Read(p)
	if err != nil && err != io.EOF && !errors.Is(err, ErrLimit) {
		var corrupt flate.CorruptInputError
		if errors.Is(err, gzip.ErrChecksum) || errors.Is(err, gzip.ErrHeader) || errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &corrupt) {
			err = fmt.Errorf("%w: gzip: %w", ErrFormat, err)
		}
	}
	return n, err
}
