/**
 * Models for table statistics (Puffin files listed in table metadata
 * `statistics`, and `partition-statistics`) and v3 encryption keys, plus the
 * commit that removes a snapshot's statistics.
 */
import type { TableChange } from './commits'
import { fieldNames, type BlobMetadata, type PartitionStatisticsFile, type Snapshot, type TableIdentifier, type TableMetadata } from './iceberg'
import type { Int64 } from './json'

const BLOB_TYPES: Record<string, string> = {
  'apache-datasketches-theta-v1': 'Theta sketch',
  'deletion-vector-v1': 'Deletion vector',
}

/** Short label of a Puffin blob type; unknown types are shown as written. */
export function blobTypeLabel(type: string): string {
  return BLOB_TYPES[type] ?? type
}

/** Field id → column name across all schema versions (statistics may cover dropped columns). */
export function allColumnNames(md: TableMetadata): Map<number, string> {
  const out = new Map<number, string>()
  for (const s of [...md.schemas].sort((a, b) => b['schema-id'] - a['schema-id'])) for (const [id, n] of fieldNames(s)) if (!out.has(id)) out.set(id, n)
  return out
}

/**
 * Decoded length of a base64 string without decoding it, or undefined when
 * it is not base64. Key metadata is opaque: only its size is shown.
 */
export function base64Length(s: string | undefined): number | undefined {
  if (s == null) return undefined
  const t = s.replace(/\s+/g, '')
  if (!/^[A-Za-z0-9+/_-]*={0,2}$/.test(t)) return undefined
  const pad = t.endsWith('==') ? 2 : t.endsWith('=') ? 1 : 0
  const body = t.length - pad
  if (pad && t.length % 4 !== 0) return undefined
  if (body % 4 === 1) return undefined
  return Math.floor((body * 3) / 4)
}

export interface BlobRow {
  type: string
  label: string
  /** column names of the blob's fields, in order (`#id` when unknown) */
  columns: string[]
  snapshotId: Int64
  sequenceNumber?: number
  /** number of distinct values, for theta sketches */
  ndv?: number
  /** properties other than ndv */
  properties: [string, string][]
}

export interface StatisticsRow {
  snapshotId: Int64
  path: string
  size: number
  footerSize: number
  /** length of the file's encryption key metadata (never its content) */
  keyMetadataLength?: number
  /** the snapshot, unless it was expired */
  snapshot?: Snapshot
  current: boolean
  blobs: BlobRow[]
  /** the partition statistics file of the same snapshot */
  partition?: PartitionStatisticsFile
}

export interface PartitionStatisticsRow {
  snapshotId: Int64
  path: string
  size: number
  snapshot?: Snapshot
  current: boolean
}

const sameId = (a: Int64 | null | undefined, b: Int64 | null | undefined) => a != null && b != null && String(a) === String(b)

function blobRow(b: BlobMetadata, names: Map<number, string>): BlobRow {
  const props = Object.entries(b.properties ?? {})
  const ndvRaw = b.properties?.ndv
  const ndv = ndvRaw != null && /^\d+$/.test(ndvRaw) ? Number(ndvRaw) : undefined
  return {
    type: b.type,
    label: blobTypeLabel(b.type),
    columns: (b.fields ?? []).map((id) => names.get(id) ?? `#${id}`),
    snapshotId: b['snapshot-id'],
    sequenceNumber: b['sequence-number'],
    ndv,
    properties: props.filter(([k]) => !(k === 'ndv' && ndv != null)),
  }
}

/** Statistics files, newest snapshot first (files of expired snapshots last). */
export function statisticsRows(md: TableMetadata): StatisticsRow[] {
  const names = allColumnNames(md)
  const snap = (id: Int64) => md.snapshots?.find((s) => sameId(s['snapshot-id'], id))
  const parts = md['partition-statistics'] ?? []
  const rows = (md.statistics ?? []).map(
    (s): StatisticsRow => ({
      snapshotId: s['snapshot-id'],
      path: s['statistics-path'],
      size: s['file-size-in-bytes'],
      footerSize: s['file-footer-size-in-bytes'],
      keyMetadataLength: base64Length(s['key-metadata']),
      snapshot: snap(s['snapshot-id']),
      current: sameId(s['snapshot-id'], md['current-snapshot-id']),
      blobs: (s['blob-metadata'] ?? []).map((b) => blobRow(b, names)),
      partition: parts.find((p) => sameId(p['snapshot-id'], s['snapshot-id'])),
    }),
  )
  return rows.sort((a, b) => (b.snapshot?.['timestamp-ms'] ?? -1) - (a.snapshot?.['timestamp-ms'] ?? -1))
}

/** Partition statistics files, newest snapshot first. */
export function partitionStatisticsRows(md: TableMetadata): PartitionStatisticsRow[] {
  const snap = (id: Int64) => md.snapshots?.find((s) => sameId(s['snapshot-id'], id))
  return (md['partition-statistics'] ?? [])
    .map((p) => ({ snapshotId: p['snapshot-id'], path: p['statistics-path'], size: p['file-size-in-bytes'], snapshot: snap(p['snapshot-id']), current: sameId(p['snapshot-id'], md['current-snapshot-id']) }))
    .sort((a, b) => (b.snapshot?.['timestamp-ms'] ?? -1) - (a.snapshot?.['timestamp-ms'] ?? -1))
}

/**
 * Removes the statistics registered for a snapshot: the Puffin statistics
 * file (remove-statistics) and/or the partition statistics file
 * (remove-partition-statistics). The files stay in storage until table
 * maintenance removes unreferenced files; engines can recompute them.
 */
export function removeStatisticsChange(md: TableMetadata, id: TableIdentifier, snapshotId: Int64, which: { statistics: boolean; partition: boolean }): TableChange {
  const has = (list: { 'snapshot-id': Int64 }[] | undefined) => (list ?? []).some((s) => sameId(s['snapshot-id'], snapshotId))
  const updates: TableChange['updates'] = []
  if (which.statistics && has(md.statistics)) updates.push({ action: 'remove-statistics', 'snapshot-id': snapshotId })
  if (which.partition && has(md['partition-statistics'])) updates.push({ action: 'remove-partition-statistics', 'snapshot-id': snapshotId })
  if (!updates.length) throw new Error(`No statistics are registered for snapshot ${String(snapshotId)}`)
  const what = updates.length === 2 ? 'statistics and partition statistics' : updates[0].action === 'remove-statistics' ? 'statistics' : 'partition statistics'
  return {
    identifier: id,
    kind: `statistics:${String(snapshotId)}`,
    summary: `Remove ${what} of snapshot ${String(snapshotId)}`,
    requirements: [{ type: 'assert-table-uuid', uuid: md['table-uuid'] }],
    updates,
  }
}

// ---------------------------------------------------------------- encryption keys (v3)

export interface EncryptionKeyRow {
  keyId: string
  encryptedById?: string
  /** length of the encrypted key metadata; the content is never shown */
  metadataLength?: number
  /** property names only: values may be scheme-specific secrets */
  propertyKeys: string[]
  /** snapshots whose manifest list key metadata this key encrypts */
  snapshots: Int64[]
  /** keys this key wraps (their encrypted-by-id) */
  wraps: string[]
}

/** Encryption keys of the table metadata, with the snapshots that use them. */
export function encryptionKeyRows(md: TableMetadata): EncryptionKeyRow[] {
  const keys = md['encryption-keys'] ?? []
  return keys.map((k) => ({
    keyId: k['key-id'],
    encryptedById: k['encrypted-by-id'],
    metadataLength: base64Length(k['encrypted-key-metadata'] ?? k['key-metadata']),
    propertyKeys: Object.keys(k.properties ?? {}).sort(),
    snapshots: (md.snapshots ?? []).filter((s) => s['key-id'] === k['key-id']).map((s) => s['snapshot-id']),
    wraps: keys.filter((o) => o['encrypted-by-id'] === k['key-id']).map((o) => o['key-id']),
  }))
}

/** Snapshots that name a key-id the metadata does not list. */
export function snapshotsWithUnknownKey(md: TableMetadata): Snapshot[] {
  const known = new Set((md['encryption-keys'] ?? []).map((k) => k['key-id']))
  return (md.snapshots ?? []).filter((s) => s['key-id'] != null && !known.has(s['key-id']))
}

/** True when the table metadata carries any v3 encryption information. */
export function hasEncryptionMetadata(md: TableMetadata): boolean {
  return (md['encryption-keys']?.length ?? 0) > 0 || (md.snapshots ?? []).some((s) => s['key-id'] != null)
}
