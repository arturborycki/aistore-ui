/**
 * Loading a CSV, Parquet, NDJSON or Excel file into a table
 * (docs/DATA_LOADING.md, Phases 1 to 3).
 *
 * Types mirror the HTTP contract in backend/internal/load/api.go and
 * backend/internal/load/source/api.go; the JSON tags there are authoritative.
 *
 * - preview: a small multipart request (options JSON + a sample of the file):
 *   the first 4 MiB of a CSV file, or only the footer of a Parquet file. An
 *   Excel workbook is sent whole up to 16 MiB; a larger one as byte ranges
 *   (its zip directory, small parts and the start of its sheets).
 * - upload: one streaming multipart request, `plan` first, then `file`, sent
 *   with XMLHttpRequest because fetch has no upload progress events.
 * - create and load (Phase 2, feature "createAndLoad"): the same, with the
 *   CreateTable request as a `create` part before `plan`; the table is
 *   created and loaded in one commit, so nothing exists if the load fails.
 *
 * Phase 2 options are offered only when the server lists them in
 * capabilities.features; their plan fields are left out otherwise, so an
 * older server sees a Phase 1 request.
 */
import { api, ApiError, apiErrorFrom, recoverWrite, writeHeaders } from './api'
import { parseJSON, type Int64 } from './json'
import { encodeNamespace, type Namespace } from './namespace'
import type { IcebergType, Schema } from './iceberg'
import type { Me } from './session'

export type LoadFormat = 'csv' | 'parquet' | 'ndjson' | 'xlsx'

/** Phase 2 and 3 options a server may support (load.Capabilities.features). */
export type LoadFeature = 'skipBadRows' | 'replace' | 'addColumns' | 'createAndLoad' | 'bucketTruncate' | 'sortOrder' | 'importParquet' | 'variant' | 'geo' | 'variantShredding'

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

/** source.XLSXOptions. Absent values mean the defaults: the first sheet, a header row, error cells fail the load. */
export interface XlsxOptions {
  /** worksheet name; absent = the first in tab order */
  sheet?: string
  header?: boolean
  /** cells holding Excel errors (#N/A, #DIV/0!…) load as null instead of failing the row */
  errorsAsNull?: boolean
}

/** source.ByteRange: part of a file in a preview sample. */
export interface ByteRange {
  offset: number
  length: number
}

/** load.Capabilities, reported by /auth/me as features.load. */
export interface LoadCapabilities {
  enabled: boolean
  maxBytes: number
  formats: string[]
  /** Phase 2 options the server supports; empty on a Phase 1 server */
  features: string[]
}

/** source.Warning: a non-fatal note, or (in problems) a check of the mapping. */
export interface LoadWarning {
  column?: string
  message: string
  /** a problem that prevents the load */
  blocking?: boolean
  /** only says how values are read into a variant, geometry or geography column; not a problem */
  hint?: boolean
  /** preview: only about the type inferred for the column (mixed JSON types, no values...) */
  inference?: boolean
}

/**
 * Drops the "column `x`: " or "column `x` (from `y`): " that server messages
 * start with, when the UI already shows the column next to the message.
 */
export function messageWithoutColumn(w: LoadWarning): string {
  if (!w.column) return w.message
  const prefix = 'column `' + w.column + '`'
  if (!w.message.startsWith(prefix)) return w.message
  const rest = w.message.slice(prefix.length).replace(/^ \(from `[^`]*`\)/, '')
  return rest.startsWith(': ') ? rest.slice(2) : w.message
}

/**
 * Leaves out the preview's type-inference warnings (those the server marks
 * `inference`: mixed JSON types, no values in the sample...) about file
 * columns read into variant, geometry or geography columns, nested paths
 * included: those columns take the values as they are, so the inferred type
 * does not matter. Every other warning stays (Excel error cells, formulas
 * without a result, renamed or dropped columns...): it still applies.
 */
export function withoutV3Sources(warnings: LoadWarning[] | null | undefined, sources: string[]): LoadWarning[] {
  return (warnings ?? []).filter((w) => {
    const col = w.column
    return !w.inference || !col || !sources.some((c) => col === c || col.startsWith(c + '.'))
  })
}

/** source.ColumnMapping: one top-level table column and its file column ("" = null). */
export interface ColumnMapping {
  table: string
  file: string
  /** geometry and geography columns: how text values hold a geometry; absent = detected per value */
  encoding?: GeoEncoding
}

/**
 * How a file column's text holds geometries (source.Geo*): WKT, WKB (or
 * PostGIS EWKB) as hexadecimal text, or GeoJSON geometry objects. "" detects
 * it per value. WKB bytes (Parquet binary and GEOMETRY columns) need none.
 */
export type GeoEncoding = '' | 'wkt' | 'wkb' | 'geojson'

export const GEO_ENCODINGS: { value: GeoEncoding; label: string }[] = [
  { value: '', label: 'Detect' },
  { value: 'wkt', label: 'WKT' },
  { value: 'wkb', label: 'WKB (hex)' },
  { value: 'geojson', label: 'GeoJSON' },
]

/** The base name of a type for the v3 load checks: variant, geometry, geography, or null for others. */
export function v3LoadKind(t: IcebergType | undefined): 'variant' | 'geometry' | 'geography' | null {
  if (typeof t !== 'string') return null
  if (t === 'variant') return 'variant'
  if (/^geometry\b/.test(t)) return 'geometry'
  if (/^geography\b/.test(t)) return 'geography'
  return null
}

/**
 * Whether a load writes a top-level variant column (so Plan.shredVariants
 * applies): a table column of type variant fed from a file column, or a new
 * variant column. The server shreds only top-level variant columns.
 */
export function loadsVariant(fields: { name: string; type: IcebergType }[], mapping: ColumnMapping[], addColumns: AddColumn[] = []): boolean {
  const fed = new Set(mapping.filter((m) => m.file !== '').map((m) => m.table))
  return fields.some((f) => f.type === 'variant' && fed.has(f.name)) || addColumns.some((c) => c.type === 'variant')
}

/** The v3 type kinds this server cannot load (for type pickers of columns read from a file). */
export function unloadableKinds(caps: LoadCapabilities): string[] {
  return [...(hasFeature(caps, 'variant') ? [] : ['variant']), ...(hasFeature(caps, 'geo') ? [] : ['geometry', 'geography'])]
}

/**
 * Why the server cannot load values into a column of type t, or null when
 * it can: variant needs the "variant" feature, geometry and geography the
 * "geo" feature, and each a format version 3 table. Other types: null.
 */
export function loadTypeProblem(caps: LoadCapabilities, t: IcebergType | undefined, formatVersion: number): string | null {
  const k = v3LoadKind(t)
  if (!k) return null
  if (formatVersion < 3) return `${k} columns need a format version 3 table`
  if (!hasFeature(caps, k === 'variant' ? 'variant' : 'geo')) return `This server cannot load ${k} columns`
  return null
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
  /** Excel settings (format "xlsx") */
  xlsx?: XlsxOptions
  /** Excel: the sample is these ranges of the file, concatenated; absent = the whole file */
  ranges?: ByteRange[]
}

/** load.ExtraColumn: a file column the table does not have (appends), with its inferred type. */
export interface ExtraColumn {
  file: string
  type: IcebergType
}

/** load.AddColumn: a new optional top-level table column filled from a file column. */
export interface AddColumn {
  file: string
  name: string
  /** Iceberg type JSON: a primitive name, or a struct/list/map object */
  type: IcebergType
  doc?: string
}

/**
 * A preview cell: the value as written in the file (CSV), or as text;
 * nested NDJSON values come as JSON text. Anything else a server might send
 * is shown as JSON.
 */
export type PreviewCell = string | null | number | boolean | Record<string, unknown> | unknown[]

/** load.PreviewResponse. */
export interface PreviewResponse {
  /** the inferred file schema (field ids 1..n, all optional) */
  schema: Schema
  columns: string[]
  rows: PreviewCell[][]
  /** -1 when unknown (CSV) */
  rowCount: number
  warnings: LoadWarning[] | null
  // For appends:
  tableSchema?: Schema
  schemaId?: number
  formatVersion?: number
  mapping?: ColumnMapping[]
  problems?: LoadWarning[] | null
  /** file columns the table does not have (Phase 2, "addColumns") */
  extraColumns?: ExtraColumn[] | null
  /** Excel: the workbook's worksheets in tab order, and the one previewed */
  sheets?: string[] | null
  sheet?: string
}

/** load.Plan: the first part of a data request. */
export interface LoadPlan {
  format: LoadFormat
  csv: CsvOptions
  /** Excel settings (format "xlsx") */
  xlsx?: XlsxOptions
  schemaId: number
  mapping: ColumnMapping[]
  loadId: string
  fileSize: number
  /** the preview's inferred file schema, so the server checks types before reading */
  fileSchema?: Schema
  // Phase 2 (absent = Phase 1 behaviour):
  /** "replace" removes every current row in the same snapshot ("replace") */
  mode?: 'append' | 'replace'
  /** the table name, typed by the user, with mode "replace" */
  confirmTable?: string
  /** leave out rows with values that do not convert, up to maxSkippedRows ("skipBadRows") */
  skipBadRows?: boolean
  maxSkippedRows?: number
  /** new table columns filled from file columns, in the same commit ("addColumns") */
  addColumns?: AddColumn[]
  // Phase 3:
  /**
   * write the top-level variant columns shredded, each data file with a
   * layout inferred from its first rows ("variantShredding"; v3 tables).
   * Absent = unshredded, whatever the table's write.parquet.shred-variants.
   */
  shredVariants?: boolean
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
  // Phase 2:
  /** rows left out with skipBadRows, and a sample of why (up to 20) */
  skippedRows?: number
  skipped?: RowError[] | null
  /** names of the columns added with addColumns */
  addedColumns?: string[] | null
  /** mode "replace": what the overwrite snapshot removed */
  replaced?: boolean
  removedRows?: number
  removedFiles?: number
  /** the table was created by this load (create-and-load route) */
  created?: boolean
  // Phase 3 (adding existing Parquet files):
  /** the copies the import committed */
  imported?: ImportedFile[] | null
  /** the commit added schema.name-mapping.default (files without field ids) */
  nameMappingSet?: boolean
  /** shredVariants: how each variant column was written, read back from the data files' footers */
  variants?: VariantShredding[] | null
}

/** load.VariantShredding: how a load wrote one variant column with shredVariants. */
export interface VariantShredding {
  column: string
  /** data files checked of totalFiles (the first 64 are read back), and how many of the checked ones shred the column */
  files: number
  totalFiles: number
  shreddedFiles: number
  /** files among the first 64 whose footer could not be read in time */
  unchecked?: number
  /** top-level object fields stored as typed columns, those in the most files first (at most 10) */
  fields?: string[] | null
  moreFields?: number
  /** layouts that type the value as a whole: "array", or a type such as "string" or "decimal(9,2)" */
  whole?: string[] | null
}

/** What a shredded load did to one variant column: a sentence to follow the column's name. */
export function shreddingText(v: VariantShredding): string {
  if (v.files === 0) return 'unknown: the data files could not be checked.'
  if (v.shreddedFiles === 0) {
    return `not shredded: in each data file checked, its values mix kinds (such as objects and arrays), or no field has one type in enough of them. It is stored as with the option off.${checkedText(v)}`
  }
  const parts: string[] = []
  const fields = v.fields ?? []
  if (fields.length) parts.push(`${fields.join(', ')}${v.moreFields ? ` and ${v.moreFields} more ${v.moreFields === 1 ? 'field' : 'fields'}` : ''} stored as typed columns`)
  for (const w of v.whole ?? []) parts.push(w === 'array' ? 'arrays stored as typed lists' : `values stored as typed ${w}`)
  // The file count comes first, so it is read as applying to all of it.
  let text = v.shreddedFiles < v.files ? `in ${v.shreddedFiles} of ${v.files} data files, ${parts.join('; ')}. The others are not shredded.` : `${parts.join('; ')}.`
  text += checkedText(v)
  return text
}

/** " Of N data files, M were checked." and " K could not be checked." when not all were. */
function checkedText(v: VariantShredding): string {
  let text = ''
  if (v.files + (v.unchecked ?? 0) < v.totalFiles) text += ` Of ${v.totalFiles} data files, the first ${v.files + (v.unchecked ?? 0)} were checked.`
  if (v.unchecked) text += ` ${v.unchecked} ${v.unchecked === 1 ? 'file' : 'files'} could not be checked.`
  return text
}

/** For a toast: "doc shredded", "doc not shredded (64 of 200 files checked)". */
export function shreddingSummary(v: VariantShredding): string {
  const state = v.files === 0 ? 'shredding not checked' : v.shreddedFiles === 0 ? 'not shredded' : v.shreddedFiles < v.files ? 'partly shredded' : 'shredded'
  return `${v.column} ${state}${v.files < v.totalFiles ? ` (${v.files} of ${v.totalFiles} files checked)` : ''}`
}

// ---------------------------------------------------------------- Phase 3: add existing Parquet files

/** load.ImportObject: a listed Parquet object. */
export interface ImportObject {
  key: string
  size: number
  lastModified?: string
}

/** load.ImportListResponse: one level of a bucket under a prefix. */
export interface ImportListResponse {
  bucket: string
  prefix: string
  /** common prefixes one level down, each ending with "/" */
  folders: string[] | null
  /** *.parquet objects at this level */
  objects: ImportObject[] | null
  /** other objects at this level (not *.parquet) */
  other: number
  /** more at this level: pass as token */
  nextToken?: string
}

/** load.ImportRequest. */
export interface ImportRequest {
  bucket: string
  keys: string[]
  /** import: the schema the check was made against */
  schemaId?: number
  /** import: a client-generated UUID; a repeated id is answered from the committed snapshot */
  loadId?: string
}

/** load.ImportFileCheck: one object checked against the table. */
export interface ImportFileCheck {
  key: string
  size: number
  rows: number
  /** columns matched by Iceberg field id or by name ("" = the footer was not read) */
  matchedBy?: 'id' | 'name' | ''
  /** partition field -> value as text (null = a null value), on partitioned tables */
  partition?: Record<string, string | null> | null
  /** blocking; column is the file column ("" for the file as a whole) */
  problems: LoadWarning[] | null
  warnings: LoadWarning[] | null
  ok: boolean
}

/** load.ImportCheckResponse. */
export interface ImportCheckResponse {
  schemaId: number
  formatVersion: number
  partitioned: boolean
  files: ImportFileCheck[]
  /** "present": the table has a name mapping; "set": the import adds one; absent: not needed */
  nameMapping?: 'present' | 'set' | ''
  ok: boolean
}

/** load.ImportedFile. */
export interface ImportedFile {
  source: string
  path: string
  rows: number
}

const tablePath = (cluster: string, wh: string, ns: Namespace, table: string) => `${nsPath(cluster, wh, ns)}/t/${encodeURIComponent(table)}`
export const importListPath = (cluster: string, wh: string, ns: Namespace, table: string) => `${tablePath(cluster, wh, ns, table)}/import/list`
export const importCheckPath = (cluster: string, wh: string, ns: Namespace, table: string) => `${tablePath(cluster, wh, ns, table)}/import/check`
export const importPath = (cluster: string, wh: string, ns: Namespace, table: string) => `${tablePath(cluster, wh, ns, table)}/import`

/** Lists the Parquet objects and folders one level under prefix. */
export async function listImportObjects(cluster: string, wh: string, ns: Namespace, table: string, q: { bucket: string; prefix?: string; token?: string }, signal?: AbortSignal): Promise<ImportListResponse> {
  return (await api.get<ImportListResponse>(importListPath(cluster, wh, ns, table), { query: { bucket: q.bucket, prefix: q.prefix, token: q.token }, signal })).data
}

/** Reads the objects' footers and checks them against the table; copies nothing. */
export async function checkImport(cluster: string, wh: string, ns: Namespace, table: string, req: ImportRequest, signal?: AbortSignal): Promise<ImportCheckResponse> {
  return (await api.post<ImportCheckResponse>(importCheckPath(cluster, wh, ns, table), { bucket: req.bucket, keys: req.keys }, { signal })).data
}

/**
 * Copies the objects into the table's data location (server-side) and
 * commits them in one snapshot. Safe to send again with the same loadId.
 */
export async function runImport(cluster: string, wh: string, ns: Namespace, table: string, req: Required<ImportRequest>, signal?: AbortSignal): Promise<LoadResult> {
  return (await api.post<LoadResult>(importPath(cluster, wh, ns, table), req, { signal })).data
}

/** The per-file checks of a refused import (422 LoadRejected, error.details.files). */
export function importFailuresOf(err: unknown): ImportFileCheck[] {
  if (!(err instanceof ApiError)) return []
  const files = (err.body?.error as { details?: { files?: unknown } } | undefined)?.details?.files
  if (!Array.isArray(files)) return []
  return files.filter((f): f is ImportFileCheck => !!f && typeof f === 'object' && typeof (f as { key?: unknown }).key === 'string')
}

export interface ImportFailure {
  title: string
  message: string
  files: ImportFileCheck[]
  /** the table or a source object changed since the check: check again */
  checkAgain: boolean
  cancelled: boolean
}

/** Explains a failed check or import for the user. */
export function describeImportError(err: unknown): ImportFailure {
  const base = { files: [] as ImportFileCheck[], checkAgain: false, cancelled: false }
  if (isAbort(err)) return { ...base, cancelled: true, title: 'Cancelled', message: 'Nothing was committed; copies already made are removed.' }
  if (!(err instanceof ApiError)) return { ...base, title: 'Adding the files failed', message: err instanceof Error ? err.message : String(err) }
  const msg = err.message
  switch (true) {
    case err.status === 422 && err.type === 'LoadRejected':
      return { ...base, files: importFailuresOf(err), title: 'Files cannot be added', message: msg }
    case err.status === 409 && (err.type === 'SchemaChanged' || err.type === 'SourceChanged'):
      return { ...base, checkAgain: true, title: err.type === 'SourceChanged' ? 'A file changed' : 'The table changed', message: `${msg}` }
    case err.status === 409 && err.type === 'CommitConflict':
      return { ...base, title: 'The table kept changing', message: msg }
    case err.status === 429:
      return { ...base, title: 'Too many loads', message: `${msg ? `${msg}. ` : ''}Another load is running, or you reached the hourly limit. Try again later.` }
    case err.status === 404 && err.type === 'LoadDisabled':
      return { ...base, title: 'Loading is turned off', message: 'An administrator turned off loading data on this server.' }
    case err.isAccessDenied:
      return { ...base, title: "You don't have access", message: `${msg}${err.action ? ` (needs ${err.action})` : ''}` }
    default:
      return { ...base, title: 'Adding the files failed', message: msg }
  }
}

// ---------------------------------------------------------------- capabilities

export const LOAD_DISABLED: LoadCapabilities = { enabled: false, maxBytes: 0, formats: [], features: [] }

/** What the server allows. Absent (an older server) means loading is off. */
export function loadCapabilities(me: Pick<Me, 'features'> | null | undefined): LoadCapabilities {
  const l = me?.features?.load
  if (!l || l.enabled !== true) return LOAD_DISABLED
  return {
    enabled: true,
    maxBytes: typeof l.maxBytes === 'number' ? l.maxBytes : 0,
    formats: Array.isArray(l.formats) ? l.formats : ['csv', 'parquet'],
    features: Array.isArray(l.features) ? l.features.filter((f): f is string => typeof f === 'string') : [],
  }
}

/** Whether the server supports a Phase 2 option (and loading is on). */
export function hasFeature(caps: LoadCapabilities, feature: LoadFeature): boolean {
  return caps.enabled && caps.features.includes(feature)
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
  if (/\.(ndjson|jsonl|json)(\.gz)?$/.test(n)) return 'ndjson'
  // .xls (the old binary format) too, so the preview can say it is not supported
  if (/\.(xlsx|xlsm|xls)$/.test(n)) return 'xlsx'
  return null
}

/** The format's name for people. */
export function formatLabel(f: LoadFormat | string): string {
  return f === 'csv' ? 'CSV' : f === 'parquet' ? 'Parquet' : f === 'ndjson' ? 'NDJSON' : f === 'xlsx' ? 'Excel' : f
}

/** Accept attribute for a file input limited to the allowed formats. */
export function acceptFor(caps: LoadCapabilities): string {
  const out: string[] = []
  if (caps.formats.includes('csv')) out.push('.csv', '.tsv', '.txt', '.gz', 'text/csv')
  if (caps.formats.includes('parquet')) out.push('.parquet', '.parq')
  if (caps.formats.includes('ndjson')) out.push('.ndjson', '.jsonl', '.json', 'application/x-ndjson', 'application/json')
  if (!out.includes('.gz') && caps.formats.includes('ndjson')) out.push('.gz')
  if (caps.formats.includes('xlsx')) out.push('.xlsx', '.xlsm', '.xls', 'application/vnd.openxmlformats-officedocument.spreadsheetml.sheet')
  return out.join(',')
}

// ---------------------------------------------------------------- samples

/** The CSV and NDJSON sample: the first 4 MiB (the server drops a partial last line). */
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

/** The part of a file the preview needs (Excel: see xlsxSample, which may also need ranges). */
export async function sampleOf(file: Blob, format: LoadFormat): Promise<Blob> {
  if (format === 'xlsx') return (await xlsxSample(file)).sample
  return format === 'parquet' ? parquetFooter(file) : file.slice(0, CSV_SAMPLE_BYTES)
}

/** The preview sample, and for a large workbook the ranges of the file it holds. */
export async function previewSampleOf(file: Blob, format: LoadFormat): Promise<{ sample: Blob; ranges?: ByteRange[] }> {
  return format === 'xlsx' ? xlsxSample(file) : { sample: await sampleOf(file, format) }
}

// ---------------------------------------------------------------- Excel samples

/** The server's cap on an Excel preview sample. */
export const XLSX_SAMPLE_MAX = 16 << 20

const NOT_XLSX = 'This is not an Excel workbook (.xlsx).'
const OLD_XLS = 'This is an old .xls workbook, or a password-protected one. Save it in Excel as an unprotected .xlsx workbook.'

interface ZipEntry {
  name: string
  compressed: number
  local: number
}

const u16 = (d: DataView, at: number) => d.getUint16(at, true)
const u32 = (d: DataView, at: number) => d.getUint32(at, true)
const u64 = (d: DataView, at: number) => Number(d.getBigUint64(at, true))
const view = (b: Uint8Array) => new DataView(b.buffer, b.byteOffset, b.byteLength)

/** The zip directory's entries (name, compressed size, local header offset) and where it starts. */
async function zipEntries(file: Blob, budget: number): Promise<{ entries: ZipEntry[]; dirStart: number }> {
  const size = file.size
  const tailLen = Math.min(size, 22 + 0xffff + 20)
  const tail = await bytesOf(file.slice(size - tailLen))
  const t = view(tail)
  let e = -1
  for (let i = tail.length - 22; i >= 0; i--) {
    if (u32(t, i) === 0x06054b50) {
      e = i
      break
    }
  }
  if (e < 0) throw new LoadFileError(NOT_XLSX)
  let count = u16(t, e + 10)
  let dirSize = u32(t, e + 12)
  let dirStart = u32(t, e + 16)
  if ((count === 0xffff || dirSize === 0xffffffff || dirStart === 0xffffffff) && e >= 20 && u32(t, e - 20) === 0x07064b50) {
    const at = u64(t, e - 12)
    const z = view(await bytesOf(file.slice(at, at + 56)))
    if (z.byteLength < 56 || u32(z, 0) !== 0x06064b50) throw new LoadFileError(NOT_XLSX)
    count = u64(z, 32)
    dirSize = u64(z, 40)
    dirStart = u64(z, 48)
  }
  if (count > 10000 || dirSize > budget / 2) throw new LoadFileError('The workbook has too many parts to preview.')
  if (dirStart + dirSize > size) throw new LoadFileError('The workbook is damaged: its zip directory does not fit the file.')
  const dir = view(await bytesOf(file.slice(dirStart, dirStart + dirSize)))
  const names = new TextDecoder()
  const entries: ZipEntry[] = []
  for (let p = 0; p + 46 <= dir.byteLength && u32(dir, p) === 0x02014b50; ) {
    let compressed = u32(dir, p + 20)
    const uncompressed = u32(dir, p + 24)
    const n = u16(dir, p + 28)
    const x = u16(dir, p + 30)
    const c = u16(dir, p + 32)
    let local = u32(dir, p + 42)
    const name = names.decode(new Uint8Array(dir.buffer, dir.byteOffset + p + 46, Math.min(n, dir.byteLength - p - 46)))
    // zip64: the sizes and offset that do not fit 32 bits are in extra field 0x0001, in this order.
    for (let q = p + 46 + n; q + 4 <= Math.min(p + 46 + n + x, dir.byteLength); ) {
      const len = u16(dir, q + 2)
      if (u16(dir, q) === 0x0001) {
        let r = q + 4
        if (uncompressed === 0xffffffff) r += 8
        if (compressed === 0xffffffff && r + 8 <= dir.byteLength) {
          compressed = u64(dir, r)
          r += 8
        }
        if (local === 0xffffffff && r + 8 <= dir.byteLength) local = u64(dir, r)
      }
      q += 4 + len
    }
    entries.push({ name, compressed, local })
    p += 46 + n + x + c
  }
  return { entries, dirStart }
}

/**
 * The sample an Excel preview needs. A workbook up to 16 MiB is sent whole.
 * A larger one is read from its zip directory (at the end of the file): the
 * sample is the first bytes, the directory, the relationships, workbook and
 * styles parts whole, and the start of the shared strings and of every
 * worksheet, within 16 MiB. The server reads the sheet's first rows from it
 * and stops where the sample ends.
 */
export async function xlsxSample(file: Blob, budget = XLSX_SAMPLE_MAX): Promise<{ sample: Blob; ranges?: ByteRange[] }> {
  const size = file.size
  const head = await bytesOf(file.slice(0, 4))
  if (head.length === 4 && head[0] === 0xd0 && head[1] === 0xcf && head[2] === 0x11 && head[3] === 0xe0) throw new LoadFileError(OLD_XLS)
  if (size < 22 || head[0] !== 0x50 || head[1] !== 0x4b || head[2] !== 3 || head[3] !== 4) throw new LoadFileError(NOT_XLSX)
  if (size <= budget) return { sample: file }

  const { entries, dirStart } = await zipEntries(file, budget)
  const ranges: { from: number; to: number }[] = [
    { from: 0, to: Math.min(size, 1024) },
    // The directory, and the last 66 KiB, where readers look for its end record.
    { from: Math.max(0, Math.min(dirStart, size - (66 << 10))), to: size },
  ]
  let left = budget - ranges.reduce((n, r) => n + r.to - r.from, 0)
  const lower = (e: ZipEntry) => e.name.toLowerCase()
  const small = entries.filter((e) => /\.rels$|(^|\/)workbook\.xml$|(^|\/)styles\.xml$/.test(lower(e)))
  const strings = entries.filter((e) => /(^|\/)sharedstrings\.xml$/.test(lower(e)))
  const sheets = entries.filter((e) => /(^|\/)worksheets\/[^/]+\.xml$/.test(lower(e)))
  const take = async (e: ZipEntry, max: number) => {
    const h = view(await bytesOf(file.slice(e.local, e.local + 30)))
    if (h.byteLength < 30 || u32(h, 0) !== 0x04034b50) throw new LoadFileError('The workbook is damaged: a part does not start where its zip directory says.')
    const dataStart = e.local + 30 + u16(h, 26) + u16(h, 28)
    const to = Math.min(size, dataStart + Math.min(e.compressed, Math.max(0, max)))
    ranges.push({ from: e.local, to })
    left -= to - e.local
  }
  for (const e of small) {
    if (e.compressed + 1024 > left) throw new LoadFileError('The workbook is too large to preview: its styles and relationships alone exceed the preview limit.')
    await take(e, e.compressed)
  }
  for (const e of strings) await take(e, Math.floor(left * 0.4))
  const per = Math.floor((left - sheets.length * 1024) / Math.max(1, sheets.length))
  for (const e of sheets) if (left > 4096) await take(e, Math.min(per, left - 1024))

  ranges.sort((a, b) => a.from - b.from)
  const merged: { from: number; to: number }[] = []
  for (const r of ranges) {
    const last = merged[merged.length - 1]
    if (last && r.from <= last.to) last.to = Math.max(last.to, r.to)
    else if (r.to > r.from) merged.push({ ...r })
  }
  return {
    sample: new Blob(merged.map((r) => file.slice(r.from, r.to))),
    ranges: merged.map((r) => ({ offset: r.from, length: r.to - r.from })),
  }
}

// ---------------------------------------------------------------- requests

const nsPath = (cluster: string, wh: string, ns: Namespace) => `/api/c/${encodeURIComponent(cluster)}/wh/${encodeURIComponent(wh)}/ns/${encodeNamespace(ns)}`
export const previewPath = (cluster: string, wh: string, ns: Namespace) => `${nsPath(cluster, wh, ns)}/load/preview`
export const createLoadPath = (cluster: string, wh: string, ns: Namespace) => `${nsPath(cluster, wh, ns)}/load/create`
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

/**
 * The multipart body of a create-and-load: `create` (the CreateTable
 * request), then `plan`, then `file`, in that order.
 */
export function createLoadBody(create: Record<string, unknown>, plan: LoadPlan, file: Blob, fileName = 'data'): FormData {
  const fd = new FormData()
  fd.append('create', JSON.stringify(create))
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
  return uploadTo(dataPath(cluster, wh, ns, table), () => loadBody(plan, file), cb)
}

/** Creates a table and loads a file into it in one commit (feature "createAndLoad"). */
export function uploadCreateLoad(cluster: string, wh: string, ns: Namespace, create: Record<string, unknown>, plan: LoadPlan, file: Blob, cb: UploadCallbacks = {}): UploadHandle {
  return uploadTo(createLoadPath(cluster, wh, ns), () => createLoadBody(create, plan, file), cb)
}

function uploadTo(path: string, body: () => FormData, cb: UploadCallbacks): UploadHandle {
  let current: XMLHttpRequest | null = null
  let aborted = false
  const run = async (): Promise<LoadResult> => {
    for (let attempt = 0; ; attempt++) {
      if (aborted) throw abortError()
      try {
        return await send(path, body(), cb, (x) => (current = x))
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
