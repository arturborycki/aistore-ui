package source

import (
	"archive/zip"
	"bufio"
	"bytes"
	"compress/flate"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	"path"
	"sort"
	"strconv"
	"strings"
)

// Excel (.xlsx) input, Phase 3 (docs/DATA_LOADING.md §4.4, "Excel").
//
// An .xlsx file is a zip archive of XML parts. It is read with the standard
// library only (archive/zip for the central directory, compress/flate and
// encoding/xml for the parts), not with a spreadsheet library: excelize, the
// usual choice, reads the whole upload into memory (OpenReader calls
// io.ReadAll) and unzips every part up front, spilling large ones to temp
// files, which neither fits the load's memory budget nor the read-only
// container. Here the archive is read with random access (the staged upload,
// through ranged GETs), every part is inflated as a stream, and the sheet is
// scanned row by row.
//
// The file is untrusted (§8). Before archive/zip sees the central directory,
// its entry count and size are checked from the end record; before a part is
// inflated, its declared size (which archive/zip and entryReader enforce) is
// checked against a cap for that part and against the total; XML tokens are
// bounded in size and nesting; the shared strings table is bounded in bytes
// and entries; and nothing is ever allocated from a size the file claims
// (<dimension>, count attributes, row and column numbers).

const (
	// maxZipEntries bounds the archive's entries (a workbook has a few
	// dozen; one with many sheets, images and pivot caches a few hundred).
	maxZipEntries = 10000
	// maxZipDirectory bounds the central directory's size in bytes.
	maxZipDirectory = 16 << 20
	// maxXLSXPart bounds the inflated size of a workbook, relationships or
	// styles part.
	maxXLSXPart = 64 << 20
	// Preview samples inflate at most this much (and stop quietly there).
	maxSampleXLSXInflate = 256 << 20
	// maxCellStyles bounds the cellXfs entries (Excel allows 64 000).
	maxCellStyles = 1 << 16
	// maxXMLDepth bounds element nesting in any part (a sheet nests ~6 deep).
	maxXMLDepth = 64
	// MaxXLSXSample is the largest preview sample: the whole file when it
	// is no larger, else byte ranges of it (Options.SampleRanges).
	MaxXLSXSample = 16 << 20
	// maxSampleRanges bounds Options.SampleRanges.
	maxSampleRanges = 1024
	// Excel's grid.
	maxExcelColumns = 16384
	maxExcelRows    = 1 << 20
)

// Shared strings kept in memory: their text (without markup) and their
// number. Variables so tests can lower them.
var (
	maxSharedStringsText = 128 << 20
	maxSharedStrings     = 8 << 20
	// Preview samples keep less (and stop quietly at the cap).
	maxSampleSharedText = 32 << 20
)

// errSampleEnd ends a preview sample: a read fell outside the sample's
// ranges, or a part reached the preview's inflate or memory cap.
var errSampleEnd = errors.New("end of the preview sample")

// ByteRange is one range of a file, for Options.SampleRanges.
type ByteRange struct {
	Offset int64 `json:"offset"`
	Length int64 `json:"length"`
}

// ---------------------------------------------------------------- sparse sample

// sparseReaderAt serves the ranges of a file that a preview sample holds;
// reading anything else fails with errSampleEnd.
type sparseReaderAt struct {
	segs []sparseSeg
	size int64
}

type sparseSeg struct {
	off  int64
	data []byte
}

// newSparse checks ranges (ascending, not overlapping, inside the file,
// together exactly the sample's length) and maps them onto the sample.
func newSparse(sample []byte, ranges []ByteRange, size int64) (*sparseReaderAt, error) {
	if len(ranges) > maxSampleRanges {
		return nil, fmt.Errorf("%w: the sample has more than %d ranges", ErrFormat, maxSampleRanges)
	}
	if size <= 0 {
		return nil, fmt.Errorf("%w: the file size is needed with sample ranges", ErrFormat)
	}
	s := &sparseReaderAt{size: size}
	var at, end int64
	for i, r := range ranges {
		if r.Length <= 0 || r.Offset < end || r.Offset > size || r.Length > size-r.Offset || at+r.Length > int64(len(sample)) {
			return nil, fmt.Errorf("%w: sample range %d (%d+%d) is empty, out of order or outside the file", ErrFormat, i, r.Offset, r.Length)
		}
		data := sample[at : at+r.Length]
		if n := len(s.segs); n > 0 && s.segs[n-1].off+int64(len(s.segs[n-1].data)) == r.Offset {
			// Adjacent: one segment (the sample is contiguous here too).
			last := &s.segs[n-1]
			last.data = sample[at-int64(len(last.data)) : at+r.Length]
		} else {
			s.segs = append(s.segs, sparseSeg{off: r.Offset, data: data})
		}
		at += r.Length
		end = r.Offset + r.Length
	}
	if at != int64(len(sample)) {
		return nil, fmt.Errorf("%w: the sample ranges cover %d bytes, the sample has %d", ErrFormat, at, len(sample))
	}
	return s, nil
}

func (s *sparseReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("negative offset")
	}
	if off >= s.size {
		return 0, io.EOF
	}
	i := sort.Search(len(s.segs), func(i int) bool { return s.segs[i].off+int64(len(s.segs[i].data)) > off })
	if i == len(s.segs) || s.segs[i].off > off {
		return 0, errSampleEnd
	}
	n := copy(p, s.segs[i].data[off-s.segs[i].off:])
	if n < len(p) {
		if off+int64(n) >= s.size {
			return n, io.EOF
		}
		return n, errSampleEnd
	}
	return n, nil
}

// ---------------------------------------------------------------- zip directory

// checkZipDirectory reads the end-of-central-directory record (and its
// zip64 form) and refuses archives with too many entries or too large a
// directory, before archive/zip allocates anything for them.
func checkZipDirectory(ra io.ReaderAt, size int64) error {
	const eocdLen, maxComment = 22, 65535
	if size < eocdLen {
		return fmt.Errorf("%w: the file is too short to be an .xlsx workbook", ErrFormat)
	}
	n := min(size, eocdLen+maxComment)
	buf := make([]byte, n)
	if _, err := ra.ReadAt(buf, size-n); err != nil && err != io.EOF {
		return zipReadErr(err)
	}
	p := -1
	for i := len(buf) - eocdLen; i >= 0; i-- {
		if binary.LittleEndian.Uint32(buf[i:]) == 0x06054b50 {
			p = i
			break
		}
	}
	if p < 0 {
		return fmt.Errorf("%w: the file is not an .xlsx workbook (no zip directory)", ErrFormat)
	}
	rec := buf[p:]
	entries := uint64(binary.LittleEndian.Uint16(rec[10:]))
	dirSize := uint64(binary.LittleEndian.Uint32(rec[12:]))
	dirOff := uint64(binary.LittleEndian.Uint32(rec[16:]))
	if entries == 0xFFFF || dirSize == 0xFFFFFFFF || dirOff == 0xFFFFFFFF {
		// zip64: the locator sits just before the end record.
		loc := size - n + int64(p) - 20
		if loc >= 0 {
			var l [20]byte
			if _, err := ra.ReadAt(l[:], loc); err != nil && err != io.EOF {
				return zipReadErr(err)
			}
			if binary.LittleEndian.Uint32(l[:]) == 0x07064b50 {
				off := binary.LittleEndian.Uint64(l[8:])
				if size < 56 || off > uint64(size-56) {
					return fmt.Errorf("%w: broken zip64 directory", ErrFormat)
				}
				var r [56]byte
				if _, err := ra.ReadAt(r[:], int64(off)); err != nil && err != io.EOF {
					return zipReadErr(err)
				}
				if binary.LittleEndian.Uint32(r[:]) != 0x06064b50 {
					return fmt.Errorf("%w: broken zip64 directory", ErrFormat)
				}
				entries = binary.LittleEndian.Uint64(r[32:])
				dirSize = binary.LittleEndian.Uint64(r[40:])
			}
		}
	}
	if entries > maxZipEntries {
		return fmt.Errorf("%w: the workbook has %d parts; at most %d are accepted", ErrLimit, entries, maxZipEntries)
	}
	if dirSize > maxZipDirectory {
		return fmt.Errorf("%w: the workbook's zip directory is %d bytes; at most %d are accepted", ErrLimit, dirSize, maxZipDirectory)
	}
	return nil
}

func zipReadErr(err error) error {
	if errors.Is(err, errSampleEnd) {
		return fmt.Errorf("%w: the preview sample does not include the workbook's zip directory", ErrFormat)
	}
	return err
}

// ---------------------------------------------------------------- parts

// entryReader inflates one part, counting its bytes against the part's
// declared size, the book's total, and checking the CRC at the end.
type entryReader struct {
	r       io.Reader
	f       *zip.File
	n       uint64
	crc     hash.Hash32
	book    *xlsxBook
	partCap int64
}

func (e *entryReader) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	e.n += uint64(n)
	e.crc.Write(p[:n])
	e.book.inflated += int64(n)
	if e.n > e.f.UncompressedSize64 {
		return n, fmt.Errorf("%w: part %s is larger than its zip entry says", ErrFormat, e.f.Name)
	}
	if e.book.inflated > e.book.maxInflated || (e.partCap > 0 && int64(e.n) > e.partCap) {
		if e.book.sample {
			return n, errSampleEnd
		}
		return n, fmt.Errorf("%w: the workbook decompresses to more than %d bytes", ErrLimit, e.book.maxInflated)
	}
	switch {
	case err == io.EOF:
		if e.n != e.f.UncompressedSize64 {
			return n, fmt.Errorf("%w: part %s is shorter than its zip entry says", ErrFormat, e.f.Name)
		}
		if e.crc.Sum32() != e.f.CRC32 {
			return n, fmt.Errorf("%w: part %s fails its checksum", ErrFormat, e.f.Name)
		}
	case err != nil && !errors.Is(err, errSampleEnd):
		var corrupt flate.CorruptInputError
		if errors.As(err, &corrupt) || errors.Is(err, io.ErrUnexpectedEOF) {
			err = fmt.Errorf("%w: part %s: %v", ErrFormat, e.f.Name, err)
		}
	}
	return n, err
}

// xlsxBook is an opened workbook: its parts, sheets, cell styles and shared
// strings.
type xlsxBook struct {
	ra          io.ReaderAt
	size        int64
	files       map[string]*zip.File
	lim         Limits
	sample      bool // a preview sample: caps end it quietly
	inflated    int64
	maxInflated int64
	date1904    bool
	sheets      []sheetRef
	styles      []styleKind
	sst         sharedStrings
}

type sheetRef struct {
	name, part string
}

// openBook checks the container and reads the workbook, its relationships,
// styles and shared strings. A sample (preview) may lack parts of the file:
// the shared strings then end early, and a sheet ends where the sample does.
func openBook(ra io.ReaderAt, size int64, lim Limits, sample bool) (*xlsxBook, error) {
	var magic [8]byte
	if _, err := ra.ReadAt(magic[:], 0); err != nil && err != io.EOF {
		return nil, zipReadErr(err)
	}
	switch {
	case bytes.HasPrefix(magic[:], []byte{0xD0, 0xCF, 0x11, 0xE0}):
		return nil, fmt.Errorf("%w: the file is an old .xls workbook or a password-protected .xlsx; save it as an unprotected .xlsx", ErrFormat)
	case !bytes.HasPrefix(magic[:], []byte("PK\x03\x04")):
		return nil, fmt.Errorf("%w: the file is not an .xlsx workbook", ErrFormat)
	}
	if err := checkZipDirectory(ra, size); err != nil {
		return nil, err
	}
	zr, err := zip.NewReader(ra, size)
	if err != nil && !errors.Is(err, zip.ErrInsecurePath) {
		if errors.Is(err, errSampleEnd) {
			return nil, zipReadErr(err)
		}
		return nil, fmt.Errorf("%w: the file is not a readable .xlsx workbook: %v", ErrFormat, err)
	}
	b := &xlsxBook{ra: ra, size: size, files: map[string]*zip.File{}, lim: lim, sample: sample, maxInflated: lim.MaxInflated}
	if sample {
		b.maxInflated = min(b.maxInflated, maxSampleXLSXInflate)
	}
	for _, f := range zr.File {
		if strings.HasSuffix(f.Name, "/") {
			continue
		}
		name := strings.TrimPrefix(f.Name, "/")
		key := strings.ToLower(name) // part names are case-insensitive (OPC)
		if _, dup := b.files[key]; dup {
			return nil, fmt.Errorf("%w: the workbook has two parts named %q", ErrFormat, name)
		}
		b.files[key] = f
	}

	wbPart := "xl/workbook.xml"
	if rels, err := b.readRels("_rels/.rels", ""); err != nil {
		return nil, err
	} else {
		for _, r := range rels {
			if strings.HasSuffix(r.typ, "/officeDocument") {
				wbPart = r.target
				break
			}
		}
	}
	if err := b.readWorkbook(wbPart); err != nil {
		return nil, err
	}
	return b, nil
}

func (b *xlsxBook) part(name string) *zip.File { return b.files[strings.ToLower(name)] }

// open inflates a part. partCap bounds its declared size (0: the book's
// remaining total).
func (b *xlsxBook) open(f *zip.File, partCap int64) (io.Reader, error) {
	if f.Flags&0x1 != 0 {
		return nil, fmt.Errorf("%w: part %s is encrypted", ErrFormat, f.Name)
	}
	if !b.sample {
		if partCap > 0 && f.UncompressedSize64 > uint64(partCap) {
			return nil, fmt.Errorf("%w: part %s decompresses to %d bytes; at most %d are accepted", ErrLimit, f.Name, f.UncompressedSize64, partCap)
		}
		if f.UncompressedSize64 > uint64(b.maxInflated-b.inflated) {
			return nil, fmt.Errorf("%w: the workbook decompresses to more than %d bytes", ErrLimit, b.maxInflated)
		}
	}
	off, err := f.DataOffset()
	if err != nil {
		if errors.Is(err, errSampleEnd) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: part %s: %v", ErrFormat, f.Name, err)
	}
	if f.CompressedSize64 > uint64(b.size-off) || off > b.size {
		return nil, fmt.Errorf("%w: part %s extends past the end of the file", ErrFormat, f.Name)
	}
	br := bufio.NewReaderSize(io.NewSectionReader(b.ra, off, int64(f.CompressedSize64)), 256<<10)
	var r io.Reader
	switch f.Method {
	case zip.Store:
		r = br
	case zip.Deflate:
		r = flate.NewReader(br)
	default:
		return nil, fmt.Errorf("%w: part %s uses compression method %d; only deflate is supported", ErrFormat, f.Name, f.Method)
	}
	er := &entryReader{r: r, f: f, crc: crc32.NewIEEE(), book: b}
	if b.sample {
		er.partCap = partCap
	}
	return er, nil
}

// ---------------------------------------------------------------- XML

// xmlGuard bounds the bytes between two '<' (a tag with its attributes, or
// one text node), so encoding/xml never buffers more than that.
type xmlGuard struct {
	r    *bufio.Reader
	run  int
	max  int
	part string
}

func (g *xmlGuard) ReadByte() (byte, error) {
	c, err := g.r.ReadByte()
	if err != nil {
		return c, err
	}
	if c == '<' {
		g.run = 0
	} else if g.run++; g.run > g.max {
		return 0, fmt.Errorf("%w: part %s has an XML value or tag longer than %d bytes", ErrLimit, g.part, g.max)
	}
	return c, nil
}

func (g *xmlGuard) Read(p []byte) (int, error) {
	for i := range p {
		c, err := g.ReadByte()
		if err != nil {
			return i, err
		}
		p[i] = c
	}
	return len(p), nil
}

// xmlReader tokenizes a part with bounded tokens and nesting.
type xmlReader struct {
	dec   *xml.Decoder
	depth int
	part  string
}

func newXMLReader(r io.Reader, maxToken int, part string) *xmlReader {
	g := &xmlGuard{r: bufio.NewReaderSize(r, 64<<10), max: maxToken, part: part}
	d := xml.NewDecoder(g)
	return &xmlReader{dec: d, part: part}
}

// next returns the next start, end or text token (others are skipped).
// Names are local names (prefixes dropped, except in attributes' Space).
// The token's data is only valid until the next call.
func (x *xmlReader) next() (xml.Token, error) {
	for {
		t, err := x.dec.RawToken()
		if err != nil {
			if err == io.EOF {
				return nil, io.EOF
			}
			var se *xml.SyntaxError
			if errors.As(err, &se) {
				return nil, fmt.Errorf("%w: part %s is not valid XML: %v", ErrFormat, x.part, se.Msg)
			}
			if strings.HasPrefix(err.Error(), "xml: ") {
				// encoding/xml's own refusals, e.g. an encoding other than UTF-8.
				return nil, fmt.Errorf("%w: part %s: %v", ErrFormat, x.part, err)
			}
			return nil, err
		}
		switch t := t.(type) {
		case xml.StartElement:
			if x.depth++; x.depth > maxXMLDepth {
				return nil, fmt.Errorf("%w: part %s nests elements more than %d levels deep", ErrLimit, x.part, maxXMLDepth)
			}
			return t, nil
		case xml.EndElement:
			x.depth--
			return t, nil
		case xml.CharData:
			return t, nil
		}
	}
}

// text collects the character data up to the end of the element just
// started (nested elements' text included), at most max bytes.
func (x *xmlReader) text(max int) (string, error) {
	var b []byte
	depth := 1
	for depth > 0 {
		t, err := x.next()
		if err != nil {
			return "", eofIsFormat(err, x.part)
		}
		switch t := t.(type) {
		case xml.StartElement:
			depth++
		case xml.EndElement:
			depth--
		case xml.CharData:
			if len(b)+len(t) > max {
				return "", fmt.Errorf("%w: a value in part %s is longer than %d bytes", ErrLimit, x.part, max)
			}
			b = append(b, t...)
		}
	}
	return string(b), nil
}

// skip consumes the rest of the element just started.
func (x *xmlReader) skip() error {
	depth := 1
	for depth > 0 {
		t, err := x.next()
		if err != nil {
			return eofIsFormat(err, x.part)
		}
		switch t.(type) {
		case xml.StartElement:
			depth++
		case xml.EndElement:
			depth--
		}
	}
	return nil
}

func eofIsFormat(err error, part string) error {
	if err == io.EOF {
		return fmt.Errorf("%w: part %s ends inside an element", ErrFormat, part)
	}
	return err
}

func attr(se xml.StartElement, local string) string {
	for _, a := range se.Attr {
		if a.Name.Local == local && a.Name.Space == "" {
			return a.Value
		}
	}
	return ""
}

// nsAttr finds a prefixed attribute such as r:id.
func nsAttr(se xml.StartElement, local string) string {
	for _, a := range se.Attr {
		if a.Name.Local == local && a.Name.Space != "" {
			return a.Value
		}
	}
	return ""
}

// readXML reads a whole small part with fn called for every start element.
func (b *xlsxBook) readXML(name string, fn func(x *xmlReader, se xml.StartElement) error) error {
	f := b.part(name)
	if f == nil {
		return errPartMissing
	}
	r, err := b.open(f, maxXLSXPart)
	if err != nil {
		return b.partErr(name, err)
	}
	x := newXMLReader(r, maxXLSXPart, name)
	for {
		t, err := x.next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return b.partErr(name, err)
		}
		if se, ok := t.(xml.StartElement); ok {
			if err := fn(x, se); err != nil {
				return b.partErr(name, err)
			}
		}
	}
}

var errPartMissing = errors.New("part missing")

func (b *xlsxBook) partErr(name string, err error) error {
	if errors.Is(err, errSampleEnd) {
		return fmt.Errorf("%w: the preview sample does not include all of the workbook's %s; send the whole file", ErrFormat, name)
	}
	return err
}

type rel struct {
	id, typ, target string
}

// readRels reads the relationships of a part ("" for the package's own,
// relsName given). Targets are resolved to part names.
func (b *xlsxBook) readRels(relsName, base string) ([]rel, error) {
	var out []rel
	err := b.readXML(relsName, func(x *xmlReader, se xml.StartElement) error {
		if se.Name.Local != "Relationship" || strings.EqualFold(attr(se, "TargetMode"), "External") {
			return nil
		}
		if len(out) >= maxZipEntries {
			return fmt.Errorf("%w: part %s has more than %d relationships", ErrLimit, relsName, maxZipEntries)
		}
		t, ok := resolvePart(base, attr(se, "Target"))
		if ok {
			out = append(out, rel{id: attr(se, "Id"), typ: attr(se, "Type"), target: t})
		}
		return nil
	})
	if errors.Is(err, errPartMissing) {
		return nil, nil
	}
	return out, err
}

// resolvePart resolves a relationship target against the directory of the
// part that owns it ("" for the package root).
func resolvePart(base, target string) (string, bool) {
	if target == "" {
		return "", false
	}
	var p string
	if strings.HasPrefix(target, "/") {
		p = path.Clean(target[1:])
	} else {
		p = path.Clean(path.Join(path.Dir(base), target))
	}
	if p == "." || strings.HasPrefix(p, "../") || p == ".." {
		return "", false
	}
	return p, true
}

func relsOf(part string) string {
	return path.Join(path.Dir(part), "_rels", path.Base(part)+".rels")
}

// readWorkbook reads the sheet list and date system, then the styles and
// shared strings the workbook's relationships name.
func (b *xlsxBook) readWorkbook(wbPart string) error {
	type sheetDecl struct{ name, rid string }
	var decls []sheetDecl
	err := b.readXML(wbPart, func(x *xmlReader, se xml.StartElement) error {
		switch se.Name.Local {
		case "workbookPr":
			v := attr(se, "date1904")
			b.date1904 = v == "1" || strings.EqualFold(v, "true")
		case "sheet":
			if len(decls) >= maxZipEntries {
				return fmt.Errorf("%w: the workbook lists more than %d sheets", ErrLimit, maxZipEntries)
			}
			decls = append(decls, sheetDecl{name: attr(se, "name"), rid: nsAttr(se, "id")})
		}
		return nil
	})
	if errors.Is(err, errPartMissing) {
		return fmt.Errorf("%w: the file is a zip archive but not an .xlsx workbook (no %s)", ErrFormat, wbPart)
	}
	if err != nil {
		return err
	}
	rels, err := b.readRels(relsOf(wbPart), wbPart)
	if err != nil {
		return err
	}
	byID := map[string]rel{}
	var stylesPart, sstPart string
	for _, r := range rels {
		byID[r.id] = r
		switch {
		case strings.HasSuffix(r.typ, "/styles"):
			stylesPart = r.target
		case strings.HasSuffix(r.typ, "/sharedStrings"):
			sstPart = r.target
		}
	}
	for _, d := range decls {
		r, ok := byID[d.rid]
		if !ok || !strings.HasSuffix(r.typ, "/worksheet") {
			continue // chart sheets, dialog sheets, broken references
		}
		b.sheets = append(b.sheets, sheetRef{name: d.name, part: r.target})
	}
	if len(b.sheets) == 0 {
		return fmt.Errorf("%w: the workbook has no worksheets", ErrFormat)
	}
	if stylesPart != "" {
		if err := b.readStyles(stylesPart); err != nil && !errors.Is(err, errPartMissing) {
			return err
		}
	}
	if sstPart != "" {
		if err := b.readSharedStrings(sstPart); err != nil && !errors.Is(err, errPartMissing) {
			return err
		}
	}
	return nil
}

// readStyles maps every cell format (cellXfs) to how its numbers read.
func (b *xlsxBook) readStyles(name string) error {
	custom := map[int]string{}
	inXfs := false
	return b.readXML(name, func(x *xmlReader, se xml.StartElement) error {
		switch se.Name.Local {
		case "numFmt":
			if len(custom) >= maxCellStyles {
				return fmt.Errorf("%w: the workbook has more than %d number formats", ErrLimit, maxCellStyles)
			}
			if id, err := strconv.Atoi(attr(se, "numFmtId")); err == nil {
				custom[id] = attr(se, "formatCode")
			}
		case "cellXfs":
			inXfs = true
			// The xf elements follow; the end of cellXfs is noticed by the
			// next section starting.
		case "cellStyleXfs", "cellStyles", "dxfs", "tableStyles", "colors", "extLst":
			inXfs = false
		case "xf":
			if !inXfs {
				return nil
			}
			if len(b.styles) >= maxCellStyles {
				return fmt.Errorf("%w: the workbook has more than %d cell formats", ErrLimit, maxCellStyles)
			}
			id, _ := strconv.Atoi(attr(se, "numFmtId"))
			k := builtinFormat(id)
			if code, ok := custom[id]; ok {
				k = classifyFormat(code)
			}
			b.styles = append(b.styles, k)
		}
		return nil
	})
}

// sharedStrings holds the shared strings table compactly: one text arena
// and the end offset of each string.
type sharedStrings struct {
	text      []byte
	ends      []uint32
	truncated bool // a preview sample: strings past ends are unknown
}

func (s *sharedStrings) get(i int) (string, bool) {
	if i < 0 || i >= len(s.ends) {
		return "", false
	}
	start := uint32(0)
	if i > 0 {
		start = s.ends[i-1]
	}
	return string(s.text[start:s.ends[i]]), true
}

func (b *xlsxBook) readSharedStrings(name string) error {
	f := b.part(name)
	if f == nil {
		return errPartMissing
	}
	maxText := maxSharedStringsText
	if b.sample {
		maxText = maxSampleSharedText
	}
	r, err := b.open(f, 0)
	if err != nil {
		if b.sample && errors.Is(err, errSampleEnd) {
			b.sst.truncated = true
			return nil
		}
		return err
	}
	x := newXMLReader(r, b.lim.MaxFieldBytes+64<<10, name)
	s := &b.sst
	var cur []byte
	inSI, inT, rph := false, 0, 0
	for {
		t, err := x.next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			if b.sample && errors.Is(err, errSampleEnd) {
				s.truncated = true
				return nil
			}
			return err
		}
		switch t := t.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "si":
				inSI, cur = true, cur[:0]
			case "rPh":
				rph++
			case "t":
				inT++
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "si":
				if !inSI {
					continue
				}
				inSI = false
				text := decodeOOXMLEscapes(cur)
				if len(s.ends) >= maxSharedStrings || len(s.text)+len(text) > maxText {
					if b.sample {
						s.truncated = true
						return nil
					}
					return fmt.Errorf("%w: the shared strings table is larger than %d strings or %d bytes", ErrLimit, maxSharedStrings, maxText)
				}
				s.text = append(s.text, text...)
				s.ends = append(s.ends, uint32(len(s.text)))
			case "rPh":
				rph--
			case "t":
				inT--
			}
		case xml.CharData:
			if inSI && inT > 0 && rph == 0 {
				if len(cur)+len(t) > b.lim.MaxFieldBytes {
					return fmt.Errorf("%w: a shared string is longer than %d bytes", ErrLimit, b.lim.MaxFieldBytes)
				}
				cur = append(cur, t...)
			}
		}
	}
}

// decodeOOXMLEscapes decodes the _xHHHH_ escapes Office writes for
// characters XML cannot hold (e.g. _x000D_ for a carriage return).
func decodeOOXMLEscapes(b []byte) []byte {
	if !bytes.Contains(b, []byte("_x")) {
		return b
	}
	out := make([]byte, 0, len(b))
	for i := 0; i < len(b); i++ {
		if b[i] == '_' && i+6 < len(b) && b[i+1] == 'x' && b[i+6] == '_' {
			if v, err := strconv.ParseUint(string(b[i+2:i+6]), 16, 16); err == nil {
				out = append(out, string(rune(v))...)
				i += 6
				continue
			}
		}
		out = append(out, b[i])
	}
	return out
}

// sheetByName returns the named worksheet, or the first one for "".
func (b *xlsxBook) sheetByName(name string) (sheetRef, error) {
	if name == "" {
		return b.sheets[0], nil
	}
	for _, s := range b.sheets {
		if s.name == name {
			return s, nil
		}
	}
	return sheetRef{}, fmt.Errorf("%w: the workbook has no worksheet named %q", ErrFormat, name)
}

func (b *xlsxBook) sheetNames() []string {
	out := make([]string, len(b.sheets))
	for i, s := range b.sheets {
		out[i] = s.name
	}
	return out
}
