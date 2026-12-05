import { describe, expect, it } from 'vitest'
import type { TableMetadata } from './iceberg'
import { expirableSnapshots } from './commits'
import { mapLimit } from './limit'
import { canPromote, geoParams, geoType, identifierCandidates, newField, primitivesFor, validateFields, validPrimitive } from './schemaModel'

describe('Iceberg v3 types', () => {
  it('offers v3 types only to v3 tables', () => {
    expect(primitivesFor(2)).not.toContain('timestamp_ns')
    expect(primitivesFor(2)).not.toContain('variant')
    for (const t of ['timestamp_ns', 'timestamptz_ns', 'variant', 'geometry', 'geography', 'unknown']) expect(primitivesFor(3)).toContain(t)
  })

  it('rejects v3 types in a v2 table and accepts them in v3', () => {
    const f = [newField('payload', { kind: 'primitive', name: 'variant' }), newField('ts', { kind: 'primitive', name: 'timestamp_ns' })]
    expect(validateFields(f, { formatVersion: 2 }).map((p) => p.message)).toEqual([
      'variant needs Iceberg format v3 (this table is v2)',
      'timestamp_ns needs Iceberg format v3 (this table is v2)',
    ])
    expect(validateFields(f, { formatVersion: 3 })).toEqual([])
  })

  it('parses and writes geometry and geography parameters', () => {
    for (const t of ['geometry', 'geometry(srid:4326)', 'geography', 'geography(OGC:CRS84)', 'geography(srid:4326, karney)']) expect(validPrimitive(t)).toBeNull()
    expect(validPrimitive('geography(srid:4326, flat)')).toMatch(/edge algorithm/)
    expect(validPrimitive('geometry(a, b)')).toMatch(/Write geometry/)
    expect(geoParams('geography(srid:4326, karney)')).toEqual({ crs: 'srid:4326', algorithm: 'karney' })
    expect(geoType('geometry', '')).toBe('geometry')
    expect(geoType('geometry', 'srid:3857')).toBe('geometry(srid:3857)')
    expect(geoType('geography', '', 'spherical')).toBe('geography')
    expect(geoType('geography', '', 'vincenty')).toBe('geography(OGC:CRS84, vincenty)')
  })

  it('requires unknown columns to be optional and keeps unorderable types out of keys', () => {
    const req = { ...newField('u', { kind: 'primitive', name: 'unknown' }), required: true }
    expect(validateFields([req], { formatVersion: 3 })[0].message).toMatch(/must be optional/)
    const map = newField('m', { kind: 'map', key: { kind: 'primitive', name: 'variant' }, value: { kind: 'primitive', name: 'string' }, valueRequired: false })
    expect(validateFields([map], { formatVersion: 3 })[0].message).toBe('Map keys cannot be variant')
    expect(
      identifierCandidates([
        { id: 1, name: 'g', type: 'geometry', required: true },
        { id: 2, name: 'id', type: 'long', required: true },
      ]),
    ).toEqual([{ id: 2, path: 'id' }])
  })

  it('lets unknown columns become any type in v3', () => {
    expect(canPromote('unknown', 'string', 3)).toBe(true)
    expect(canPromote('unknown', 'string', 2)).toBe(false)
  })
})

describe('snapshot expiration policy', () => {
  const H = 3_600_000
  const now = 1_000 * H
  // main: 1 ← 2 ← 3 ← 4 (current); 5 is unreachable; tag "t" on 1.
  const snap = (id: number, ageH: number, parent?: number) => ({ 'snapshot-id': String(id), 'parent-snapshot-id': parent == null ? undefined : String(parent), 'timestamp-ms': now - ageH * H })
  const md = (refs: TableMetadata['refs']) =>
    ({
      'format-version': 2,
      'current-snapshot-id': '4',
      snapshots: [snap(1, 300), snap(2, 200, 1), snap(3, 100, 2), snap(4, 1, 3), snap(5, 150)],
      refs,
    }) as unknown as TableMetadata

  it('keeps the newest snapshots of each branch and anything younger than the maximum age', () => {
    expect(expirableSnapshots(md({ main: { 'snapshot-id': '4', type: 'branch' } }), { minSnapshotsToKeep: 1, maxSnapshotAgeHours: 120 }, now)).toEqual(['1', '2', '5'])
    expect(expirableSnapshots(md({ main: { 'snapshot-id': '4', type: 'branch' } }), { minSnapshotsToKeep: 3, maxSnapshotAgeHours: 120 }, now)).toEqual(['1', '5'])
  })

  it('never expires a snapshot a tag points at, and honours a ref’s own retention', () => {
    const refs = { main: { 'snapshot-id': '4', type: 'branch' as const, 'min-snapshots-to-keep': 4 }, t: { 'snapshot-id': '1', type: 'tag' as const } }
    expect(expirableSnapshots(md(refs), { minSnapshotsToKeep: 1, maxSnapshotAgeHours: 120 }, now)).toEqual(['5'])
  })
})

describe('mapLimit', () => {
  it('keeps order and the concurrency limit', async () => {
    let active = 0
    let peak = 0
    const out = await mapLimit([5, 1, 4, 2, 3], 2, async (x) => {
      active++
      peak = Math.max(peak, active)
      await new Promise((r) => setTimeout(r, x))
      active--
      return x * 10
    })
    expect(out).toEqual([50, 10, 40, 20, 30])
    expect(peak).toBe(2)
  })
})
