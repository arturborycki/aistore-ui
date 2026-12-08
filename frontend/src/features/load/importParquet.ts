/**
 * The logic of "Add Parquet files" (docs/DATA_LOADING.md §3.3): where the
 * user is in a bucket, what is selected, and what the check said. Kept free
 * of React so it is tested on its own.
 */
import type { ImportCheckResponse, ImportFileCheck, ImportObject, LoadResult, LoadWarning } from '@/lib/load'

/** The server's cap on the files of one check or import. */
export const MAX_IMPORT_FILES = 100

/** A place in a bucket: the bucket and a prefix ("" or ending with "/"). */
export interface ImportLocation {
  bucket: string
  prefix: string
}

const BUCKET = /^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$/

/**
 * Reads what the user typed as a location: "bucket", "bucket/some/prefix"
 * or "s3://bucket/some/prefix". Returns an error message instead when it is
 * not one.
 */
export function parseLocation(input: string): ImportLocation | string {
  let s = input.trim()
  s = s.replace(/^s3a?:\/\//i, '')
  s = s.replace(/^\/+/, '')
  const slash = s.indexOf('/')
  const bucket = slash < 0 ? s : s.slice(0, slash)
  let prefix = slash < 0 ? '' : s.slice(slash + 1)
  if (!bucket) return 'Enter a bucket name.'
  if (!BUCKET.test(bucket) || bucket.includes('..')) return `“${bucket}” is not a valid bucket name (lowercase letters, digits, dots and hyphens).`
  prefix = prefix.replace(/\/{2,}/g, '/').replace(/^\/+/, '')
  if (prefix && !prefix.endsWith('/')) prefix += '/'
  if (prefix.split('/').some((seg, i, all) => (seg === '' && i < all.length - 1) || seg === '.' || seg === '..')) return 'The folder path has an empty, "." or ".." part.'
  return { bucket, prefix }
}

/** The location as an S3 URI, for display. */
export function locationText(l: ImportLocation): string {
  return `s3://${l.bucket}/${l.prefix}`
}

/** The breadcrumb of a location: the bucket, then each folder. */
export function crumbs(l: ImportLocation): { label: string; prefix: string }[] {
  const out = [{ label: l.bucket, prefix: '' }]
  let p = ''
  for (const seg of l.prefix.split('/').filter(Boolean)) {
    p += `${seg}/`
    out.push({ label: seg, prefix: p })
  }
  return out
}

/** A folder's or object's name relative to the prefix being shown. */
export function relativeName(prefix: string, key: string): string {
  return key.startsWith(prefix) ? key.slice(prefix.length) : key
}

/** The selection: object key -> size, across folders, in the order picked. */
export type Selection = Map<string, number>

export function toggle(sel: Selection, o: ImportObject, on: boolean): Selection {
  const next = new Map(sel)
  if (on) next.set(o.key, o.size)
  else next.delete(o.key)
  return next
}

/** Selects (or clears) every object shown, without going past the cap. */
export function toggleAll(sel: Selection, objects: ImportObject[], on: boolean): Selection {
  const next = new Map(sel)
  for (const o of objects) {
    if (!on) next.delete(o.key)
    else if (next.size < MAX_IMPORT_FILES || next.has(o.key)) next.set(o.key, o.size)
  }
  return next
}

export function selectionSize(sel: Selection): number {
  let n = 0
  for (const v of sel.values()) n += v
  return n
}

/** Why the selection cannot be checked ("" when it can). */
export function selectionProblem(sel: Selection): string {
  if (sel.size === 0) return 'Select at least one Parquet file.'
  if (sel.size > MAX_IMPORT_FILES) return `Select at most ${MAX_IMPORT_FILES} files at a time.`
  return ''
}

/** What a check found, for the summary line. */
export function checkSummary(c: ImportCheckResponse): { ok: number; bad: number; rows: number } {
  let ok = 0
  let rows = 0
  for (const f of c.files) {
    if (f.ok) {
      ok++
      rows += f.rows
    }
  }
  return { ok, bad: c.files.length - ok, rows }
}

/** The keys a check refused. */
export function failingKeys(c: ImportCheckResponse): string[] {
  return c.files.filter((f) => !f.ok).map((f) => f.key)
}

/** A file's partition for people: "region=eu, ts_month=2026-03". */
export function partitionLabel(p: ImportFileCheck['partition']): string {
  if (!p) return ''
  return Object.entries(p)
    .map(([k, v]) => `${k}=${v ?? 'null'}`)
    .join(', ')
}

/** How a file's columns were matched, for people. */
export function matchedByLabel(m: ImportFileCheck['matchedBy']): string {
  return m === 'id' ? 'by field id' : m === 'name' ? 'by column name' : ''
}

/** The result of an import in one line: "3 files · 12,000 rows · snapshot 42". */
export function importSummary(r: LoadResult, fmt: (n: number) => string = (n) => n.toLocaleString('en-US')): string {
  const files = r.dataFiles === 1 ? '1 file' : `${fmt(r.dataFiles)} files`
  const rows = r.rows === 1 ? '1 row' : `${fmt(r.rows)} rows`
  return `${files} · ${rows} · snapshot ${String(r.snapshotId)}`
}

/** An object's file name: the part of its key after the last "/". */
export function fileName(key: string): string {
  return key.slice(key.lastIndexOf('/') + 1) || key
}

/**
 * Short names for checked keys: each key without the folder all of them
 * share, so files from different folders stay apart ("11/part-0.parquet",
 * "12/part-0.parquet") and files of one folder show their file name.
 */
export function shortNames(keys: string[]): Map<string, string> {
  let prefix = keys.length ? keys[0].slice(0, keys[0].lastIndexOf('/') + 1) : ''
  for (const k of keys) {
    while (prefix && !k.startsWith(prefix)) prefix = prefix.slice(0, prefix.lastIndexOf('/', prefix.length - 2) + 1)
  }
  return new Map(keys.map((k) => [k, k.slice(prefix.length) || k]))
}

/**
 * The problems every refused file shares: when at least two files were
 * refused and all of them have the same problems (same columns and
 * messages, in the same order), that list, to show once; else null.
 */
export function sharedProblems(files: ImportFileCheck[]): LoadWarning[] | null {
  const bad = files.filter((f) => !f.ok)
  if (bad.length < 2 || (bad[0].problems ?? []).length === 0) return null
  const sig = (f: ImportFileCheck) => JSON.stringify((f.problems ?? []).map((p) => [p.column ?? '', p.message]))
  const first = sig(bad[0])
  return bad.every((f) => sig(f) === first) ? (bad[0].problems ?? []) : null
}
