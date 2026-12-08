import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { ApiError, registerCsrfRefresher, setCsrfToken } from './api'
import {
  acceptFor,
  canLoad,
  createLoadBody,
  createLoadPath,
  CSV_SAMPLE_BYTES,
  dataPath,
  describeLoadError,
  formatOfName,
  hasFeature,
  loadsVariant,
  messageWithoutColumn,
  shreddingSummary,
  shreddingText,
  withoutV3Sources,
  loadBody,
  loadCapabilities,
  LoadFileError,
  parquetFooter,
  previewPath,
  rowErrorsOf,
  sampleOf,
  uploadCreateLoad,
  uploadLoad,
  type LoadPlan,
} from './load'

/** A fake Parquet file: "PAR1", a body, the footer, its length (LE) and "PAR1". */
function parquet(footer: Uint8Array<ArrayBuffer>, body = 100): Blob {
  const len = new Uint8Array(4)
  new DataView(len.buffer).setUint32(0, footer.length, true)
  return new Blob([new TextEncoder().encode('PAR1'), new Uint8Array(body), footer, len, new TextEncoder().encode('PAR1')])
}

const text = async (b: Blob) => new TextDecoder().decode(new Uint8Array(await b.arrayBuffer()))

describe('Parquet footer sample', () => {
  it('slices the footer plus its length and magic', async () => {
    const footer = new TextEncoder().encode('FOOTER-BYTES')
    const file = parquet(footer, 5000)
    const s = await parquetFooter(file)
    expect(s.size).toBe(footer.length + 8)
    expect(await text(s)).toBe('FOOTER-BYTES' + '\u000c\u0000\u0000\u0000' + 'PAR1')
  })

  it('refuses a file without PAR1 at the end', async () => {
    const bad = new Blob([new Uint8Array(64)])
    await expect(parquetFooter(bad)).rejects.toBeInstanceOf(LoadFileError)
    await expect(parquetFooter(bad)).rejects.toThrow(/PAR1/)
    await expect(parquetFooter(new Blob(['PAR1']))).rejects.toThrow(/PAR1/)
  })

  it('refuses a footer length that does not fit the file', async () => {
    const len = new Uint8Array(4)
    new DataView(len.buffer).setUint32(0, 1_000_000, true)
    const file = new Blob([new TextEncoder().encode('PAR1'), new Uint8Array(10), len, new TextEncoder().encode('PAR1')])
    await expect(parquetFooter(file)).rejects.toThrow(/damaged/)
  })

  it('takes the first 4 MiB of a CSV file', async () => {
    const big = new Blob([new Uint8Array(CSV_SAMPLE_BYTES + 10)])
    expect((await sampleOf(big, 'csv')).size).toBe(CSV_SAMPLE_BYTES)
    const small = new Blob(['a,b\n1,2\n'])
    expect(await text(await sampleOf(small, 'csv'))).toBe('a,b\n1,2\n')
  })
})

describe('capabilities', () => {
  it('is off when /auth/me does not report loading', () => {
    expect(loadCapabilities(null).enabled).toBe(false)
    expect(loadCapabilities({ features: {} }).enabled).toBe(false)
    expect(loadCapabilities({ features: { load: { enabled: false, maxBytes: 1, formats: ['csv'] } } }).enabled).toBe(false)
    expect(canLoad(loadCapabilities({}))).toBe(false)
  })

  it('reports the allowed formats', () => {
    const caps = loadCapabilities({ features: { load: { enabled: true, maxBytes: 512 << 20, formats: ['csv'] } } })
    expect(caps).toEqual({ enabled: true, maxBytes: 512 << 20, formats: ['csv'], features: [] })
    expect(canLoad(caps)).toBe(true)
    expect(canLoad(caps, 'csv')).toBe(true)
    expect(canLoad(caps, 'parquet')).toBe(false)
    expect(canLoad({ ...caps, formats: [] })).toBe(false)
  })

  it('reports the Phase 2 features; none from a Phase 1 server', () => {
    const p1 = loadCapabilities({ features: { load: { enabled: true, maxBytes: 1, formats: ['csv'] } } })
    expect(p1.features).toEqual([])
    expect(hasFeature(p1, 'skipBadRows')).toBe(false)
    const p2 = loadCapabilities({ features: { load: { enabled: true, maxBytes: 1, formats: ['csv', 'ndjson'], features: ['skipBadRows', 'replace', 7 as unknown as string] } } })
    expect(p2.features).toEqual(['skipBadRows', 'replace'])
    expect(hasFeature(p2, 'skipBadRows')).toBe(true)
    expect(hasFeature(p2, 'replace')).toBe(true)
    expect(hasFeature(p2, 'addColumns')).toBe(false)
    expect(canLoad(p2, 'ndjson')).toBe(true)
    // Loading off hides every feature.
    expect(hasFeature({ ...p2, enabled: false }, 'replace')).toBe(false)
  })

  it('knows when a load writes a variant column (shredding applies)', () => {
    const fields = [
      { name: 'id', type: 'long' },
      { name: 'doc', type: 'variant' },
      { name: 's', type: { type: 'struct' as const, fields: [] } },
    ]
    expect(loadsVariant(fields, [{ table: 'id', file: 'id' }, { table: 'doc', file: 'j' }])).toBe(true)
    expect(loadsVariant(fields, [{ table: 'id', file: 'id' }, { table: 'doc', file: '' }])).toBe(false)
    expect(loadsVariant(fields, [{ table: 'id', file: 'id' }])).toBe(false)
    expect(loadsVariant(fields, [{ table: 'id', file: 'id' }], [{ file: 'j', name: 'extra', type: 'variant' }])).toBe(true)
    expect(loadsVariant(fields, [], [{ file: 'j', name: 'extra', type: 'string' }])).toBe(false)
  })

  it('describes what shredding did', () => {
    expect(shreddingText({ column: 'doc', files: 2, totalFiles: 2, shreddedFiles: 0 })).toMatch(/^not shredded: in each data file checked, its values mix kinds.*option off\.$/)
    expect(shreddingText({ column: 'doc', files: 2, totalFiles: 2, shreddedFiles: 2, fields: ['a', 'b'] })).toBe('a, b stored as typed columns.')
    // The file count leads, so it applies to the whole sentence.
    expect(shreddingText({ column: 'doc', files: 3, totalFiles: 80, shreddedFiles: 2, fields: ['a'], moreFields: 1, whole: ['array'] })).toBe(
      'in 2 of 3 data files, a and 1 more field stored as typed columns; arrays stored as typed lists. The others are not shredded. Of 80 data files, the first 3 were checked.',
    )
    expect(shreddingText({ column: 'doc', files: 1, totalFiles: 1, shreddedFiles: 1, whole: ['string', 'decimal(9,2)'] })).toBe('values stored as typed string; values stored as typed decimal(9,2).')
    expect(shreddingText({ column: 'doc', files: 2, totalFiles: 3, shreddedFiles: 0, unchecked: 1 })).toMatch(/option off\. 1 file could not be checked\.$/)
    expect(shreddingText({ column: 'doc', files: 0, totalFiles: 3, shreddedFiles: 0, unchecked: 3 })).toBe('unknown: the data files could not be checked.')
    // For the toast: the state, and how many files it is judged on.
    expect(shreddingSummary({ column: 'doc', files: 64, totalFiles: 200, shreddedFiles: 64 })).toBe('doc shredded (64 of 200 files checked)')
    expect(shreddingSummary({ column: 'doc', files: 3, totalFiles: 3, shreddedFiles: 1 })).toBe('doc partly shredded')
    expect(shreddingSummary({ column: 'doc', files: 3, totalFiles: 3, shreddedFiles: 0 })).toBe('doc not shredded')
    expect(shreddingSummary({ column: 'doc', files: 0, totalFiles: 3, shreddedFiles: 0, unchecked: 3 })).toBe('doc shredding not checked (0 of 3 files checked)')
  })

  it('prints a column once, and leaves out only inference warnings of variant and geometry sources', () => {
    expect(messageWithoutColumn({ column: 'a', message: 'column `a`: no values' })).toBe('no values')
    expect(messageWithoutColumn({ column: 'a', message: 'column `a` (from `b`): text is read as JSON' })).toBe('text is read as JSON')
    expect(messageWithoutColumn({ column: 'a', message: 'column `ab`: x' })).toBe('column `ab`: x')
    expect(messageWithoutColumn({ message: 'column `a`: x' })).toBe('column `a`: x')
    const ws = [
      { column: 'doc', message: 'm', inference: true },
      { column: 'doc.x', message: 'm', inference: true },
      { column: 'doc', message: 'error cells' },
      { column: 'docs', message: 'm', inference: true },
      { message: 'm' },
    ]
    expect(withoutV3Sources(ws, ['doc'])).toEqual([{ column: 'doc', message: 'error cells' }, { column: 'docs', message: 'm', inference: true }, { message: 'm' }])
    expect(withoutV3Sources(null, ['doc'])).toEqual([])
  })

  it('guesses the format from the file name', () => {
    expect(formatOfName('a.CSV')).toBe('csv')
    expect(formatOfName('a.csv.gz')).toBe('csv')
    expect(formatOfName('a.tsv')).toBe('csv')
    expect(formatOfName('a.parquet')).toBe('parquet')
    expect(formatOfName('a.xlsx')).toBe('xlsx')
    expect(formatOfName('a.docx')).toBeNull()
  })

  it('detects NDJSON: .ndjson, .jsonl and .json, gzipped too', () => {
    expect(formatOfName('events.ndjson')).toBe('ndjson')
    expect(formatOfName('events.JSONL')).toBe('ndjson')
    expect(formatOfName('events.json')).toBe('ndjson')
    expect(formatOfName('events.ndjson.gz')).toBe('ndjson')
    expect(formatOfName('events.jsonl.gz')).toBe('ndjson')
    expect(formatOfName('events.json.gz')).toBe('ndjson')
    expect(formatOfName('events.jsonx')).toBeNull()
  })

  it('accepts NDJSON files only when the server allows them', () => {
    const base = { enabled: true, maxBytes: 1, features: [] }
    expect(acceptFor({ ...base, formats: ['csv', 'parquet'] })).not.toMatch(/ndjson/)
    const a = acceptFor({ ...base, formats: ['ndjson'] }).split(',')
    expect(a).toEqual(expect.arrayContaining(['.ndjson', '.jsonl', '.json', '.gz']))
    expect(a).not.toContain('.csv')
  })

  it('samples the first 4 MiB of an NDJSON file', async () => {
    const big = new Blob([new Uint8Array(CSV_SAMPLE_BYTES + 10)])
    expect((await sampleOf(big, 'ndjson')).size).toBe(CSV_SAMPLE_BYTES)
  })
})

const plan: LoadPlan = { format: 'csv', csv: {}, schemaId: 0, mapping: [{ table: 'id', file: 'id' }], loadId: 'L1', fileSize: 8 }

describe('multipart body', () => {
  it('sends the plan before the file', () => {
    const fd = loadBody(plan, new File(['a,b\n1,2\n'], 'x.csv'))
    const names = [...fd.keys()]
    expect(names).toEqual(['plan', 'file'])
    expect(JSON.parse(fd.get('plan') as string)).toEqual(plan)
    expect((fd.get('file') as File).name).toBe('x.csv')
  })

  it('uses the catalog routes', () => {
    expect(previewPath('local', 'wh', ['a', 'b'])).toBe('/api/c/local/wh/wh/ns/a%1Fb/load/preview')
    expect(dataPath('local', 'wh', ['a'], 't 1')).toBe('/api/c/local/wh/wh/ns/a/t/t%201/data')
    expect(createLoadPath('local', 'wh', ['a', 'b'])).toBe('/api/c/local/wh/wh/ns/a%1Fb/load/create')
  })

  it('sends create, then plan, then file for a create-and-load', () => {
    const create = { name: 'orders', schema: { type: 'struct', 'schema-id': 0, fields: [] } }
    const fd = createLoadBody(create, plan, new File(['{}\n'], 'x.ndjson'))
    expect([...fd.keys()]).toEqual(['create', 'plan', 'file'])
    expect(JSON.parse(fd.get('create') as string)).toEqual(create)
    expect(JSON.parse(fd.get('plan') as string)).toEqual(plan)
    expect((fd.get('file') as File).name).toBe('x.ndjson')
  })

  it('carries the Phase 2 plan fields as given', () => {
    const p2: LoadPlan = {
      ...plan,
      mode: 'replace',
      confirmTable: 'orders',
      skipBadRows: true,
      maxSkippedRows: 50,
      addColumns: [{ file: 'tags', name: 'tags', type: { type: 'list', 'element-id': 0, element: 'string', 'element-required': false } }],
    }
    expect(JSON.parse(loadBody(p2, new Blob(['x'])).get('plan') as string)).toEqual(p2)
  })
})

// ---------------------------------------------------------------- XHR upload

type Listener = ((e: ProgressEvent) => void) | null

class FakeXHR {
  static instances: FakeXHR[] = []
  static respond: (x: FakeXHR) => void = () => {}
  method = ''
  url = ''
  headers: Record<string, string> = {}
  body: FormData | null = null
  status = 0
  statusText = ''
  responseText = ''
  responseHeaders = ''
  upload: { onprogress: Listener; onload: Listener } = { onprogress: null, onload: null }
  onload: Listener = null
  onerror: Listener = null
  onabort: Listener = null
  aborted = false
  constructor() {
    FakeXHR.instances.push(this)
  }
  open(m: string, u: string) {
    this.method = m
    this.url = u
  }
  setRequestHeader(k: string, v: string) {
    this.headers[k] = v
  }
  getAllResponseHeaders() {
    return this.responseHeaders
  }
  send(body: FormData) {
    this.body = body
    queueMicrotask(() => FakeXHR.respond(this))
  }
  abort() {
    this.aborted = true
    this.onabort?.(new ProgressEvent('abort'))
  }
  progress(loaded: number, total: number) {
    this.upload.onprogress?.(new ProgressEvent('progress', { loaded, total, lengthComputable: true }))
  }
  finish(status: number, body: unknown, headers = '') {
    this.upload.onload?.(new ProgressEvent('load'))
    this.status = status
    this.responseText = typeof body === 'string' ? body : JSON.stringify(body)
    this.responseHeaders = headers
    this.onload?.(new ProgressEvent('load'))
  }
}

describe('uploadLoad', () => {
  beforeEach(() => {
    FakeXHR.instances = []
    vi.stubGlobal('XMLHttpRequest', FakeXHR)
    setCsrfToken('tok')
  })
  afterEach(() => {
    vi.unstubAllGlobals()
    registerCsrfRefresher(null)
    setCsrfToken('')
  })

  const file = new File(['a,b\n1,2\n'], 'x.csv')

  it('streams plan then file with the CSRF header and reports progress', async () => {
    const progress: [number, number][] = []
    let sent = false
    FakeXHR.respond = (x) => {
      x.progress(4, 8)
      x.progress(8, 8)
      x.finish(200, '{"snapshotId":1234567890123456789,"rows":1,"dataFiles":1,"bytesRead":8,"bytesWritten":400,"warnings":[]}')
    }
    const h = uploadLoad('local', 'wh', ['ns'], 't', plan, file, { onProgress: (a, b) => progress.push([a, b]), onSent: () => (sent = true) })
    const r = await h.promise
    const x = FakeXHR.instances[0]
    expect(x.method).toBe('POST')
    expect(x.url).toBe('/api/c/local/wh/wh/ns/ns/t/t/data')
    expect(x.headers['X-CSRF-Token']).toBe('tok')
    expect([...x.body!.keys()]).toEqual(['plan', 'file'])
    expect(progress).toEqual([
      [4, 8],
      [8, 8],
    ])
    expect(sent).toBe(true)
    expect(r.rows).toBe(1)
    // A snapshot id beyond 2^53 is kept exact.
    expect(String(r.snapshotId)).toBe('1234567890123456789')
  })

  it('parses 422 row errors', async () => {
    FakeXHR.respond = (x) =>
      x.finish(422, {
        error: {
          message: '2 row error(s)',
          type: 'LoadRejected',
          code: 422,
          details: { errors: [{ line: 3, row: 2, column: 'amount', message: 'not a number: "x"' }, { line: 7, message: 'wrong number of fields' }] },
        },
      })
    const err = await uploadLoad('local', 'wh', ['ns'], 't', plan, file).promise.catch((e) => e)
    expect(err).toBeInstanceOf(ApiError)
    expect(err.status).toBe(422)
    expect(rowErrorsOf(err)).toEqual([
      { line: 3, row: 2, column: 'amount', message: 'not a number: "x"' },
      { line: 7, row: undefined, column: undefined, message: 'wrong number of fields' },
    ])
    const f = describeLoadError(err)
    expect(f.title).toBe('Rows were rejected')
    expect(f.rowErrors).toHaveLength(2)
  })

  it('parses 422 mapping problems', async () => {
    FakeXHR.respond = (x) =>
      x.finish(422, {
        error: { message: 'the mapping cannot be loaded', type: 'LoadRejected', code: 422, details: { problems: [{ column: 'id', message: 'required column has no file column', blocking: true }] } },
      })
    const err = await uploadLoad('local', 'wh', ['ns'], 't', plan, file).promise.catch((e) => e)
    expect(rowErrorsOf(err)).toEqual([{ line: undefined, row: undefined, column: 'id', message: 'required column has no file column' }])
    const f = describeLoadError(err)
    expect(f.title).toBe('The column mapping was rejected')
    expect(f.rowErrors).toHaveLength(1)
  })

  it('explains 429 LoadBusy and 413 TooLarge', async () => {
    FakeXHR.respond = (x) => x.finish(429, { error: { message: 'no free load slot', type: 'LoadBusy', code: 429 } })
    const busy = await uploadLoad('local', 'wh', ['ns'], 't', plan, file).promise.catch((e) => e)
    expect(busy.type).toBe('LoadBusy')
    expect(describeLoadError(busy).title).toBe('Too many loads')

    FakeXHR.respond = (x) => x.finish(413, { error: { message: 'upload over load.maxBytes', type: 'TooLarge', code: 413 } })
    const big = await uploadLoad('local', 'wh', ['ns'], 't', plan, file).promise.catch((e) => e)
    expect(big.status).toBe(413)
    const f = describeLoadError(big, 512 << 20)
    expect(f.title).toBe('File too large')
    expect(f.message).toMatch(/512 MiB/)
  })

  it('flags 409 SchemaChanged for a new preview', async () => {
    FakeXHR.respond = (x) => x.finish(409, { error: { message: 'schema 1 is not current', type: 'SchemaChanged', code: 409 } })
    const err = await uploadLoad('local', 'wh', ['ns'], 't', plan, file).promise.catch((e) => e)
    expect(describeLoadError(err).schemaChanged).toBe(true)
  })

  it('keeps the AIStor action of a 403', async () => {
    FakeXHR.respond = (x) => x.finish(403, { error: { message: 'Access Denied', type: 'AccessDenied', code: 403 } }, 'X-Aistor-Action: s3tables:PutTableData\r\n')
    const err = await uploadLoad('local', 'wh', ['ns'], 't', plan, file).promise.catch((e) => e)
    expect(err.action).toBe('s3tables:PutTableData')
    expect(describeLoadError(err).message).toMatch(/PutTableData/)
  })

  it('cancels with xhr.abort', async () => {
    FakeXHR.respond = () => {}
    const h = uploadLoad('local', 'wh', ['ns'], 't', plan, file)
    await Promise.resolve()
    h.abort()
    const err = await h.promise.catch((e) => e)
    expect(err.name).toBe('AbortError')
    expect(FakeXHR.instances[0].aborted).toBe(true)
    expect(describeLoadError(err).cancelled).toBe(true)
  })

  it('sends again once after a stale CSRF token is refreshed', async () => {
    registerCsrfRefresher(async () => {
      setCsrfToken('fresh')
      return true
    })
    let n = 0
    FakeXHR.respond = (x) => {
      if (n++ === 0) x.finish(403, { error: { message: 'missing or invalid CSRF token', type: 'CSRFRejected', code: 403 } })
      else x.finish(200, { snapshotId: 1, rows: 2, dataFiles: 1, bytesRead: 8, bytesWritten: 10, warnings: null })
    }
    const r = await uploadLoad('local', 'wh', ['ns'], 't', plan, file).promise
    expect(r.rows).toBe(2)
    expect(FakeXHR.instances.map((x) => x.headers['X-CSRF-Token'])).toEqual(['tok', 'fresh'])
    expect([...FakeXHR.instances[1].body!.keys()]).toEqual(['plan', 'file'])
  })

  it('creates and loads through /load/create with create, plan and file', async () => {
    FakeXHR.respond = (x) => x.finish(200, { snapshotId: 9, rows: 1, dataFiles: 1, bytesRead: 8, bytesWritten: 400, warnings: null, created: true })
    const r = await uploadCreateLoad('local', 'wh', ['ns'], { name: 'orders' }, plan, file).promise
    const x = FakeXHR.instances[0]
    expect(x.url).toBe('/api/c/local/wh/wh/ns/ns/load/create')
    expect(x.headers['X-CSRF-Token']).toBe('tok')
    expect([...x.body!.keys()]).toEqual(['create', 'plan', 'file'])
    expect(JSON.parse(x.body!.get('create') as string)).toEqual({ name: 'orders' })
    expect(r.created).toBe(true)
  })

  it('reports a dropped connection', async () => {
    FakeXHR.respond = (x) => x.onerror?.(new ProgressEvent('error'))
    const err = await uploadLoad('local', 'wh', ['ns'], 't', plan, file).promise.catch((e) => e)
    expect(err.type).toBe('NetworkError')
  })
})

describe('previewLoad', () => {
  afterEach(() => vi.unstubAllGlobals())

  it('posts options then the sample as multipart with the CSRF header', async () => {
    setCsrfToken('tok')
    const fetchMock = vi.fn<typeof fetch>(async () => new Response(JSON.stringify({ schema: { type: 'struct', 'schema-id': 0, fields: [] }, columns: [], rows: [], rowCount: -1, warnings: [] }), { status: 200 }))
    vi.stubGlobal('fetch', fetchMock)
    const { previewLoad } = await import('./load')
    await previewLoad('local', 'wh', ['ns'], { format: 'csv', csv: { delimiter: ';' }, fileSize: 10 }, new Blob(['a;b\n']))
    const [url, init] = fetchMock.mock.calls[0]
    expect(url).toBe('/api/c/local/wh/wh/ns/ns/load/preview')
    const headers = init!.headers as Record<string, string>
    expect(headers['X-CSRF-Token']).toBe('tok')
    expect(headers['Content-Type']).toBeUndefined()
    const fd = init!.body as FormData
    expect([...fd.keys()]).toEqual(['options', 'sample'])
    expect(JSON.parse(fd.get('options') as string)).toEqual({ format: 'csv', csv: { delimiter: ';' }, fileSize: 10 })
    setCsrfToken('')
  })
})
