/**
 * Builders that turn UI intents into Iceberg REST commits
 * (`requirements` + `updates`). Requirements capture the metadata the user was
 * looking at, so a concurrent change by someone else makes the commit fail
 * with 409 instead of silently overwriting it.
 */
import type { Int64 } from './json'
import type { NestedField, PartitionField, SortField, TableIdentifier, TableMetadata, ViewMetadata } from './iceberg'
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

// Ancestry follows parent-snapshot-id, as Iceberg's SnapshotUtil does. An
// expired parent ends the walk: what lies beyond it is unknown.

/** Ids of a snapshot and its known ancestors, newest first. */
export function ancestorIds(md: TableMetadata, snapshotId: Int64 | null | undefined): string[] {
  const byId = new Map((md.snapshots ?? []).map((s) => [String(s['snapshot-id']), s]))
  const out: string[] = []
  const seen = new Set<string>()
  let s = snapshotId != null ? byId.get(String(snapshotId)) : undefined
  while (s && !seen.has(String(s['snapshot-id']))) {
    seen.add(String(s['snapshot-id']))
    out.push(String(s['snapshot-id']))
    s = s['parent-snapshot-id'] != null ? byId.get(String(s['parent-snapshot-id'])) : undefined
  }
  return out
}

/** True when `ancestor` is `of` itself or one of its ancestors. */
export function isAncestorOf(md: TableMetadata, ancestor: Int64, of: Int64 | null | undefined): boolean {
  return ancestorIds(md, of).includes(String(ancestor))
}

/** How a snapshot relates to a branch head: the head itself, older on its line, newer on its line, or on another line. */
export type Lineage = 'same' | 'ancestor' | 'descendant' | 'unrelated'

export function lineage(md: TableMetadata, snapshotId: Int64, head: Int64 | null | undefined): Lineage {
  if (head == null) return 'unrelated'
  if (String(head) === String(snapshotId)) return 'same'
  if (isAncestorOf(md, snapshotId, head)) return 'ancestor'
  if (isAncestorOf(md, head, snapshotId)) return 'descendant'
  return 'unrelated'
}

/** current-snapshot-id, or null when there is none (writers use -1 for "no snapshot"). */
function currentSnapshotId(md: TableMetadata): Int64 | null {
  const cur = md['current-snapshot-id']
  return cur == null || String(cur) === '-1' ? null : cur
}

/** The snapshot a branch points at (main falls back to current-snapshot-id for tables without refs). */
export function branchHead(md: TableMetadata, branch: string): Int64 | null {
  const ref = md.refs?.[branch]
  if (ref) return ref.type === 'branch' ? ref['snapshot-id'] : null
  return branch === 'main' ? currentSnapshotId(md) : null
}

/** Branches of the table, main first (main included whenever the table has a current snapshot). */
export function branchNames(md: TableMetadata): string[] {
  const names = Object.entries(md.refs ?? {})
    .filter(([, r]) => r.type === 'branch')
    .map(([n]) => n)
  if (!names.includes('main') && currentSnapshotId(md) != null) names.push('main')
  return names.sort((a, b) => (a === 'main' ? -1 : b === 'main' ? 1 : a.localeCompare(b)))
}

/**
 * Points a branch at an existing snapshot (set-snapshot-ref), keeping its
 * retention. The requirement asserts the head the user saw, so a concurrent
 * commit to the branch fails with 409 instead of being discarded.
 */
function moveRef(md: TableMetadata, id: TableIdentifier, branch: string, snapshotId: Int64, summary: string): TableChange {
  if (!md.snapshots?.some((s) => String(s['snapshot-id']) === String(snapshotId))) throw new Error(`Snapshot ${snapshotId} does not exist`)
  const ref = md.refs?.[branch]
  if (ref && ref.type !== 'branch') throw new Error(`${branch} is a tag; only branches can be moved`)
  const head = branchHead(md, branch)
  if (head == null && branch !== 'main') throw new Error(`unknown branch ${branch}`)
  if (head != null && String(head) === String(snapshotId)) throw new Error(`${branch} already points at snapshot ${snapshotId}`)
  return {
    identifier: id,
    kind: `ref:${branch}`,
    summary,
    requirements: [uuidReq(md), { type: 'assert-ref-snapshot-id', ref: branch, 'snapshot-id': head }],
    updates: [{ action: 'set-snapshot-ref', 'ref-name': branch, type: 'branch', 'snapshot-id': snapshotId, ...retention(ref) }],
  }
}

/**
 * Iceberg rollback: points main at an ancestor of its current snapshot. The
 * newer snapshots stay in the history (no longer on main) until they expire.
 */
export function rollbackChange(md: TableMetadata, id: TableIdentifier, snapshotId: Int64): TableChange {
  if (lineage(md, snapshotId, branchHead(md, 'main')) !== 'ancestor') {
    throw new Error(`Snapshot ${snapshotId} is not an ancestor of the current snapshot, so main cannot be rolled back to it. Set it as the current snapshot instead.`)
  }
  return moveRef(md, id, 'main', snapshotId, `Roll back main to snapshot ${snapshotId}`)
}

/** Makes any other snapshot current (Iceberg's setCurrentSnapshot), including one that is not an ancestor of the current one. */
export function setCurrentSnapshotChange(md: TableMetadata, id: TableIdentifier, snapshotId: Int64): TableChange {
  return moveRef(md, id, 'main', snapshotId, `Set current snapshot of main to ${snapshotId}`)
}

/** Points any branch at any existing snapshot. */
export function moveBranchChange(md: TableMetadata, id: TableIdentifier, branch: string, snapshotId: Int64): TableChange {
  return moveRef(md, id, branch, snapshotId, `Move branch ${branch} to snapshot ${snapshotId}`)
}

function refSnapshot(md: TableMetadata, name: string): Int64 | null {
  return md.refs?.[name]?.['snapshot-id'] ?? (name === 'main' ? currentSnapshotId(md) : null)
}

/**
 * Why `branch` cannot be fast-forwarded to `target` (a branch or tag), or
 * null. A fast-forward is only possible when the target's snapshot descends
 * from the branch head, so no commit of the branch is left behind.
 */
export function fastForwardBlocked(md: TableMetadata, branch: string, target: string): string | null {
  const head = branchHead(md, branch)
  const to = refSnapshot(md, target)
  if (head == null) return `${branch} is not a branch`
  if (to == null) return `${target} does not exist`
  switch (lineage(md, to, head)) {
    case 'same':
      return `${branch} already points at the snapshot of ${target}`
    case 'descendant':
      return null
    case 'ancestor':
      return `${target} is behind ${branch}: its snapshot is an ancestor of ${branch}'s head, so moving ${branch} there would be a rollback`
    default:
      return `${branch} and ${target} have diverged: ${branch}'s head is not an ancestor of ${target}'s snapshot, so the commits on ${branch} would be left behind`
  }
}

/** Fast-forwards a branch to the snapshot of another reference that descends from its head. */
export function fastForwardChange(md: TableMetadata, id: TableIdentifier, branch: string, target: string): TableChange {
  const blocked = fastForwardBlocked(md, branch, target)
  if (blocked) throw new Error(`Cannot fast-forward ${branch} to ${target}: ${blocked}`)
  const to = refSnapshot(md, target)!
  return moveRef(md, id, branch, to, `Fast-forward ${branch} to ${target} (${to})`)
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

// ---------------------------------------------------------------- metadata hygiene

/**
 * Asserts every branch head, as Iceberg's UpdateRequirements does for
 * remove-schemas and remove-partition-specs: a snapshot committed meanwhile
 * may use a schema or spec that this change considered unused.
 */
function branchAsserts(md: TableMetadata): Requirement[] {
  return branchNames(md).map((b) => ({ type: 'assert-ref-snapshot-id', ref: b, 'snapshot-id': branchHead(md, b) }))
}

export interface UnusedSchemas {
  /** schemas that are neither current nor the schema of any snapshot */
  ids: number[]
  /** why no schema can be offered for removal, when the metadata cannot tell */
  blocked?: string
}

/**
 * Schemas that can be removed: not the current schema and not the schema-id
 * of any snapshot in the metadata. Snapshots that do not record a schema-id
 * (written by old v1 writers) could use any older schema, so then none is offered.
 */
export function unusedSchemas(md: TableMetadata): UnusedSchemas {
  const snaps = md.snapshots ?? []
  const unknown = snaps.filter((s) => s['schema-id'] == null)
  if (unknown.length) {
    return { ids: [], blocked: `${unknown.length} snapshot${unknown.length === 1 ? ' does' : 's do'} not record which schema ${unknown.length === 1 ? 'it was' : 'they were'} written with, so no schema can safely be considered unused.` }
  }
  const used = new Set(snaps.map((s) => s['schema-id']!))
  used.add(md['current-schema-id'])
  return { ids: md.schemas.map((s) => s['schema-id']).filter((i) => !used.has(i)).sort((a, b) => a - b) }
}

export function removeSchemasChange(md: TableMetadata, id: TableIdentifier, schemaIds: number[]): TableChange {
  if (schemaIds.length === 0) throw new Error('Select at least one schema')
  const unused = new Set(unusedSchemas(md).ids)
  const bad = schemaIds.filter((i) => !unused.has(i))
  if (bad.length) throw new Error(`Schema ${bad.join(', ')} is current, used by a snapshot or unknown`)
  const ids = [...schemaIds].sort((a, b) => a - b)
  return {
    identifier: id,
    kind: 'schema',
    summary: `Remove unused schema${ids.length === 1 ? '' : 's'} ${ids.join(', ')}`,
    requirements: [uuidReq(md), { type: 'assert-current-schema-id', 'current-schema-id': md['current-schema-id'] }, ...branchAsserts(md)],
    updates: [{ action: 'remove-schemas', 'schema-ids': ids }],
  }
}

/**
 * Whether the partition specs of a table can be checked from the manifest
 * lists alone: every snapshot needs one (v1 snapshots may embed their
 * manifests instead), and checking reads one manifest list per snapshot.
 */
export function specUsageBlocked(md: TableMetadata, maxSnapshots: number): string | null {
  const snaps = md.snapshots ?? []
  const embedded = snaps.filter((s) => !s['manifest-list']).length
  if (embedded) return `${embedded} snapshot${embedded === 1 ? ' has' : 's have'} no manifest list (old v1 metadata), so the partition specs in use cannot be determined here.`
  if (snaps.length > maxSnapshots) return `Checking would read the manifests of all ${snaps.length} snapshots (at most ${maxSnapshots} here). Expire old snapshots first, or use an engine's RemoveUnusedSpecs action.`
  return null
}

/**
 * Partition specs that can be removed: not the default spec and not the spec
 * of any manifest of any snapshot (`usedSpecIds`, read from the manifest
 * lists of every snapshot in the metadata).
 */
export function unusedSpecs(md: TableMetadata, usedSpecIds: Iterable<number>): number[] {
  const used = new Set(usedSpecIds)
  used.add(md['default-spec-id'])
  return md['partition-specs'].map((s) => s['spec-id']).filter((i) => !used.has(i)).sort((a, b) => a - b)
}

export function removeSpecsChange(md: TableMetadata, id: TableIdentifier, specIds: number[], usedSpecIds: Iterable<number>): TableChange {
  if (specIds.length === 0) throw new Error('Select at least one partition spec')
  const unused = new Set(unusedSpecs(md, usedSpecIds))
  const bad = specIds.filter((i) => !unused.has(i))
  if (bad.length) throw new Error(`Partition spec ${bad.join(', ')} is the default, used by a manifest or unknown`)
  const ids = [...specIds].sort((a, b) => a - b)
  return {
    identifier: id,
    kind: 'spec',
    summary: `Remove unused partition spec${ids.length === 1 ? '' : 's'} ${ids.join(', ')}`,
    requirements: [uuidReq(md), { type: 'assert-default-spec-id', 'default-spec-id': md['default-spec-id'] }, ...branchAsserts(md)],
    updates: [{ action: 'remove-partition-specs', 'spec-ids': ids }],
  }
}

// ---------------------------------------------------------------- views

export interface ViewCommit {
  summary: string
  requirements: Requirement[]
  updates: Update[]
}

/** Makes an existing, earlier (or later) version of a view current again. */
export function revertViewChange(md: ViewMetadata, versionId: number): ViewCommit {
  if (!md.versions.some((v) => v['version-id'] === versionId)) throw new Error(`View version ${versionId} does not exist`)
  if (versionId === md['current-version-id']) throw new Error(`Version ${versionId} is already current`)
  return {
    summary: `Make version ${versionId} current`,
    requirements: [{ type: 'assert-view-uuid', uuid: md['view-uuid'] }],
    updates: [{ action: 'set-current-view-version', 'view-version-id': versionId }],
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
