/**
 * Apache Iceberg metadata types (REST catalog LoadTable / LoadView) and
 * pure helpers used by the table and view pages.
 */
import { formatNumber } from './format'
import type { Int64 } from './json'

export type IcebergType = string | StructType | ListType | MapType

export interface NestedField {
  id: number
  name: string
  type: IcebergType
  required: boolean
  doc?: string
  'initial-default'?: unknown
  'write-default'?: unknown
}

export interface StructType {
  type: 'struct'
  fields: NestedField[]
}
export interface ListType {
  type: 'list'
  'element-id': number
  element: IcebergType
  'element-required': boolean
}
export interface MapType {
  type: 'map'
  'key-id': number
  key: IcebergType
  'value-id': number
  value: IcebergType
  'value-required': boolean
}

export interface Schema extends StructType {
  'schema-id': number
  'identifier-field-ids'?: number[]
}

export interface PartitionField {
  name: string
  transform: string
  /** absent on a v3 multi-argument transform, which writes `source-ids` instead */
  'source-id'?: number
  /** v3 multi-argument transforms: the source columns, in argument order */
  'source-ids'?: number[]
  'field-id': number
}
export interface PartitionSpec {
  'spec-id': number
  fields: PartitionField[]
}

export interface SortField {
  transform: string
  /** absent on a v3 multi-argument transform, which writes `source-ids` instead */
  'source-id'?: number
  /** v3 multi-argument transforms: the source columns, in argument order */
  'source-ids'?: number[]
  direction: 'asc' | 'desc'
  'null-order': 'nulls-first' | 'nulls-last'
}
export interface SortOrder {
  'order-id': number
  fields: SortField[]
}

export interface Snapshot {
  'snapshot-id': Int64
  'parent-snapshot-id'?: Int64
  'sequence-number'?: number
  'timestamp-ms': number
  'manifest-list'?: string
  'schema-id'?: number
  summary: { operation: string; [k: string]: string }
  /** v3 row lineage: the first _row_id assigned in this snapshot (absent on snapshots written before a v3 upgrade) */
  'first-row-id'?: number
  /** v3 row lineage: upper bound of the rows assigned row ids in this snapshot */
  'added-rows'?: number
  /** v3 encryption: id of the `encryption-keys` entry that encrypts the manifest list key metadata */
  'key-id'?: string
}

export interface SnapshotRef {
  'snapshot-id': Int64
  type: 'branch' | 'tag'
  'min-snapshots-to-keep'?: number
  'max-snapshot-age-ms'?: number
  'max-ref-age-ms'?: number
}

export interface TableMetadata {
  'format-version': number
  'table-uuid': string
  location: string
  'last-sequence-number'?: number
  /** v3 row lineage: higher than every assigned _row_id; the next snapshot's first-row-id */
  'next-row-id'?: number
  'last-updated-ms': number
  'last-column-id': number
  'current-schema-id': number
  schemas: Schema[]
  'default-spec-id': number
  'partition-specs': PartitionSpec[]
  'last-partition-id'?: number
  'default-sort-order-id'?: number
  'sort-orders'?: SortOrder[]
  properties?: Record<string, string>
  'current-snapshot-id'?: Int64 | null
  snapshots?: Snapshot[]
  refs?: Record<string, SnapshotRef>
  'snapshot-log'?: { 'snapshot-id': Int64; 'timestamp-ms': number }[]
  'metadata-log'?: { 'metadata-file': string; 'timestamp-ms': number }[]
  statistics?: StatisticsFile[]
  'partition-statistics'?: PartitionStatisticsFile[]
  /** v3: keys used for table encryption */
  'encryption-keys'?: EncryptionKey[]
}

/** Blob of a Puffin statistics file, as listed in table metadata `blob-metadata`. */
export interface BlobMetadata {
  /** e.g. apache-datasketches-theta-v1 */
  type: string
  'snapshot-id': Int64
  'sequence-number': number
  /** field ids the statistic was computed on, in order */
  fields: number[]
  /** e.g. ndv for theta sketches */
  properties?: Record<string, string>
}

/** Table metadata `statistics` entry: a Puffin file of statistics for one snapshot. */
export interface StatisticsFile {
  'snapshot-id': Int64
  'statistics-path': string
  'file-size-in-bytes': number
  /** the whole footer, not only its payload */
  'file-footer-size-in-bytes': number
  /** base64 encryption key metadata; opaque */
  'key-metadata'?: string
  'blob-metadata': BlobMetadata[]
}

/** Table metadata `partition-statistics` entry (at most one per snapshot). */
export interface PartitionStatisticsFile {
  'snapshot-id': Int64
  'statistics-path': string
  'file-size-in-bytes': number
}

/** Table metadata `encryption-keys` entry (v3). The key metadata is encrypted and opaque. */
export interface EncryptionKey {
  'key-id': string
  /** base64; encrypted key and metadata */
  'encrypted-key-metadata'?: string
  /** the spec's JSON example spells the field `key-metadata` */
  'key-metadata'?: string
  'encrypted-by-id'?: string
  properties?: Record<string, string>
}

export interface LoadTableResult {
  'metadata-location'?: string | null
  metadata: TableMetadata
  config?: Record<string, string>
}

export interface ViewRepresentation {
  type: 'sql'
  sql: string
  dialect: string
}
export interface ViewVersion {
  'version-id': number
  'timestamp-ms': number
  'schema-id': number
  summary?: Record<string, string>
  representations: ViewRepresentation[]
  'default-catalog'?: string
  'default-namespace'?: string[]
}
export interface ViewMetadata {
  'view-uuid': string
  'format-version': number
  location: string
  'current-version-id': number
  versions: ViewVersion[]
  'version-log'?: { 'version-id': number; 'timestamp-ms': number }[]
  schemas: Schema[]
  properties?: Record<string, string>
}
export interface LoadViewResult {
  'metadata-location'?: string
  metadata: ViewMetadata
}

export interface TableIdentifier {
  namespace: string[]
  name: string
}

// ---------------------------------------------------------------- types

export function isNested(t: IcebergType): t is StructType | ListType | MapType {
  return typeof t === 'object' && t !== null
}

/** Compact, human-readable type string, e.g. list<struct<3 fields>>. */
export function typeLabel(t: IcebergType): string {
  if (typeof t === 'string') return t
  switch (t.type) {
    case 'struct':
      return `struct<${t.fields.length} field${t.fields.length === 1 ? '' : 's'}>`
    case 'list':
      return `list<${typeLabel(t.element)}>`
    case 'map':
      return `map<${typeLabel(t.key)}, ${typeLabel(t.value)}>`
  }
}

/** Full type signature used for comparing fields across schema versions. */
export function typeSignature(t: IcebergType): string {
  if (typeof t === 'string') return t
  switch (t.type) {
    case 'struct':
      return `struct<${t.fields.map((f) => `${f.id}:${f.name}:${f.required ? '!' : '?'}${typeSignature(f.type)}`).join(',')}>`
    case 'list':
      return `list<${t['element-required'] ? '!' : '?'}${typeSignature(t.element)}>`
    case 'map':
      return `map<${typeSignature(t.key)},${t['value-required'] ? '!' : '?'}${typeSignature(t.value)}>`
  }
}

export type TypeFamily = 'numeric' | 'string' | 'temporal' | 'boolean' | 'binary' | 'nested' | 'other'

export function typeFamily(t: IcebergType): TypeFamily {
  if (typeof t !== 'string') return 'nested'
  if (/^(int|long|float|double|decimal)/.test(t)) return 'numeric'
  if (/^(string|uuid)/.test(t)) return 'string'
  if (/^(date|time|timestamp)/.test(t)) return 'temporal'
  if (t === 'boolean') return 'boolean'
  if (/^(binary|fixed)/.test(t)) return 'binary'
  return 'other'
}

/** A flattened view of a (possibly nested) field for tree-table rendering. */
export interface FlatField {
  id: number
  path: string[]
  name: string
  type: IcebergType
  required: boolean
  doc?: string
  depth: number
  hasChildren: boolean
  /** label for synthetic list/map members */
  role?: 'element' | 'key' | 'value'
}

function childrenOf(t: IcebergType, path: string[], depth: number): FlatField[] {
  if (typeof t === 'string') return []
  if (t.type === 'struct') return t.fields.flatMap((f) => flattenField(f, path, depth))
  if (t.type === 'list') {
    const el: FlatField = { id: t['element-id'], path: [...path, 'element'], name: 'element', type: t.element, required: t['element-required'], depth, hasChildren: isNested(t.element), role: 'element' }
    return [el, ...childrenOf(t.element, el.path, depth + 1)]
  }
  const key: FlatField = { id: t['key-id'], path: [...path, 'key'], name: 'key', type: t.key, required: true, depth, hasChildren: isNested(t.key), role: 'key' }
  const value: FlatField = { id: t['value-id'], path: [...path, 'value'], name: 'value', type: t.value, required: t['value-required'], depth, hasChildren: isNested(t.value), role: 'value' }
  return [key, ...childrenOf(t.key, key.path, depth + 1), value, ...childrenOf(t.value, value.path, depth + 1)]
}

function flattenField(f: NestedField, parent: string[], depth: number): FlatField[] {
  const path = [...parent, f.name]
  const self: FlatField = { id: f.id, path, name: f.name, type: f.type, required: f.required, doc: f.doc, depth, hasChildren: isNested(f.type) }
  return [self, ...childrenOf(f.type, path, depth + 1)]
}

export function flattenSchema(s: StructType): FlatField[] {
  return s.fields.flatMap((f) => flattenField(f, [], 0))
}

/**
 * Dotted paths of the fields (nested ones included) that have an Iceberg v3
 * `initial-default` or `write-default`, e.g. in a registered table.
 */
export function fieldsWithDefaults(s: StructType): string[] {
  const out: string[] = []
  const walkType = (t: IcebergType, path: string) => {
    if (typeof t === 'string') return
    if (t.type === 'struct') walkFields(t.fields, path)
    else if (t.type === 'list') walkType(t.element, `${path}.element`)
    else {
      walkType(t.key, `${path}.key`)
      walkType(t.value, `${path}.value`)
    }
  }
  const walkFields = (fs: NestedField[], prefix: string) => {
    for (const f of fs) {
      const path = prefix ? `${prefix}.${f.name}` : f.name
      // A null default is the same as none, so dropping it changes nothing.
      if (f['initial-default'] != null || f['write-default'] != null) out.push(path)
      walkType(f.type, path)
    }
  }
  walkFields(s.fields, '')
  return out
}

/** Maps field id → dotted column name for the given schema. */
export function fieldNames(s: StructType): Map<number, string> {
  return new Map(flattenSchema(s).map((f) => [f.id, f.path.join('.')]))
}

// ---------------------------------------------------------------- schema diff

export type FieldChange =
  | { kind: 'added'; field: FlatField }
  | { kind: 'removed'; field: FlatField }
  | { kind: 'renamed'; from: FlatField; to: FlatField }
  | { kind: 'type'; from: FlatField; to: FlatField }
  | { kind: 'nullability'; from: FlatField; to: FlatField }
  | { kind: 'doc'; from: FlatField; to: FlatField }

/** Compares two schema versions by field id (Iceberg's identity for columns). */
export function diffSchemas(prev: StructType, next: StructType): FieldChange[] {
  const a = new Map(flattenSchema(prev).map((f) => [f.id, f]))
  const b = new Map(flattenSchema(next).map((f) => [f.id, f]))
  const out: FieldChange[] = []
  for (const [id, f] of b) {
    const old = a.get(id)
    if (!old) {
      out.push({ kind: 'added', field: f })
      continue
    }
    if (old.name !== f.name) out.push({ kind: 'renamed', from: old, to: f })
    const ta = typeof old.type === 'string' ? old.type : old.type.type
    const tb = typeof f.type === 'string' ? f.type : f.type.type
    if (ta !== tb) out.push({ kind: 'type', from: old, to: f })
    if (old.required !== f.required) out.push({ kind: 'nullability', from: old, to: f })
    if ((old.doc ?? '') !== (f.doc ?? '')) out.push({ kind: 'doc', from: old, to: f })
  }
  for (const [id, f] of a) if (!b.has(id)) out.push({ kind: 'removed', field: f })
  return out
}

// ---------------------------------------------------------------- partitioning

export function transformLabel(transform: string, source: string): string {
  if (transform === 'identity') return source
  const m = /^(bucket|truncate)\[(\d+)\]$/.exec(transform)
  if (m) return `${m[1]}(${m[2]}, ${source})`
  return `${transform}(${source})`
}

// ---------------------------------------------------------------- snapshots

export function summaryNumber(s: Snapshot | undefined, key: string): number | undefined {
  const v = s?.summary?.[key]
  if (v == null) return undefined
  const n = Number(v)
  return Number.isFinite(n) ? n : undefined
}

const plural = (n: number, one: string, many = `${one}s`) => `${formatNumber(n)} ${n === 1 ? one : many}`

/**
 * Row-level delete counters of a snapshot summary, for display next to the
 * record counters: delete records added or removed (position deletes include
 * deletion vectors' rows, as engines write them) and delete files, with the
 * deletion vectors among them. Zero and absent counters are left out.
 */
export function snapshotDeleteCounters(s: Snapshot): { key: string; text: string; removed: boolean }[] {
  const n = (k: string) => summaryNumber(s, k) ?? 0
  const out: { key: string; text: string; removed: boolean }[] = []
  const records = (k: string, sign: string, what: string, removed: boolean) => {
    if (n(k) > 0) out.push({ key: k, text: `${sign}${plural(n(k), what)}`, removed })
  }
  records('added-position-deletes', '+', 'position delete', false)
  records('removed-position-deletes', '−', 'position delete', true)
  records('added-equality-deletes', '+', 'equality delete', false)
  records('removed-equality-deletes', '−', 'equality delete', true)
  const files = (prefix: 'added' | 'removed') => {
    const dvs = n(`${prefix}-dvs`)
    // Older writers omit added-delete-files; fall back to its parts.
    const total = n(`${prefix}-delete-files`) || n(`${prefix}-position-delete-files`) + n(`${prefix}-equality-delete-files`) + dvs
    if (total > 0) out.push({ key: `${prefix}-delete-files`, text: `${plural(total, 'delete file')} ${prefix}${dvs > 0 ? ` (${plural(dvs, 'deletion vector')})` : ''}`, removed: prefix === 'removed' })
  }
  files('added')
  files('removed')
  return out
}

export function currentSnapshot(md: TableMetadata): Snapshot | undefined {
  const id = md['current-snapshot-id']
  if (id == null || id === '-1') return undefined
  return md.snapshots?.find((s) => s['snapshot-id'] === id)
}

export function currentSchema(md: TableMetadata): Schema | undefined {
  return md.schemas.find((s) => s['schema-id'] === md['current-schema-id']) ?? md.schemas[md.schemas.length - 1]
}

/** A point in table history the UI can show: a branch, a tag or a single snapshot. */
export interface TableView {
  /** `ref:<name>` or `snap:<id>`; empty for the current state of main */
  at: string
  label: string
  kind: 'current' | 'branch' | 'tag' | 'snapshot'
  snapshot?: Snapshot
  schema?: Schema
}

/**
 * Resolves a time-travel selector. As in Iceberg readers, a branch is read with
 * the table's current schema, while a tag or snapshot uses the schema that was
 * current when the snapshot was written. Unknown selectors fall back to current.
 */
export function resolveView(md: TableMetadata, at: string | null | undefined): TableView {
  const current: TableView = { at: '', label: 'main', kind: 'current', snapshot: currentSnapshot(md), schema: currentSchema(md) }
  if (!at) return current
  const byId = (id: Int64) => md.snapshots?.find((s) => String(s['snapshot-id']) === String(id))
  const schemaOf = (s?: Snapshot) => (s?.['schema-id'] != null ? md.schemas.find((x) => x['schema-id'] === s['schema-id']) : undefined) ?? currentSchema(md)
  if (at.startsWith('ref:')) {
    const name = at.slice(4)
    const ref = md.refs?.[name]
    if (!ref) return current
    const snap = byId(ref['snapshot-id'])
    if (name === 'main' && String(ref['snapshot-id']) === String(md['current-snapshot-id'])) return current
    return { at, label: name, kind: ref.type, snapshot: snap, schema: ref.type === 'branch' ? currentSchema(md) : schemaOf(snap) }
  }
  if (at.startsWith('snap:')) {
    const snap = byId(at.slice(5))
    if (!snap) return current
    if (String(snap['snapshot-id']) === String(md['current-snapshot-id'])) return current
    return { at, label: `snapshot ${shortId(snap['snapshot-id'])}`, kind: 'snapshot', snapshot: snap, schema: schemaOf(snap) }
  }
  return current
}

/** Snapshots newest first, each annotated with the refs pointing at it. */
export function snapshotTimeline(md: TableMetadata) {
  const refsBySnap = new Map<string, { name: string; ref: SnapshotRef }[]>()
  for (const [name, ref] of Object.entries(md.refs ?? {})) {
    const k = String(ref['snapshot-id'])
    refsBySnap.set(k, [...(refsBySnap.get(k) ?? []), { name, ref }])
  }
  return [...(md.snapshots ?? [])]
    .sort((x, y) => y['timestamp-ms'] - x['timestamp-ms'])
    .map((s) => ({ snapshot: s, refs: refsBySnap.get(String(s['snapshot-id'])) ?? [] }))
}

export function shortId(id: Int64 | number | undefined | null): string {
  if (id == null) return '—'
  const s = String(id)
  return s.length > 10 ? `${s.slice(0, 4)}…${s.slice(-4)}` : s
}

// ---------------------------------------------------------------- views

export function currentViewVersion(md: ViewMetadata): ViewVersion | undefined {
  return md.versions.find((v) => v['version-id'] === md['current-version-id'])
}

export interface FieldEvent {
  schemaId: number
  kind: 'added' | 'renamed' | 'type' | 'nullability' | 'doc' | 'dropped' | 'restored'
  detail: string
}

/** History of one field id across schema versions (oldest first). */
export function fieldHistory(schemas: Schema[], id: number): FieldEvent[] {
  const ordered = [...schemas].sort((a, b) => a['schema-id'] - b['schema-id'])
  const out: FieldEvent[] = []
  let prev: FlatField | undefined
  let seen = false
  for (const s of ordered) {
    const f = flattenSchema(s).find((x) => x.id === id)
    const sid = s['schema-id']
    if (!f) {
      if (prev) out.push({ schemaId: sid, kind: 'dropped', detail: `dropped ${prev.path.join('.')}` })
      prev = undefined
      continue
    }
    if (!prev) {
      out.push({ schemaId: sid, kind: seen ? 'restored' : 'added', detail: `${f.path.join('.')} ${typeLabel(f.type)}${f.required ? ' required' : ''}` })
    } else {
      if (prev.path.join('.') !== f.path.join('.')) out.push({ schemaId: sid, kind: 'renamed', detail: `${prev.path.join('.')} → ${f.path.join('.')}` })
      if (typeSignature(prev.type) !== typeSignature(f.type)) out.push({ schemaId: sid, kind: 'type', detail: `${typeLabel(prev.type)} → ${typeLabel(f.type)}` })
      if (prev.required !== f.required) out.push({ schemaId: sid, kind: 'nullability', detail: f.required ? 'made required' : 'made optional' })
      if ((prev.doc ?? '') !== (f.doc ?? '')) out.push({ schemaId: sid, kind: 'doc', detail: f.doc ? 'description changed' : 'description removed' })
    }
    seen = true
    prev = f
  }
  return out
}
