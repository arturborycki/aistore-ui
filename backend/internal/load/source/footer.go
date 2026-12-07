package source

import (
	"bytes"
	"encoding/binary"
	"fmt"

	"github.com/apache/arrow-go/v18/parquet/metadata"
)

// Bounds on what a Parquet footer may declare, checked on the raw bytes
// before the metadata is decoded (decoding allocates far more than the
// bytes it reads, so a small hostile footer could cost a lot).
const (
	maxSchemaElements = 100_000
	maxRowGroups      = 100_000
	maxColumnChunks   = 200_000
	maxThriftNesting  = 64
)

var (
	parquetMagic    = []byte("PAR1")
	parquetEncMagic = []byte("PARE")
)

// footerMetadata checks the trailer of a Parquet file (the last bytes,
// ending with the 4-byte footer length and "PAR1") and returns the encoded
// metadata. fileSize is the whole file's size (0 when tail is the file).
func footerMetadata(tail []byte, fileSize int64) ([]byte, error) {
	if fileSize <= 0 {
		fileSize = int64(len(tail))
	}
	if len(tail) < 8 || fileSize < 12 {
		return nil, fmt.Errorf("%w: too short for a Parquet file", ErrFormat)
	}
	magic := tail[len(tail)-4:]
	if bytes.Equal(magic, parquetEncMagic) {
		return nil, fmt.Errorf("%w: encrypted Parquet files are not supported", ErrFormat)
	}
	if !bytes.Equal(magic, parquetMagic) {
		return nil, fmt.Errorf("%w: not a Parquet file (no PAR1 at the end)", ErrFormat)
	}
	n := int64(binary.LittleEndian.Uint32(tail[len(tail)-8:]))
	switch {
	case n == 0:
		return nil, fmt.Errorf("%w: the Parquet footer is empty", ErrFormat)
	case n+12 > fileSize:
		return nil, fmt.Errorf("%w: the Parquet footer length (%d bytes) does not fit the file (%d bytes)", ErrFormat, n, fileSize)
	case n > MaxParquetFooter:
		return nil, fmt.Errorf("%w: the Parquet footer is %d bytes; at most %d are allowed", ErrLimit, n, MaxParquetFooter)
	case n+8 > int64(len(tail)):
		return nil, fmt.Errorf("%w: the sample holds %d bytes but the footer needs the last %d", ErrFormat, len(tail), n+8)
	}
	return tail[int64(len(tail))-8-n : len(tail)-8], nil
}

// footerShape is what the raw footer declares.
type footerShape struct {
	numRows     int64
	topLevel    int
	leaves      int
	depth       int
	rowGroups   int
	chunks      int
	numChildren []int32
}

// decodeFooter bounds and then decodes Parquet metadata.
func decodeFooter(raw []byte, lim Limits) (meta *metadata.FileMetaData, err error) {
	shape, err := scanFooter(raw)
	if err != nil {
		return nil, err
	}
	if err := shape.check(lim); err != nil {
		return nil, err
	}
	defer func() {
		if r := recover(); r != nil {
			meta, err = nil, fmt.Errorf("%w: broken Parquet footer: %v", ErrFormat, r)
		}
	}()
	meta, err = metadata.NewFileMetaData(raw, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: broken Parquet footer: %v", ErrFormat, err)
	}
	if meta.IsSetEncryptionAlgorithm() {
		return nil, fmt.Errorf("%w: encrypted Parquet files are not supported", ErrFormat)
	}
	if meta.NumRows < 0 {
		return nil, fmt.Errorf("%w: the Parquet footer has a negative row count", ErrFormat)
	}
	return meta, nil
}

func (s *footerShape) check(lim Limits) error {
	switch {
	case s.topLevel > lim.MaxColumns:
		return fmt.Errorf("%w: the file has %d columns; at most %d are allowed", ErrLimit, s.topLevel, lim.MaxColumns)
	case s.leaves > lim.MaxColumns*10:
		return fmt.Errorf("%w: the file has %d leaf columns; at most %d are allowed", ErrLimit, s.leaves, lim.MaxColumns*10)
	case s.depth > lim.MaxNestedDepth:
		return fmt.Errorf("%w: the file's columns are nested %d deep; at most %d are allowed", ErrLimit, s.depth, lim.MaxNestedDepth)
	case s.topLevel == 0:
		return fmt.Errorf("%w: the Parquet file has no columns", ErrFormat)
	}
	return nil
}

// scanFooter walks the Thrift compact encoding of FileMetaData without
// building it: schema element count and nesting, row group and column chunk
// counts. Field ids follow parquet.thrift.
func scanFooter(raw []byte) (*footerShape, error) {
	r := &tcReader{b: raw}
	s := &footerShape{}
	err := r.structFields(0, func(id int16, typ byte) error {
		switch {
		case id == 2 && typ == tcList: // schema: list<SchemaElement>
			et, n, err := r.listHeader(maxSchemaElements, "schema elements")
			if err != nil {
				return err
			}
			if et != tcStruct {
				return r.fail("schema is not a list of structs")
			}
			s.numChildren = make([]int32, 0, n)
			for range n {
				nc := int32(-1)
				if err := r.structFields(1, func(id int16, typ byte) error {
					if id == 5 && typ == tcI32 {
						v, err := r.zigzag()
						if err != nil {
							return err
						}
						if v < 0 || v > maxSchemaElements {
							return r.fail("bad num_children")
						}
						nc = int32(v)
						return nil
					}
					return r.skip(typ, 1)
				}); err != nil {
					return err
				}
				s.numChildren = append(s.numChildren, nc)
			}
			return nil
		case id == 3 && typ == tcI64:
			v, err := r.zigzag()
			s.numRows = v
			return err
		case id == 4 && typ == tcList: // row_groups: list<RowGroup>
			et, n, err := r.listHeader(maxRowGroups, "row groups")
			if err != nil {
				return err
			}
			if et != tcStruct {
				return r.fail("row_groups is not a list of structs")
			}
			s.rowGroups = n
			for range n {
				if err := r.structFields(1, func(id int16, typ byte) error {
					if id == 1 && typ == tcList { // columns: list<ColumnChunk>
						et, n, err := r.listHeader(maxColumnChunks, "column chunks")
						if err != nil {
							return err
						}
						s.chunks += n
						if s.chunks > maxColumnChunks {
							return fmt.Errorf("%w: the Parquet footer declares more than %d column chunks", ErrLimit, maxColumnChunks)
						}
						for range n {
							if err := r.skip(et, 2); err != nil {
								return err
							}
						}
						return nil
					}
					return r.skip(typ, 1)
				}); err != nil {
					return err
				}
			}
			return nil
		}
		return r.skip(typ, 0)
	})
	if err != nil {
		return nil, err
	}
	return s, s.walkSchema()
}

// walkSchema checks that the flat schema list forms one tree and measures
// its depth and width.
func (s *footerShape) walkSchema() error {
	if len(s.numChildren) == 0 {
		return fmt.Errorf("%w: the Parquet footer has no schema", ErrFormat)
	}
	root := s.numChildren[0]
	if root <= 0 {
		return fmt.Errorf("%w: the Parquet file has no columns", ErrFormat)
	}
	s.topLevel = int(root)
	stack := []int32{root}
	for _, nc := range s.numChildren[1:] {
		if len(stack) == 0 {
			return fmt.Errorf("%w: the Parquet schema has elements outside its root", ErrFormat)
		}
		stack[len(stack)-1]--
		if nc > 0 {
			stack = append(stack, nc)
			s.depth = max(s.depth, len(stack)-1)
		} else {
			s.leaves++
		}
		for len(stack) > 0 && stack[len(stack)-1] == 0 {
			stack = stack[:len(stack)-1]
		}
	}
	if len(stack) != 0 {
		return fmt.Errorf("%w: the Parquet schema is truncated", ErrFormat)
	}
	s.depth++ // the top-level fields themselves
	return nil
}

// ---------------------------------------------------------------- Thrift compact reader

const (
	tcStop   = 0
	tcTrue   = 1
	tcFalse  = 2
	tcByte   = 3
	tcI16    = 4
	tcI32    = 5
	tcI64    = 6
	tcDouble = 7
	tcBinary = 8
	tcList   = 9
	tcSet    = 10
	tcMap    = 11
	tcStruct = 12
)

type tcReader struct {
	b []byte
	i int
}

func (r *tcReader) fail(msg string) error {
	return fmt.Errorf("%w: broken Parquet footer at byte %d: %s", ErrFormat, r.i, msg)
}

func (r *tcReader) byte1() (byte, error) {
	if r.i >= len(r.b) {
		return 0, r.fail("unexpected end")
	}
	c := r.b[r.i]
	r.i++
	return c, nil
}

func (r *tcReader) varint() (uint64, error) {
	var v uint64
	for shift := 0; shift < 64; shift += 7 {
		c, err := r.byte1()
		if err != nil {
			return 0, err
		}
		v |= uint64(c&0x7f) << shift
		if c < 0x80 {
			return v, nil
		}
	}
	return 0, r.fail("varint too long")
}

func (r *tcReader) zigzag() (int64, error) {
	u, err := r.varint()
	return int64(u>>1) ^ -int64(u&1), err
}

func (r *tcReader) remaining() int { return len(r.b) - r.i }

func (r *tcReader) advance(n uint64) error {
	if n > uint64(r.remaining()) {
		return r.fail("length beyond the end")
	}
	r.i += int(n)
	return nil
}

// listHeader reads a list or set header; every element takes at least one
// byte, so a size beyond the remaining bytes is a lie.
func (r *tcReader) listHeader(max int, what string) (byte, int, error) {
	h, err := r.byte1()
	if err != nil {
		return 0, 0, err
	}
	size := uint64(h >> 4)
	if size == 15 {
		if size, err = r.varint(); err != nil {
			return 0, 0, err
		}
	}
	if size > uint64(r.remaining()) {
		return 0, 0, r.fail("list longer than the footer")
	}
	if size > uint64(max) {
		return 0, 0, fmt.Errorf("%w: the Parquet footer declares more than %d %s", ErrLimit, max, what)
	}
	return h & 0x0f, int(size), nil
}

// structFields calls fn for each field of a struct until STOP; fn must
// consume the field's value.
func (r *tcReader) structFields(depth int, fn func(id int16, typ byte) error) error {
	if depth > maxThriftNesting {
		return r.fail("nested too deep")
	}
	var last int16
	for {
		h, err := r.byte1()
		if err != nil {
			return err
		}
		typ := h & 0x0f
		if typ == tcStop {
			return nil
		}
		id := last + int16(h>>4)
		if h>>4 == 0 {
			v, err := r.zigzag()
			if err != nil {
				return err
			}
			id = int16(v)
		}
		last = id
		if err := fn(id, typ); err != nil {
			return err
		}
	}
}

func (r *tcReader) skip(typ byte, depth int) error {
	if depth > maxThriftNesting {
		return r.fail("nested too deep")
	}
	switch typ {
	case tcTrue, tcFalse:
		return nil
	case tcByte:
		return r.advance(1)
	case tcI16, tcI32, tcI64:
		_, err := r.varint()
		return err
	case tcDouble:
		return r.advance(8)
	case tcBinary:
		n, err := r.varint()
		if err != nil {
			return err
		}
		return r.advance(n)
	case tcList, tcSet:
		et, n, err := r.listHeader(1<<30, "list elements")
		if err != nil {
			return err
		}
		for range n {
			if et == tcTrue || et == tcFalse {
				err = r.advance(1)
			} else {
				err = r.skip(et, depth+1)
			}
			if err != nil {
				return err
			}
		}
		return nil
	case tcMap:
		n, err := r.varint()
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		if n > uint64(r.remaining())/2 {
			return r.fail("map longer than the footer")
		}
		kv, err := r.byte1()
		if err != nil {
			return err
		}
		for range n {
			for _, t := range []byte{kv >> 4, kv & 0x0f} {
				if t == tcTrue || t == tcFalse {
					err = r.advance(1)
				} else {
					err = r.skip(t, depth+1)
				}
				if err != nil {
					return err
				}
			}
		}
		return nil
	case tcStruct:
		return r.structFields(depth+1, func(_ int16, typ byte) error { return r.skip(typ, depth+1) })
	}
	return r.fail(fmt.Sprintf("unknown Thrift type %d", typ))
}
