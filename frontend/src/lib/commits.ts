/**
 * Builders that turn UI intents into Iceberg REST commits
 * (`requirements` + `updates`). Requirements capture the metadata the user was
 * looking at, so a concurrent change by someone else makes the commit fail
 * with 409 instead of silently overwriting it.
 */
import type { Int64 } from './json'
import type { NestedField, PartitionField, SortField, TableIdentifier, TableMetadata } from './iceberg'
import { currentSchema, fieldNames, fieldsWithDefaults, summaryNumber } from './iceberg'
import { formatNumber } from './format'
import { fieldExpression } from './sources'

export type Requirement = { type: string; [k: string]: unknown }
export type Update = { action: string; [k: string]: unknown }

/** What a change touches; at most one staged change per table and kind (properties merge). */
export type ChangeKind = 'properties' | 'schema' | 'spec' | 'sort' | 'format' | 'snapshots' | `ref:${string}` | `statistics:${string}`

export interface TableChange {
  identifier: TableIdentifier
  kind: ChangeKind
  summary: string
  requirements: Requirement[]
  updates: Update[]
}

const uuidReq = (md: TableMetadata): Requirement => ({ type: 'assert-table-uuid', uuid: md['table-uuid'] })

const maxOf = (xs: number[]) => xs.reduce((a, b) => Math.max(a, b), -1)

// ---------------------------------------------------------------- properties

export function propertiesChange(md: TableMetadata, id: TableIdentifier, updates: Record<string, string>, removals: string[]): TableChange {
  const u: Update[] = []
  if (Object.keys(updates).length) u.push({ action: 'set-properties', updates })
  if (removals.length) u.push({ action: 'remove-properties', removals })
  const parts = [Object.keys(updates).length && `set ${Object.keys(updates).join(', ')}`, removals.length && `remove ${removals.join(', ')}`].filter(Boolean)
  return { identifier: id, kind: 'properties', summary: `Properties: ${parts.join('; ')}`, requirements: [uuidReq(md)], updates: u }
}

// ---------------------------------------------------------------- schema

/**
 * Why the schema of this table cannot be evolved here, or null. AIStor does
 * not support column default values (initial-default / write-default), and a
 * new schema without them would silently drop the defaults the table has.
 */
export function schemaEvolutionBlocked(md: TableMetadata): string | null {
  const cur = currentSchema(md)
  const withDefaults = cur ? fieldsWithDefaults(cur) : []
  if (!withDefaults.length) return null
  return `The current schema has default values (${withDefaults.join(', ')}). AIStor does not support column default values, and evolving the schema here would drop them, so schema evolution is disabled for this table. Use an engine that supports Iceberg v3 defaults.`
}

/** `identifierIds` replaces the row-key fields; omitted, the current ones are kept. */
export function schemaChange(md: TableMetadata, id: TableIdentifier, fields: NestedField[], lastColumnId: number, summary: string, identifierIds?: number[]): TableChange {
  const blocked = schemaEvolutionBlocked(md)
  if (blocked) throw new Error(blocked)
  const cur = currentSchema(md)
  const nextId = maxOf(md.schemas.map((s) => s['schema-id'])) + 1
  const schema: Record<string, unknown> = { type: 'struct', 'schema-id': nextId, fields }
  const idents = identifierIds ?? cur?.['identifier-field-ids'] ?? []
  if (idents.length) schema['identifier-field-ids'] = idents
  return {
    identifier: id,
    kind: 'schema',
    summary,
    requirements: [
      uuidReq(md),
      { type: 'assert-current-schema-id', 'current-schema-id': md['current-schema-id'] },
      { type: 'assert-last-assigned-field-id', 'last-assigned-field-id': md['last-column-id'] },
    ],
    updates: [
      { action: 'add-schema', schema, 'last-column-id': Math.max(lastColumnId, md['last-column-id']) },
      { action: 'set-current-schema', 'schema-id': -1 },
    ],
  }
}

// ---------------------------------------------------------------- partitioning

export interface SpecFieldDraft {
  sourceId: number
  transform: string
  name: string
  /** field id kept from an existing spec field */
  fieldId?: number
}

/**
 * Assigns partition field ids: a (source, transform) pair already used by any
 * spec keeps its id (as Iceberg requires); new pairs get last-partition-id+1…
 */
export function assignPartitionFieldIds(md: TableMetadata, drafts: SpecFieldDraft[]): PartitionField[] {
  const known = new Map<string, number>()
  for (const s of md['partition-specs']) for (const f of s.fields) known.set(`${f['source-id']}|${f.transform}`, f['field-id'])
  let next = Math.max(md['last-partition-id'] ?? 999, ...md['partition-specs'].flatMap((s) => s.fields.map((f) => f['field-id'])), 999) + 1
  return drafts.map((d) => ({
    name: d.name,
    transform: d.transform,
    'source-id': d.sourceId,
    'field-id': d.fieldId ?? known.get(`${d.sourceId}|${d.transform}`) ?? next++,
  }))
}

export function specChange(md: TableMetadata, id: TableIdentifier, fields: PartitionField[]): TableChange {
  const names = fieldNames(currentSchema(md)!)
  const nextId = maxOf(md['partition-specs'].map((s) => s['spec-id'])) + 1
  const label = fields.length ? fields.map((f) => fieldExpression(f, (s) => names.get(s) ?? '?')).join(', ') : 'unpartitioned'
  const req: Requirement[] = [uuidReq(md), { type: 'assert-default-spec-id', 'default-spec-id': md['default-spec-id'] }]
  if (md['last-partition-id'] != null) req.push({ type: 'assert-last-assigned-partition-id', 'last-assigned-partition-id': md['last-partition-id'] })
  return {
    identifier: id,
    kind: 'spec',
    summary: `Partitioning → ${label}`,
    requirements: req,
    updates: [
      { action: 'add-spec', spec: { 'spec-id': nextId, fields } },
      { action: 'set-default-spec', 'spec-id': -1 },
    ],
  }
}

export function defaultPartitionName(transform: string, source: string): string {
  if (transform === 'identity') return source
  if (transform.startsWith('bucket')) return `${source}_bucket`
  if (transform.startsWith('truncate')) return `${source}_trunc`
  if (transform === 'void') return `${source}_null`
  return `${source}_${transform}`
}

/** Transforms applicable to a source column type. */
export function transformsFor(type: string): string[] {
  const temporal = /^(date|timestamp|timestamptz|timestamp_ns|timestamptz_ns)$/.test(type)
  const out = ['identity']
  if (/^(int|long|decimal|date|time|timestamp|string|uuid|fixed|binary)/.test(type)) out.push('bucket')
  if (/^(int|long|decimal|string|binary)/.test(type)) out.push('truncate')
  if (temporal) out.push('year', 'month', 'day')
  if (temporal && type !== 'date') out.push('hour')
  out.push('void')
  return out
}

// ---------------------------------------------------------------- sort order

export function sortChange(md: TableMetadata, id: TableIdentifier, fields: SortField[]): TableChange {
  const names = fieldNames(currentSchema(md)!)
  const nextId = Math.max(1, maxOf((md['sort-orders'] ?? []).map((o) => o['order-id'])) + 1)
  const label = fields.length ? fields.map((f) => `${fieldExpression(f, (s) => names.get(s) ?? '?')} ${f.direction}`).join(', ') : 'unsorted'
  return {
    identifier: id,
    kind: 'sort',
    summary: `Sort order → ${label}`,
    requirements: [uuidReq(md), { type: 'assert-default-sort-order-id', 'default-sort-order-id': md['default-sort-order-id'] ?? 0 }],
    updates: [
      { action: 'add-sort-order', 'sort-order': { 'order-id': fields.length ? nextId : 0, fields } },
      { action: 'set-default-sort-order', 'sort-order-id': -1 },
    ],
  }
}

// ---------------------------------------------------------------- snapshots & refs

export function rollbackChange(md: TableMetadata, id: TableIdentifier, snapshotId: Int64): TableChange {
  const main = md.refs?.main
  return {
    identifier: id,
    kind: 'ref:main',
    summary: `Roll back main to snapshot ${snapshotId}`,
    requirements: [uuidReq(md), { type: 'assert-ref-snapshot-id', ref: 'main', 'snapshot-id': main?.['snapshot-id'] ?? md['current-snapshot-id'] ?? null }],
    updates: [{ action: 'set-snapshot-ref', 'ref-name': 'main', type: 'branch', 'snapshot-id': snapshotId, ...retention(main) }],
  }
}

/**
 * Removes snapshots from the table's history. Every reference is asserted so a
 * concurrent commit that points a branch or tag at one of them conflicts.
 */
export function removeSnapshotsChange(md: TableMetadata, id: TableIdentifier, snapshotIds: Int64[]): TableChange {
  if (snapshotIds.length === 0) throw new Error('Select at least one snapshot')
  const refs = Object.entries(md.refs ?? {})
  const pinned = new Set(refs.map(([, r]) => String(r['snapshot-id'])))
  if (md['current-snapshot-id'] != null) pinned.add(String(md['current-snapshot-id']))
  const blocked = snapshotIds.filter((s) => pinned.has(String(s)))
  if (blocked.length) throw new Error(`Snapshot ${blocked.join(', ')} is referenced by a branch or tag`)
  return {
    identifier: id,
    kind: 'snapshots',
    summary: `Expire ${snapshotIds.length} snapshot${snapshotIds.length === 1 ? '' : 's'}`,
    requirements: [uuidReq(md), ...refs.map(([name, r]) => ({ type: 'assert-ref-snapshot-id', ref: name, 'snapshot-id': r['snapshot-id'] }))],
    updates: [{ action: 'remove-snapshots', 'snapshot-ids': snapshotIds }],
  }
}

export interface ExpirationPolicy {
  /** snapshots each branch keeps, however old */
  minSnapshotsToKeep: number
  /** older snapshots may be expired */
  maxSnapshotAgeHours: number
}

/**
 * Snapshots that a snapshot-expiration run with this policy removes, following
 * Iceberg's rules: every branch keeps its newest `min-snapshots-to-keep`
 * ancestors and any ancestor younger than the maximum age (a ref's own
 * retention overrides the policy); snapshots a branch or tag points at are
 * always kept; everything else older than the maximum age is expired.
 */
export function expirableSnapshots(md: TableMetadata, policy: ExpirationPolicy, now = Date.now()): Int64[] {
  const snaps = md.snapshots ?? []
  const byId = new Map(snaps.map((s) => [String(s['snapshot-id']), s]))
  const keep = new Set<string>()
  const heads = Object.values(md.refs ?? {})
  if (md['current-snapshot-id'] != null && !md.refs?.main) heads.push({ 'snapshot-id': md['current-snapshot-id'], type: 'branch' })
  for (const ref of heads) {
    keep.add(String(ref['snapshot-id']))
    if (ref.type !== 'branch') continue
    const min = ref['min-snapshots-to-keep'] ?? policy.minSnapshotsToKeep
    const cutoff = now - (ref['max-snapshot-age-ms'] ?? policy.maxSnapshotAgeHours * 3_600_000)
    let s = byId.get(String(ref['snapshot-id']))
    for (let n = 0; s; n++) {
      if (n >= min && s['timestamp-ms'] < cutoff) break
      keep.add(String(s['snapshot-id']))
      s = s['parent-snapshot-id'] != null ? byId.get(String(s['parent-snapshot-id'])) : undefined
    }
  }
  const cutoff = now - policy.maxSnapshotAgeHours * 3_600_000
  return snaps.filter((s) => !keep.has(String(s['snapshot-id'])) && s['timestamp-ms'] < cutoff).map((s) => s['snapshot-id'])
}

export interface RefRetention {
  'min-snapshots-to-keep'?: number
  'max-snapshot-age-ms'?: number
  'max-ref-age-ms'?: number
}

function retention(r?: RefRetention): RefRetention {
  const out: RefRetention = {}
  if (r?.['min-snapshots-to-keep'] != null) out['min-snapshots-to-keep'] = r['min-snapshots-to-keep']
  if (r?.['max-snapshot-age-ms'] != null) out['max-snapshot-age-ms'] = r['max-snapshot-age-ms']
  if (r?.['max-ref-age-ms'] != null) out['max-ref-age-ms'] = r['max-ref-age-ms']
  return out
}

export const REF_NAME_RE = /^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$/

export function createRefChange(md: TableMetadata, id: TableIdentifier, name: string, type: 'branch' | 'tag', snapshotId: Int64, r: RefRetention): TableChange {
  return {
    identifier: id,
    kind: `ref:${name}`,
    summary: `Create ${type} ${name} at ${snapshotId}`,
    requirements: [uuidReq(md), { type: 'assert-ref-snapshot-id', ref: name, 'snapshot-id': null }],
    updates: [{ action: 'set-snapshot-ref', 'ref-name': name, type, 'snapshot-id': snapshotId, ...retention(r) }],
  }
}

export function updateRefChange(md: TableMetadata, id: TableIdentifier, name: string, r: RefRetention): TableChange {
  const ref = md.refs?.[name]
  if (!ref) throw new Error(`unknown reference ${name}`)
  return {
    identifier: id,
    kind: `ref:${name}`,
    summary: `Update retention of ${name}`,
    requirements: [uuidReq(md), { type: 'assert-ref-snapshot-id', ref: name, 'snapshot-id': ref['snapshot-id'] }],
    updates: [{ action: 'set-snapshot-ref', 'ref-name': name, type: ref.type, 'snapshot-id': ref['snapshot-id'], ...retention(r) }],
  }
}

export function removeRefChange(md: TableMetadata, id: TableIdentifier, name: string): TableChange {
  const ref = md.refs?.[name]
  if (!ref) throw new Error(`unknown reference ${name}`)
  if (name === 'main') throw new Error('The main branch cannot be removed')
  return {
    identifier: id,
    kind: `ref:${name}`,
    summary: `Remove ${ref.type} ${name}`,
    requirements: [uuidReq(md), { type: 'assert-ref-snapshot-id', ref: name, 'snapshot-id': ref['snapshot-id'] }],
    updates: [{ action: 'remove-snapshot-ref', 'ref-name': name }],
  }
}

/** Format upgrades the UI offers: v1 → v2, v1 → v3 and v2 → v3. */
export function canUpgradeFormat(from: number, to: number): boolean {
  return (from === 1 && (to === 2 || to === 3)) || (from === 2 && to === 3)
}

export function upgradeFormatChange(md: TableMetadata, id: TableIdentifier, version: number): TableChange {
  if (version <= md['format-version']) throw new Error('Format version can only be upgraded')
  if (!canUpgradeFormat(md['format-version'], version)) throw new Error(`Upgrading from format v${md['format-version']} to v${version} is not supported`)
  return { identifier: id, kind: 'format', summary: `Upgrade format v${md['format-version']} → v${version}`, requirements: [uuidReq(md)], updates: [{ action: 'upgrade-format-version', 'format-version': version }] }
}

/** One-line caution shown before any upgrade to v3. */
export const V3_COMPATIBILITY_NOTE =
  'Before upgrading, check that AIStor and every engine that reads or writes these tables support Iceberg v3: engines limited to v2 can no longer write them and may fail to read them.'

/** What the Iceberg spec requires of writers for position delete files that exist when a table becomes v3. */
export const POSITION_DELETES_IN_V3 =
  'Existing position delete files stay valid after the upgrade, but writers must not add new ones to a v3 table: they write deletion vectors and must merge the position deletes of a data file into its deletion vector when they create one. Position delete files that cover several data files stay until all their deletes are replaced by deletion vectors.'

export interface UpgradePreflight {
  /** branches whose head snapshot has position deletes, with the record count */
  positionDeletes: { ref: string; records: number }[]
  /** branches whose head has delete files of a kind the summary does not record */
  unknownDeletes: string[]
}

/**
 * Checks before upgrading a table to v3, from the snapshot summaries of its
 * branch heads (so no manifest has to be read): a v1/v2 table's position
 * deletes are all position delete files, which v3 treats specially.
 */
export function upgradePreflight(md: TableMetadata, target: number): UpgradePreflight {
  const out: UpgradePreflight = { positionDeletes: [], unknownDeletes: [] }
  if (target < 3 || md['format-version'] >= 3) return out
  const branches = Object.entries(md.refs ?? {}).filter(([, r]) => r.type === 'branch')
  const heads = branches.length ? branches.map(([name, r]) => [name, r['snapshot-id']] as const) : md['current-snapshot-id'] != null ? [['main', md['current-snapshot-id']] as const] : []
  for (const [ref, sid] of heads) {
    const snap = md.snapshots?.find((s) => String(s['snapshot-id']) === String(sid))
    const pos = summaryNumber(snap, 'total-position-deletes')
    if (pos != null && pos > 0) out.positionDeletes.push({ ref, records: pos })
    else if (pos == null && (summaryNumber(snap, 'total-delete-files') ?? 0) > 0) out.unknownDeletes.push(ref)
  }
  return out
}

/** A one-line description of a preflight finding, or null when there is none. */
export function preflightSummary(p: UpgradePreflight): string | null {
  const parts = [
    ...p.positionDeletes.map((x) => `${x.ref}: ${formatNumber(x.records)} position deletes`),
    ...p.unknownDeletes.map((ref) => `${ref}: delete files of unrecorded kind`),
  ]
  return parts.length ? parts.join(' · ') : null
}

// ---------------------------------------------------------------- change sets

const reqKey = (r: Requirement) => `${r.type}|${String(r.ref ?? '')}`
const sameTable = (a: TableIdentifier, b: TableIdentifier) => a.name === b.name && a.namespace.join('\u001f') === b.namespace.join('\u001f')

/**
 * Adds a change to a change set. Property changes to the same table merge;
 * any other kind may be staged once per table (a second schema change built
 * from the same base would silently drop the first one).
 */
export function stageChange(set: TableChange[], change: TableChange): TableChange[] {
  const existing = set.findIndex((c) => sameTable(c.identifier, change.identifier) && c.kind === change.kind)
  if (existing === -1) return [...set, change]
  if (change.kind !== 'properties') throw new Error(`A ${change.kind.startsWith('ref:') ? 'change to this reference' : `${change.kind} change`} is already staged for ${change.identifier.name}. Apply or discard it first.`)
  const prev = set[existing]
  const merged: TableChange = {
    ...prev,
    summary: `${prev.summary}; ${change.summary.replace(/^Properties: /, '')}`,
    requirements: [...prev.requirements, ...change.requirements.filter((r) => !prev.requirements.some((p) => reqKey(p) === reqKey(r)))],
    updates: [...prev.updates, ...change.updates],
  }
  return set.map((c, i) => (i === existing ? merged : c))
}

/** Transaction body: changes to the same table keep their order; requirements are deduplicated per table. */
export function toTransaction(set: TableChange[]) {
  return {
    'table-changes': set.map((c) => ({ identifier: c.identifier, requirements: c.requirements, updates: c.updates })),
  }
}
