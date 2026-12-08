import { describe, expect, it } from 'vitest'
import { ApiError } from '@/lib/api'
import { describeImportError, importFailuresOf, type ImportCheckResponse } from '@/lib/load'
import {
  checkSummary,
  crumbs,
  failingKeys,
  fileName,
  shortNames,
  importSummary,
  locationText,
  MAX_IMPORT_FILES,
  parseLocation,
  partitionLabel,
  relativeName,
  selectionProblem,
  selectionSize,
  sharedProblems,
  toggle,
  toggleAll,
  type Selection,
} from './importParquet'

describe('parseLocation', () => {
  it('reads a bucket, a bucket with a folder, and S3 URIs', () => {
    expect(parseLocation('landing')).toEqual({ bucket: 'landing', prefix: '' })
    expect(parseLocation(' landing/2026/11 ')).toEqual({ bucket: 'landing', prefix: '2026/11/' })
    expect(parseLocation('s3://landing/2026/')).toEqual({ bucket: 'landing', prefix: '2026/' })
    expect(parseLocation('S3A://raw.data-1//a//b/')).toEqual({ bucket: 'raw.data-1', prefix: 'a/b/' })
    expect(parseLocation('/landing')).toEqual({ bucket: 'landing', prefix: '' })
  })
  it('explains what is not a location', () => {
    expect(parseLocation('')).toBe('Enter a bucket name.')
    expect(parseLocation('Landing')).toMatch(/not a valid bucket name/)
    expect(parseLocation('a..b')).toMatch(/not a valid bucket name/)
    expect(parseLocation('landing/../x')).toMatch(/"\.\."/)
  })
})

describe('locations', () => {
  it('builds the breadcrumb and relative names', () => {
    const l = { bucket: 'landing', prefix: '2026/11/' }
    expect(locationText(l)).toBe('s3://landing/2026/11/')
    expect(crumbs(l)).toEqual([
      { label: 'landing', prefix: '' },
      { label: '2026', prefix: '2026/' },
      { label: '11', prefix: '2026/11/' },
    ])
    expect(relativeName('2026/', '2026/11/')).toBe('11/')
    expect(relativeName('2026/', '2026/a.parquet')).toBe('a.parquet')
  })
})

describe('selection', () => {
  const objs = Array.from({ length: MAX_IMPORT_FILES + 5 }, (_, i) => ({ key: `f${i}.parquet`, size: 10 }))
  it('toggles one file and sums sizes', () => {
    let s: Selection = new Map()
    s = toggle(s, { key: 'a.parquet', size: 100 }, true)
    s = toggle(s, { key: 'b.parquet', size: 50 }, true)
    expect(selectionSize(s)).toBe(150)
    s = toggle(s, { key: 'a.parquet', size: 100 }, false)
    expect([...s.keys()]).toEqual(['b.parquet'])
    expect(selectionProblem(s)).toBe('')
    expect(selectionProblem(new Map())).toMatch(/at least one/)
  })
  it('selects all shown up to the cap, and clears them', () => {
    const all = toggleAll(new Map(), objs, true)
    expect(all.size).toBe(MAX_IMPORT_FILES)
    expect(toggleAll(all, objs.slice(0, 10), false).size).toBe(MAX_IMPORT_FILES - 10)
    const over: Selection = new Map(objs.map((o) => [o.key, o.size]))
    expect(selectionProblem(over)).toMatch(/at most 100/)
  })
})

describe('check results', () => {
  const check: ImportCheckResponse = {
    schemaId: 0,
    formatVersion: 2,
    partitioned: true,
    ok: false,
    files: [
      { key: 'a.parquet', size: 1, rows: 10, matchedBy: 'id', partition: { region: 'eu', ts_month: '2026-03' }, problems: [], warnings: [], ok: true },
      { key: 'b.parquet', size: 1, rows: 5, matchedBy: 'name', partition: { region: null }, problems: [{ column: 'ts', message: 'x', blocking: true }], warnings: [], ok: false },
    ],
  }
  it('summarises and finds the refused files', () => {
    expect(checkSummary(check)).toEqual({ ok: 1, bad: 1, rows: 10 })
    expect(failingKeys(check)).toEqual(['b.parquet'])
    expect(partitionLabel(check.files[0].partition)).toBe('region=eu, ts_month=2026-03')
    expect(partitionLabel(check.files[1].partition)).toBe('region=null')
    expect(partitionLabel(null)).toBe('')
  })
  it('summarises an import', () => {
    expect(importSummary({ snapshotId: 42, rows: 1, dataFiles: 1, bytesRead: 0, bytesWritten: 0, warnings: [] })).toBe('1 file · 1 row · snapshot 42')
    expect(importSummary({ snapshotId: 7, rows: 12000, dataFiles: 3, bytesRead: 0, bytesWritten: 0, warnings: [] })).toBe('3 files · 12,000 rows · snapshot 7')
  })
})

describe('file names and shared problems', () => {
  const file = (key: string, ok: boolean, ...messages: string[]) => ({
    key,
    size: 1,
    rows: 1,
    ok,
    warnings: [],
    problems: messages.map((m) => ({ column: 'doc', message: m, blocking: true })),
  })
  it('shows the name after the folder', () => {
    expect(fileName('2026/11/a.parquet')).toBe('a.parquet')
    expect(fileName('a.parquet')).toBe('a.parquet')
  })

  it('shortNames drops only the folder all keys share', () => {
    expect([...shortNames(['in/2026/11/p.parquet', 'in/2026/12/p.parquet']).values()]).toEqual(['11/p.parquet', '12/p.parquet'])
    expect([...shortNames(['in/a.parquet', 'in/b.parquet']).values()]).toEqual(['a.parquet', 'b.parquet'])
    expect([...shortNames(['a.parquet', 'x/b.parquet']).values()]).toEqual(['a.parquet', 'x/b.parquet'])
    expect([...shortNames(['in/one.parquet']).values()]).toEqual(['one.parquet'])
  })
  it('finds the problems every refused file shares', () => {
    expect(sharedProblems([file('a', false, 'x', 'y'), file('b', false, 'x', 'y'), file('c', true)])).toEqual(file('a', false, 'x', 'y').problems)
    // One refused file, different problems, a different order: nothing shared.
    expect(sharedProblems([file('a', false, 'x'), file('b', true)])).toBeNull()
    expect(sharedProblems([file('a', false, 'x'), file('b', false, 'y')])).toBeNull()
    expect(sharedProblems([file('a', false, 'x', 'y'), file('b', false, 'y', 'x')])).toBeNull()
    expect(sharedProblems([file('a', true), file('b', true)])).toBeNull()
  })
})

describe('import errors', () => {
  it('reads the refused files of a 422', () => {
    const err = new ApiError({
      status: 422,
      type: 'LoadRejected',
      message: '1 of 2 files cannot be added',
      body: { error: { details: { files: [{ key: 'b.parquet', ok: false, problems: [{ message: 'x' }] }, { nokey: true }] } } },
    })
    expect(importFailuresOf(err).map((f) => f.key)).toEqual(['b.parquet'])
    const d = describeImportError(err)
    expect(d.title).toBe('Files cannot be added')
    expect(d.files).toHaveLength(1)
  })
  it('asks to check again when the table or a file changed', () => {
    expect(describeImportError(new ApiError({ status: 409, type: 'SourceChanged', message: 'changed' })).checkAgain).toBe(true)
    expect(describeImportError(new ApiError({ status: 409, type: 'SchemaChanged', message: 'changed' })).title).toBe('The table changed')
    expect(describeImportError(new ApiError({ status: 409, type: 'CommitConflict', message: 'busy' })).checkAgain).toBe(false)
  })
  it('names the refused step', () => {
    const h = new Headers({ 'X-Aistor-Action': 's3tables:PutTableData' })
    const d = describeImportError(new ApiError({ status: 403, type: 'AccessDenied', message: 'AIStor refused copying', headers: h }))
    expect(d.title).toBe("You don't have access")
    expect(d.message).toContain('needs s3tables:PutTableData')
    expect(describeImportError(new DOMException('x', 'AbortError')).cancelled).toBe(true)
  })
})
