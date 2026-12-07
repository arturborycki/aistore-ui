/**
 * Loading a CSV or Parquet file into a table (docs/DATA_LOADING.md, Phase 1).
 *
 * Types mirror the HTTP contract in backend/internal/load/api.go and
 * backend/internal/load/source/api.go; the JSON tags there are authoritative.
 *
 * - preview: a small multipart request (options JSON + a sample of the file):
 *   the first 4 MiB of a CSV file, or only the footer of a Parquet file.
 * - upload: one streaming multipart request, `plan` first, then `file`, sent
 *   with XMLHttpRequest because fetch has no upload progress events.
 */
import { api, ApiError, apiErrorFrom, recoverWrite, writeHeaders } from './api'
import { parseJSON, type Int64 } from './json'
import { encodeNamespace, type Namespace } from './namespace'
import type { Schema } from './iceberg'
import type { Me } from './session'

export type LoadFormat = 'csv' | 'parquet'

/** source.CSVOptions. Empty / absent values mean the server's defaults. */
export interface CsvOptions {
  delimiter?: string
  quote?: string
  escape?: string
  header?: boolean
  nullMarkers?: string[]
  trimSpace?: boolean
  /** Go layout; empty = ISO 8601 */
  dateFormat?: string
  /** Go layout; empty = ISO 8601 */
  timestampFormat?: string
}

/** load.Capabilities, reported by /auth/me as features.load. */
export interface LoadCapabilities {
  enabled: boolean
  maxBytes: number
  formats: string[]
}

/** source.Warning: a non-fatal note, or (in problems) a check of the mapping. */
export interface LoadWarning {
  column?: string
  message: string
  /** a problem that prevents the load */
  blocking?: boolean
}

/** source.ColumnMapping: one top-level table column and its file column ("" = null). */
export interface ColumnMapping {
  table: string
  file: string
}

/** source.RowError. Line is 1-based in the file counting the header; Row among data rows. */
export interface RowError {
  line?: number
  row?: number
  column?: string
  message: string
}

/** load.PreviewOptions. */
export interface PreviewOptions {
  format: LoadFormat
  csv: CsvOptions
  fileSize: number
  /** previews an append to this table of the namespace */
  table?: string
  /** for a new table; ignored with `table` */
  formatVersion?: number
}

/** load.PreviewResponse. */
export interface PreviewResponse {
  /** the inferred file schema (field ids 1..n, all optional) */
  schema: Schema
  columns: string[]
  rows: (string | null)[][]
  /** -1 when unknown (CSV) */
  rowCount: number
  warnings: LoadWarning[] | null
  // For appends:
  tableSchema?: Schema
  schemaId?: number
  formatVersion?: number
  mapping?: ColumnMapping[]
  problems?: LoadWarning[] | null
}

/** load.Plan: the first part of a data request. */
export interface LoadPlan {
  format: LoadFormat
  csv: CsvOptions
  schemaId: number
  mapping: ColumnMapping[]
  loadId: string
  fileSize: number
  /** the preview's inferred file schema, so the server checks types before reading */
  fileSchema?: Schema
}

/** load.Result. */
export interface LoadResult {
  snapshotId: Int64 | number
  rows: number
  dataFiles: number
  bytesRead: number
  bytesWritten: number
  warnings: LoadWarning[] | null
  loadId?: string
  /** the load id had already been committed; nothing was loaded twice */
  replayed?: boolean
}

// ---------------------------------------------------------------- capabilities

export const LOAD_DISABLED: LoadCapabilities = { enabled: false, maxBytes: 0, formats: [] }

/** What the server allows. Absent (an older server) means loading is off. */
export function loadCapabilities(me: Pick<Me, 'features'> | null | undefined): LoadCapabilities {
  const l = me?.features?.load
  if (!l || l.enabled !== true) return LOAD_DISABLED
  return {
    enabled: true,
    maxBytes: typeof l.maxBytes === 'number' ? l.maxBytes : 0,
    formats: Array.isArray(l.formats) ? l.formats : ['csv', 'parquet'],
  }
}

/** Whether a format may be loaded (any format when `format` is omitted). */
export function canLoad(caps: LoadCapabilities, format?: LoadFormat): boolean {
  if (!caps.enabled) return false
  return format ? caps.formats.includes(format) : caps.formats.length > 0
}

/** The format a file name suggests; the user can change it, and the server checks the bytes. */
export function formatOfName(name: string): LoadFormat | null {
  const n = name.toLowerCase()
  if (/\.parquet$|\.parq$/.test(n)) return 'parquet'
  if (/\.(csv|tsv|txt)(\.gz)?$/.test(n)) return 'csv'
  return null
}

/** Accept attribute for a file input limited to the allowed formats. */
export function acceptFor(caps: LoadCapabilities): string {
  const out: string[] = []
  if (caps.formats.includes('csv')) out.push('.csv', '.tsv', '.txt', '.gz', 'text/csv')
  if (caps.formats.includes('parquet')) out.push('.parquet', '.parq')
  return out.join(',')
}

// ---------------------------------------------------------------- samples

/** The CSV sample: the first 4 MiB (the server drops a partial last line). */
export const CSV_SAMPLE_BYTES = 4 << 20
/** The server's cap on a Parquet footer sample. */
export const PARQUET_FOOTER_MAX = 16 << 20

const PAR1 = [0x50, 0x41, 0x52, 0x31]

/** A file the browser cannot send for loading, with a message for the user. */
export class LoadFileError extends Error {
  constructor(message: string) {
    super(message)
    this.name = 'LoadFileError'
  }
}

async function bytesOf(b: Blob): Promise<Uint8Array> {
  if (typeof b.arrayBuffer === 'function') return new Uint8Array(await b.arrayBuffer())
  return new Promise((resolve, reject) => {
    const r = new FileReader()
    r.onload = () => resolve(new Uint8Array(r.result as ArrayBuffer))
    r.onerror = () => reject(r.error)
    r.readAsArrayBuffer(b)
  })
}

/**
 * The footer of a Parquet file: reads the last 8 bytes (footer length, little
 * endian, then "PAR1") and returns the footer with those 8 bytes, so a large
 * file costs a few KB to preview.
 */
export async function parquetFooter(file: Blob): Promise<Blob> {
  const size = file.size
  const notParquet = 'This is not a Parquet file: it does not end with the "PAR1" marker.'
  if (size < 12) throw new LoadFileError(notParquet)
  const tail = await bytesOf(file.slice(size - 8))
  if (!PAR1.every((b, i) => tail[4 + i] === b)) throw new LoadFileError(notParquet)
  const len = (tail[0] | (tail[1] << 8) | (tail[2] << 16) | (tail[3] << 24)) >>> 0
  if (len === 0 || len + 8 + 4 > size) throw new LoadFileError('The Parquet footer is damaged: its length does not fit the file.')
  if (len + 8 > PARQUET_FOOTER_MAX) throw new LoadFileError(`The Parquet footer is larger than ${PARQUET_FOOTER_MAX >> 20} MiB, which the server does not accept.`)
  return file.slice(size - 8 - len)
}

/** The part of a file the preview needs. */
export async function sampleOf(file: Blob, format: LoadFormat): Promise<Blob> {
  return format === 'parquet' ? parquetFooter(file) : file.slice(0, CSV_SAMPLE_BYTES)
}

// ---------------------------------------------------------------- requests

const nsPath = (cluster: string, wh: string, ns: Namespace) => `/api/c/${encodeURIComponent(cluster)}/wh/${encodeURIComponent(wh)}/ns/${encodeNamespace(ns)}`
export const previewPath = (cluster: string, wh: string, ns: Namespace) => `${nsPath(cluster, wh, ns)}/load/preview`
export const dataPath = (cluster: string, wh: string, ns: Namespace, table: string) => `${nsPath(cluster, wh, ns)}/t/${encodeURIComponent(table)}/data`

/** Infers a file's schema from a sample; with options.table, also proposes a mapping. */
export async function previewLoad(cluster: string, wh: string, ns: Namespace, options: PreviewOptions, sample: Blob, signal?: AbortSignal): Promise<PreviewResponse> {
  const fd = new FormData()
  fd.append('options', JSON.stringify(options))
  fd.append('sample', sample, 'sample')
  return (await api.post<PreviewResponse>(previewPath(cluster, wh, ns), fd, { signal })).data
}

/** A new load id (recorded in the snapshot summary as aistor-ui.load-id). */
export function newLoadId(): string {
  return crypto.randomUUID()
}

/** The multipart body of a load: `plan` first (the server reads parts in order), then `file`. */
export function loadBody(plan: LoadPlan, file: Blob, fileName = 'data'): FormData {
  const fd = new FormData()
  fd.append('plan', JSON.stringify(plan))
  fd.append('file', file, file instanceof File ? file.name : fileName)
  return fd
}

export interface UploadCallbacks {
  /** bytes of the request body sent so far */
  onProgress?: (sent: number, total: number) => void
  /** every byte is sent; the server is writing metadata and committing */
  onSent?: () => void
}

export interface UploadHandle {
  promise: Promise<LoadResult>
  /** aborts the request; the promise rejects with an AbortError */
  abort: () => void
}

function headersOf(xhr: XMLHttpRequest): Headers {
  const h = new Headers()
  for (const line of xhr.getAllResponseHeaders().trim().split(/[\r\n]+/)) {
    const i = line.indexOf(':')
    if (i > 0) {
      try {
        h.append(line.slice(0, i).trim(), line.slice(i + 1).trim())
      } catch {
        /* a header the Headers class refuses */
      }
    }
  }
  return h
}

const abortError = () => new DOMException('The load was cancelled.', 'AbortError')

function send(path: string, body: FormData, cb: UploadCallbacks, onXhr: (x: XMLHttpRequest) => void): Promise<LoadResult> {
  return new Promise((resolve, reject) => {
    const xhr = new XMLHttpRequest()
    onXhr(xhr)
    xhr.open('POST', path)
    xhr.setRequestHeader('Accept', 'application/json')
    for (const [k, v] of Object.entries(writeHeaders())) xhr.setRequestHeader(k, v)
    xhr.upload.onprogress = (e) => cb.onProgress?.(e.loaded, e.lengthComputable ? e.total : 0)
    xhr.upload.onload = () => cb.onSent?.()
    xhr.onabort = () => reject(abortError())
    xhr.onerror = () => reject(new ApiError({ status: 0, type: 'NetworkError', message: 'The connection to the server was lost during the load. Nothing was committed.' }))
    xhr.onload = () => {
      const text = typeof xhr.responseText === 'string' ? xhr.responseText : ''
      if (xhr.status >= 200 && xhr.status < 300) {
        try {
          resolve(parseJSON<LoadResult>(text))
        } catch {
          reject(new ApiError({ status: xhr.status, type: 'BadResponse', message: 'The server answered the load with an unreadable response.' }))
        }
        return
      }
      reject(apiErrorFrom(xhr.status, xhr.statusText, text, headersOf(xhr)))
    }
    xhr.send(body)
  })
}

/**
 * Streams a file into a table. A stale CSRF token or a re-authentication
 * request is handled like any other write, and the upload is sent once more.
 */
export function uploadLoad(cluster: string, wh: string, ns: Namespace, table: string, plan: LoadPlan, file: Blob, cb: UploadCallbacks = {}): UploadHandle {
  const path = dataPath(cluster, wh, ns, table)
  let current: XMLHttpRequest | null = null
  let aborted = false
  const run = async (): Promise<LoadResult> => {
    for (let attempt = 0; ; attempt++) {
      if (aborted) throw abortError()
      try {
        return await send(path, loadBody(plan, file), cb, (x) => (current = x))
      } catch (e) {
        if (attempt === 0 && e instanceof ApiError && !aborted && (await recoverWrite(e, path))) continue
        throw e
      }
    }
  }
  return {
    promise: run(),
    abort: () => {
      aborted = true
      current?.abort()
    },
  }
}

// ---------------------------------------------------------------- errors

export const isAbort = (e: unknown) => e instanceof DOMException ? e.name === 'AbortError' : (e as Error | null)?.name === 'AbortError'

/** The row errors of a 422 LoadRejected (error.details.errors), or its mapping problems (error.details.problems). */
export function rowErrorsOf(err: unknown): RowError[] {
  if (!(err instanceof ApiError)) return []
  const e = err.body?.error as { details?: { errors?: unknown; problems?: unknown } } | undefined
  const list = Array.isArray(e?.details?.errors) ? e.details.errors : e?.details?.problems
  if (!Array.isArray(list)) return []
  return list
    .filter((x): x is Record<string, unknown> => !!x && typeof x === 'object' && typeof (x as { message?: unknown }).message === 'string')
    .map((x) => ({
      line: typeof x.line === 'number' ? x.line : undefined,
      row: typeof x.row === 'number' ? x.row : undefined,
      column: typeof x.column === 'string' && x.column ? x.column : undefined,
      message: x.message as string,
    }))
}

export interface LoadFailure {
  title: string
  message: string
  rowErrors: RowError[]
  /** the table moved on since the preview: preview again */
  schemaChanged: boolean
  /** cancelled by the user */
  cancelled: boolean
}

/** Explains a failed load for the user. */
export function describeLoadError(err: unknown, maxBytes?: number): LoadFailure {
  const base = { rowErrors: [] as RowError[], schemaChanged: false, cancelled: false }
  if (isAbort(err)) return { ...base, cancelled: true, title: 'Load cancelled', message: 'Nothing was committed.' }
  if (err instanceof LoadFileError) return { ...base, title: 'File not accepted', message: err.message }
  if (!(err instanceof ApiError)) return { ...base, title: 'Load failed', message: err instanceof Error ? err.message : String(err) }
  const msg = err.message
  switch (true) {
    case err.status === 422 && err.type === 'LoadRejected': {
      const rows = rowErrorsOf(err)
      const mapping = Array.isArray((err.body?.error as { details?: { problems?: unknown } } | undefined)?.details?.problems)
      if (mapping) return { ...base, rowErrors: rows, title: 'The column mapping was rejected', message: `${msg} Nothing was loaded; change the mapping and load again.` }
      return {
        ...base,
        rowErrors: rows,
        title: rows.length ? 'Rows were rejected' : 'Load rejected',
        message: rows.length ? `${msg} No rows were loaded; fix the file and load it again.` : msg,
      }
    }
    case err.status === 409 && err.type === 'SchemaChanged':
      return { ...base, schemaChanged: true, title: 'The table changed', message: 'The table schema changed since the preview. Check the mapping again, then load.' }
    case err.status === 413:
      return { ...base, title: 'File too large', message: `The file is larger than the server accepts${maxBytes ? ` (${(maxBytes / (1 << 20)).toFixed(0)} MiB)` : ''}. Load it with Spark, Trino or PyIceberg, or split it.` }
    case err.status === 429:
      return { ...base, title: 'Too many loads', message: `${msg ? `${msg}. ` : ''}Another load is running, or you reached the hourly limit. Try again later.` }
    case err.status === 404 && err.type === 'LoadDisabled':
      return { ...base, title: 'Loading is turned off', message: 'An administrator turned off loading data on this server.' }
    case err.isAccessDenied:
      return { ...base, title: "You don't have access", message: `${msg}${err.action ? ` (needs ${err.action})` : ''}` }
    default:
      return { ...base, title: 'Load failed', message: msg }
  }
}
