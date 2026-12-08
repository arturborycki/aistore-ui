import { describe, expect, it } from 'vitest'
import type { TableMetadata } from './iceberg'
import { parseJSON, stringifyJSON } from './json'
import { stageChange, specChange, sortChange } from './commits'
import { fieldExpression, layoutEditBlocked, singleSourceId, sourceIdsOf } from './sources'
import { base64Length, blobTypeLabel, encryptionKeyRows, hasEncryptionMetadata, partitionStatisticsRows, removeStatisticsChange, snapshotsWithUnknownKey, statisticsRows } from './statistics'

const S1 = '1152921504606846977'
const S2 = '1152921504606846999'

// Parsed like the API client does: every *snapshot-id stays an exact string.
const md = parseJSON<TableMetadata>(`{
  "format-version": 3, "table-uuid": "u", "location": "s3://wh/ns/t", "last-updated-ms": 0, "last-column-id": 3,
  "current-schema-id": 1,
  "schemas": [
    {"type": "struct", "schema-id": 0, "fields": [{"id": 1, "name": "id", "type": "long", "required": true}, {"id": 3, "name": "old_col", "type": "string", "required": false}]},
    {"type": "struct", "schema-id": 1, "fields": [{"id": 1, "name": "id", "type": "long", "required": true}, {"id": 2, "name": "region", "type": "string", "required": false}]}
  ],
  "partition-specs": [{"spec-id": 0, "fields": [{"name": "b", "transform": "bucket[16]", "source-ids": [1, 2], "field-id": 1000}]}],
  "default-spec-id": 0,
  "current-snapshot-id": ${S2},
  "snapshots": [
    {"snapshot-id": ${S1}, "timestamp-ms": 1000, "summary": {"operation": "append"}, "key-id": "k1"},
    {"snapshot-id": ${S2}, "timestamp-ms": 2000, "summary": {"operation": "append"}, "key-id": "k-gone"}
  ],
  "statistics": [
    {"snapshot-id": ${S1}, "statistics-path": "s3://wh/ns/t/metadata/a.stats", "file-size-in-bytes": 900, "file-footer-size-in-bytes": 300,
     "blob-metadata": [{"type": "apache-datasketches-theta-v1", "snapshot-id": ${S1}, "sequence-number": 1, "fields": [3], "properties": {"ndv": "17"}}]},
    {"snapshot-id": ${S2}, "statistics-path": "s3://wh/ns/t/metadata/b.stats", "file-size-in-bytes": 1200, "file-footer-size-in-bytes": 400, "key-metadata": "AAECAwQ=",
     "blob-metadata": [
       {"type": "apache-datasketches-theta-v1", "snapshot-id": ${S2}, "sequence-number": 2, "fields": [1], "properties": {"ndv": "1000"}},
       {"type": "custom-v1", "snapshot-id": ${S2}, "sequence-number": 2, "fields": [1, 2, 9], "properties": {"ndv": "n/a", "k": "v"}}
     ]},
    {"snapshot-id": 42, "statistics-path": "s3://wh/ns/t/metadata/expired.stats", "file-size-in-bytes": 10, "file-footer-size-in-bytes": 16, "blob-metadata": []}
  ],
  "partition-statistics": [{"snapshot-id": ${S2}, "statistics-path": "s3://wh/ns/t/metadata/p.parquet", "file-size-in-bytes": 2048}],
  "encryption-keys": [
    {"key-id": "k1", "encrypted-key-metadata": "aWNlYmVyZwo=", "encrypted-by-id": "master", "properties": {"kms": "x"}},
    {"key-id": "master", "key-metadata": "AAAA"}
  ]
}`)

const id = { namespace: ['ns'], name: 't' }

describe('statistics files', () => {
  it('lists files newest first with blob columns, NDV and the matching partition statistics', () => {
    const rows = statisticsRows(md)
    expect(rows.map((r) => r.path.split('/').pop())).toEqual(['b.stats', 'a.stats', 'expired.stats'])
    const [cur, old, expired] = rows
    expect(cur.current).toBe(true)
    expect(cur.snapshotId).toBe(S2)
    expect(cur.keyMetadataLength).toBe(5)
    expect(cur.partition?.['statistics-path']).toBe('s3://wh/ns/t/metadata/p.parquet')
    expect(cur.blobs[0]).toMatchObject({ label: 'Theta sketch', columns: ['id'], ndv: 1000, properties: [] })
    // Unknown types show as written; a non-numeric ndv stays a property; unknown fields show their id.
    expect(cur.blobs[1]).toMatchObject({ label: 'custom-v1', columns: ['id', 'region', '#9'], ndv: undefined, properties: [['ndv', 'n/a'], ['k', 'v']] })
    // A dropped column keeps its name from an older schema.
    expect(old.blobs[0].columns).toEqual(['old_col'])
    expect(old.current).toBe(false)
    expect(expired.snapshot).toBeUndefined()
    expect(blobTypeLabel('deletion-vector-v1')).toBe('Deletion vector')
  })

  it('lists partition statistics', () => {
    expect(partitionStatisticsRows(md)).toEqual([{ snapshotId: S2, path: 's3://wh/ns/t/metadata/p.parquet', size: 2048, snapshot: md.snapshots![1], current: true }])
    expect(statisticsRows({ ...md, statistics: undefined })).toEqual([])
  })

  it('removes a snapshot statistics with exact 64-bit snapshot ids', () => {
    const c = removeStatisticsChange(md, id, S2, { statistics: true, partition: true })
    expect(c.kind).toBe(`statistics:${S2}`)
    expect(c.requirements).toEqual([{ type: 'assert-table-uuid', uuid: 'u' }])
    expect(c.updates).toEqual([
      { action: 'remove-statistics', 'snapshot-id': S2 },
      { action: 'remove-partition-statistics', 'snapshot-id': S2 },
    ])
    expect(c.summary).toBe(`Remove statistics and partition statistics of snapshot ${S2}`)
    expect(stringifyJSON(c.updates)).toBe(`[{"action":"remove-statistics","snapshot-id":${S2}},{"action":"remove-partition-statistics","snapshot-id":${S2}}]`)
    // Only what exists for the snapshot is removed.
    expect(removeStatisticsChange(md, id, S1, { statistics: true, partition: true }).updates).toEqual([{ action: 'remove-statistics', 'snapshot-id': S1 }])
    expect(removeStatisticsChange(md, id, S2, { statistics: false, partition: true }).summary).toMatch(/^Remove partition statistics/)
    expect(() => removeStatisticsChange(md, id, '7', { statistics: true, partition: true })).toThrow(/No statistics/)
    // Removals for different snapshots can be staged together, the same one only once.
    const set = stageChange(stageChange([], c), removeStatisticsChange(md, id, S1, { statistics: true, partition: false }))
    expect(set).toHaveLength(2)
    expect(() => stageChange(set, c)).toThrow(/already staged/)
  })

  it('measures base64 without decoding it', () => {
    expect(base64Length('')).toBe(0)
    expect(base64Length('AA==')).toBe(1)
    expect(base64Length('AAA=')).toBe(2)
    expect(base64Length('AAAA')).toBe(3)
    expect(base64Length('aWNlYmVyZwo=')).toBe(8) // "iceberg\n"
    expect(base64Length('not base64!')).toBeUndefined()
    expect(base64Length('A')).toBeUndefined()
    expect(base64Length(undefined)).toBeUndefined()
  })
})

describe('encryption keys', () => {
  it('shows key ids, wrapping, metadata size and the snapshots using each key', () => {
    expect(hasEncryptionMetadata(md)).toBe(true)
    const [k1, master] = encryptionKeyRows(md)
    expect(k1).toEqual({ keyId: 'k1', encryptedById: 'master', metadataLength: 8, propertyKeys: ['kms'], snapshots: [S1], wraps: [] })
    // The spec's JSON example spells the field key-metadata.
    expect(master).toMatchObject({ keyId: 'master', metadataLength: 3, snapshots: [], wraps: ['k1'] })
    expect(snapshotsWithUnknownKey(md).map((s) => s['snapshot-id'])).toEqual([S2])
    expect(JSON.stringify(encryptionKeyRows(md))).not.toContain('aWNlYmVyZwo=')
    expect(hasEncryptionMetadata({ ...md, 'encryption-keys': undefined, snapshots: [] })).toBe(false)
  })
})

describe('source-ids (v3 multi-argument transforms)', () => {
  const name = (i: number) => ({ 1: 'id', 2: 'region' })[i] ?? `#${i}`
  it('accepts source-id or source-ids and labels transform(col1, col2)', () => {
    expect(sourceIdsOf({ transform: 'day', 'source-id': 3 })).toEqual([3])
    expect(sourceIdsOf({ transform: 'bucket[16]', 'source-ids': [1, 2] })).toEqual([1, 2])
    expect(sourceIdsOf({ transform: 'identity' })).toEqual([])
    expect(singleSourceId({ transform: 'identity', 'source-ids': [2] })).toBe(2)
    expect(singleSourceId({ transform: 'bucket[16]', 'source-ids': [1, 2] })).toBeUndefined()
    expect(fieldExpression({ transform: 'bucket[16]', 'source-ids': [1, 2] }, name)).toBe('bucket(16, id, region)')
    expect(fieldExpression({ transform: 'zorder', 'source-ids': [1, 2] }, name)).toBe('zorder(id, region)')
    expect(fieldExpression({ transform: 'identity', 'source-id': 1 }, name)).toBe('id')
    expect(fieldExpression({ transform: 'day' }, name)).toBe('day(?)')
  })

  it('blocks layout editing that would drop arguments and labels commits', () => {
    expect(layoutEditBlocked(md['partition-specs'][0].fields, 'partition spec')).toMatch(/multi-argument transform \(bucket\[16\]\)/)
    expect(layoutEditBlocked([{ transform: 'day', 'source-id': 1 }], 'sort order')).toBeNull()
    expect(specChange(md, id, md['partition-specs'][0].fields).summary).toBe('Partitioning → bucket(16, id, region)')
    expect(sortChange(md, id, [{ transform: 'zorder', 'source-ids': [1, 2], direction: 'asc', 'null-order': 'nulls-first' }]).summary).toMatch(/zorder\(id, region\) asc/)
  })
})
