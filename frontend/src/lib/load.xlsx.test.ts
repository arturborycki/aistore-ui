import { describe, expect, it } from 'vitest'
import { acceptFor, formatLabel, formatOfName, LoadFileError, previewSampleOf, sampleOf, xlsxSample, type ByteRange, type LoadCapabilities } from './load'

/** A stored (uncompressed) zip archive; enough for the directory reader. */
function zip(parts: { name: string; size: number }[]): Uint8Array<ArrayBuffer> {
  const enc = new TextEncoder()
  const locals: Uint8Array[] = []
  const central: Uint8Array[] = []
  let off = 0
  for (const p of parts) {
    const name = enc.encode(p.name)
    const lh = new DataView(new ArrayBuffer(30))
    lh.setUint32(0, 0x04034b50, true)
    lh.setUint32(18, p.size, true)
    lh.setUint32(22, p.size, true)
    lh.setUint16(26, name.length, true)
    lh.setUint16(28, 4, true) // a local extra field the directory does not repeat
    const body = new Uint8Array(p.size).fill(0x61)
    locals.push(new Uint8Array(lh.buffer), name, new Uint8Array(4), body)
    const ch = new DataView(new ArrayBuffer(46))
    ch.setUint32(0, 0x02014b50, true)
    ch.setUint32(20, p.size, true)
    ch.setUint32(24, p.size, true)
    ch.setUint16(28, name.length, true)
    ch.setUint32(42, off, true)
    central.push(new Uint8Array(ch.buffer), name)
    off += 30 + name.length + 4 + p.size
  }
  const dirSize = central.reduce((n, c) => n + c.length, 0)
  const end = new DataView(new ArrayBuffer(22))
  end.setUint32(0, 0x06054b50, true)
  end.setUint16(8, parts.length, true)
  end.setUint16(10, parts.length, true)
  end.setUint32(12, dirSize, true)
  end.setUint32(16, off, true)
  const all = [...locals, ...central, new Uint8Array(end.buffer)]
  const out = new Uint8Array(all.reduce((n, a) => n + a.length, 0))
  let at = 0
  for (const a of all) {
    out.set(a, at)
    at += a.length
  }
  return out
}

const book = (sheet: number, strings: number, media = 0) =>
  zip([
    { name: '[Content_Types].xml', size: 300 },
    { name: '_rels/.rels', size: 200 },
    { name: 'xl/workbook.xml', size: 500 },
    { name: 'xl/_rels/workbook.xml.rels', size: 400 },
    { name: 'xl/worksheets/sheet1.xml', size: sheet },
    { name: 'xl/worksheets/sheet2.xml', size: sheet },
    ...(media ? [{ name: 'xl/media/image1.png', size: media }] : []),
    { name: 'xl/styles.xml', size: 1000 },
    { name: 'xl/sharedStrings.xml', size: strings },
  ])

const caps = (formats: string[]): LoadCapabilities => ({ enabled: true, maxBytes: 0, formats, features: [] })

describe('Excel files', () => {
  it('detects .xlsx and .xlsm (and .xls, which the preview refuses with a reason)', () => {
    expect(formatOfName('Orders 2026.xlsx')).toBe('xlsx')
    expect(formatOfName('MACROS.XLSM')).toBe('xlsx')
    expect(formatOfName('old.xls')).toBe('xlsx')
    expect(formatOfName('data.xlsx.csv')).toBe('csv')
    expect(formatLabel('xlsx')).toBe('Excel')
  })

  it('accepts Excel files only when the server allows them', () => {
    expect(acceptFor(caps(['csv'])).split(',')).not.toContain('.xlsx')
    expect(acceptFor(caps(['csv', 'xlsx'])).split(',')).toEqual(expect.arrayContaining(['.xlsx', '.xlsm', 'application/vnd.openxmlformats-officedocument.spreadsheetml.sheet']))
  })

  it('sends a small workbook whole', async () => {
    const f = new Blob([book(1000, 1000)])
    const s = await previewSampleOf(f, 'xlsx')
    expect(s.ranges).toBeUndefined()
    expect(s.sample.size).toBe(f.size)
    expect((await sampleOf(f, 'xlsx')).size).toBe(f.size)
  })

  it('refuses old .xls (or protected) workbooks and other files before sending them', async () => {
    const xls = new Blob([new Uint8Array([0xd0, 0xcf, 0x11, 0xe0, 0xa1, 0xb1, 0x1a, 0xe1, ...new Array(600).fill(0)])])
    await expect(xlsxSample(xls)).rejects.toThrow(/old \.xls workbook/)
    await expect(xlsxSample(new Blob(['id,name\n1,a\n']))).rejects.toBeInstanceOf(LoadFileError)
  })

  it('sends a large workbook as ranges: head, directory, small parts, and the start of the strings and sheets', async () => {
    const data = book(400_000, 300_000, 500_000)
    const f = new Blob([data])
    const budget = 256 << 10
    const s = await xlsxSample(f, budget)
    const ranges = s.ranges as ByteRange[]
    expect(ranges.length).toBeGreaterThan(2)
    const total = ranges.reduce((n, r) => n + r.length, 0)
    expect(total).toBe(s.sample.size)
    expect(total).toBeLessThanOrEqual(budget)
    // Ascending and not overlapping; the first bytes and the end are there.
    for (let i = 1; i < ranges.length; i++) expect(ranges[i].offset).toBeGreaterThan(ranges[i - 1].offset + ranges[i - 1].length - 1)
    expect(ranges[0].offset).toBe(0)
    const last = ranges[ranges.length - 1]
    expect(last.offset + last.length).toBe(data.length)
    // Every byte of the sample is the file's byte at its offset.
    const sample = new Uint8Array(await s.sample.arrayBuffer())
    let at = 0
    for (const r of ranges) {
      expect(sample.subarray(at, at + r.length)).toEqual(data.subarray(r.offset, r.offset + r.length))
      at += r.length
    }
    // The workbook part is whole; the media part is not included.
    const covered = (from: number, to: number) => ranges.some((r) => r.offset <= from && r.offset + r.length >= to)
    const text = new TextDecoder().decode(data)
    const wb = text.indexOf('xl/workbook.xml')
    expect(covered(wb - 30, wb + 'xl/workbook.xml'.length + 4 + 500)).toBe(true)
    const media = text.indexOf('xl/media/image1.png')
    expect(covered(media + 100, media + 200_000)).toBe(false)
    // Both sheets get a start.
    for (const n of ['xl/worksheets/sheet1.xml', 'xl/worksheets/sheet2.xml']) {
      const p = text.indexOf(n)
      expect(covered(p - 30, p + n.length + 4 + 1000)).toBe(true)
    }
  })
})
