import { describe, expect, it } from 'vitest'
import { fieldsWithDefaults, type NestedField, type TableMetadata, type ViewMetadata } from './iceberg'
import { stringifyJSON } from './json'
import {
  ancestorIds,
  assignPartitionFieldIds,
  branchHead,
  branchNames,
  createRefChange,
  fastForwardBlocked,
  fastForwardChange,
  isAncestorOf,
  lineage,
  moveBranchChange,
  propertiesChange,
  removeRefChange,
  removeSchemasChange,
  removeSnapshotsChange,
  removeSpecsChange,
  revertViewChange,
  rollbackChange,
  setCurrentSnapshotChange,
  specUsageBlocked,
  unusedSchemas,
  unusedSpecs,
  schemaChange,
  schemaEvolutionBlocked,
  sortChange,
  specChange,
  stageChange,
  toTransaction,
  transformsFor,
  canUpgradeFormat,
  preflightSummary,
  upgradeFormatChange,
  upgradePreflight,
} from './commits'
import { canPromote, droppedIds, identifierCandidates, fieldFromIceberg, newField, toIcebergFields, validateFields } from './schemaModel'

const md = {
  'format-version': 2,
  'table-uuid': 'u-1',
  location: 's3://w/t',
  'last-updated-ms': 1,
  'last-column-id': 3,
  'current-schema-id': 0,
  schemas: [
    {
      type: 'struct',
      'schema-id': 0,
      'identifier-field-ids': [1],
      fields: [
        { id: 1, name: 'id', type: 'long', required: true },
        { id: 2, name: 'ts', type: 'timestamptz', required: false },
        { id: 3, name: 'n', type: 'int', required: false },
      ],
    },
  ],
  'default-spec-id': 0,
  'partition-specs': [{ 'spec-id': 0, fields: [{ name: 'ts_day', transform: 'day', 'source-id': 2, 'field-id': 1000 }] }],
  'last-partition-id': 1000,
  'default-sort-order-id': 0,
  'sort-orders': [{ 'order-id': 0, fields: [] }],
  'current-snapshot-id': '1559874333001450338',
  refs: { main: { 'snapshot-id': '1559874333001450338', type: 'branch' }, t1: { 'snapshot-id': '99', type: 'tag' } },
  snapshots: [],
} as unknown as TableMetadata
const id = { namespace: ['ns'], name: 't' }

describe('schema evolution', () => {
  const orig = md.schemas[0].fields.map(fieldFromIceberg)
  it('keeps existing ids and assigns new ids after last-column-id', () => {
    const edited = [...orig, newField('note')]
    const { fields, lastId } = toIcebergFields(edited, md['last-column-id'] + 1)
    expect(fields.map((f) => f.id)).toEqual([1, 2, 3, 4])
    expect(lastId).toBe(4)
    const ch = schemaChange(md, id, fields, lastId, 'add note')
    expect(ch.requirements).toContainEqual({ type: 'assert-current-schema-id', 'current-schema-id': 0 })
    expect(ch.requirements).toContainEqual({ type: 'assert-last-assigned-field-id', 'last-assigned-field-id': 3 })
    expect(ch.updates[0]).toMatchObject({ action: 'add-schema', 'last-column-id': 4, schema: { 'schema-id': 1, 'identifier-field-ids': [1] } })
    expect(ch.updates[1]).toEqual({ action: 'set-current-schema', 'schema-id': -1 })
  })
  it('refuses to evolve a schema that has default values, which would drop them', () => {
    const withDefaults = {
      ...md,
      schemas: [
        {
          ...md.schemas[0],
          fields: [
            ...md.schemas[0].fields,
            { id: 4, name: 'status', type: 'string', required: false, 'initial-default': 'new', 'write-default': 'new' },
            { id: 5, name: 'addr', required: false, type: { type: 'struct', fields: [{ id: 6, name: 'country', type: 'string', required: false, 'write-default': 'PL' }] } },
            { id: 7, name: 'note', type: 'string', required: false, 'initial-default': null },
          ],
        },
      ],
    } as TableMetadata
    // A null default is the same as none.
    expect(fieldsWithDefaults(withDefaults.schemas[0])).toEqual(['status', 'addr.country'])
    expect(schemaEvolutionBlocked(md)).toBeNull()
    const why = schemaEvolutionBlocked(withDefaults)
    expect(why).toMatch(/AIStor does not support column default values/)
    expect(why).toContain('status, addr.country')
    // The editor would rebuild the fields without their defaults; the commit is refused instead.
    const { fields, lastId } = toIcebergFields(withDefaults.schemas[0].fields.map(fieldFromIceberg), 8)
    expect(JSON.stringify(fields)).not.toContain('default')
    expect(() => schemaChange(withDefaults, id, fields, lastId, 'rename')).toThrow(/would drop them/)
  })
  it('enforces evolution rules', () => {
    const bad = [
      { ...orig[0] },
      { ...orig[1], required: true }, // optional → required
      { ...orig[2], type: { kind: 'primitive' as const, name: 'string' } }, // int → string
      { ...newField('x'), required: true }, // new required
    ]
    const msgs = validateFields(bad, { evolution: true }).map((p) => p.message).join('\n')
    expect(msgs).toMatch(/cannot become required/)
    expect(msgs).toMatch(/int → string is not an allowed type promotion/)
    expect(msgs).toMatch(/new columns must be optional/)
    expect(canPromote('int', 'long', 2)).toBe(true)
    expect(canPromote('decimal(10, 2)', 'decimal(12, 2)', 2)).toBe(true)
    expect(canPromote('decimal(10, 2)', 'decimal(12, 3)', 2)).toBe(false)
    expect(canPromote('date', 'timestamp', 2)).toBe(false)
    expect(canPromote('date', 'timestamp', 3)).toBe(true)
  })
  it('detects dropped columns', () => {
    expect(droppedIds(md.schemas[0], [orig[0], orig[2]])).toEqual([2])
  })
})

describe('partitioning and sorting', () => {
  it('reuses field ids for known (source, transform) pairs', () => {
    const f = assignPartitionFieldIds(md, [
      { sourceId: 2, transform: 'day', name: 'ts_day' },
      { sourceId: 1, transform: 'bucket[16]', name: 'id_bucket' },
    ])
    expect(f.map((x) => x['field-id'])).toEqual([1000, 1001])
    const ch = specChange(md, id, f)
    expect(ch.summary).toBe('Partitioning → day(ts), bucket(16, id)')
    expect(ch.requirements).toContainEqual({ type: 'assert-last-assigned-partition-id', 'last-assigned-partition-id': 1000 })
  })
  it('offers only valid transforms', () => {
    expect(transformsFor('timestamptz')).toContain('hour')
    expect(transformsFor('date')).not.toContain('hour')
    expect(transformsFor('boolean')).toEqual(['identity', 'void'])
  })
  it('builds sort orders; an empty order is id 0', () => {
    expect(sortChange(md, id, []).updates[0]).toMatchObject({ 'sort-order': { 'order-id': 0 } })
    expect(sortChange(md, id, [{ transform: 'identity', 'source-id': 2, direction: 'desc', 'null-order': 'nulls-last' }]).updates[0]).toMatchObject({ 'sort-order': { 'order-id': 1 } })
  })
})

/**
 * History used by the branch tests:
 *   1 ── 2 ── 3 (main) ── 5 (wap)
 *         └── 4 (audit)
 * tag t → 1; snapshot 6's parent 99 was expired.
 */
const snap = (sid: string, parent?: string, extra: Record<string, unknown> = {}) => ({ 'snapshot-id': sid, 'parent-snapshot-id': parent, 'timestamp-ms': Number(sid), 'schema-id': 0, 'manifest-list': `s3://w/t/metadata/snap-${sid}.avro`, summary: { operation: 'append' }, ...extra })
const hist = {
  ...md,
  'current-snapshot-id': '3',
  refs: {
    main: { 'snapshot-id': '3', type: 'branch', 'min-snapshots-to-keep': 5 },
    audit: { 'snapshot-id': '4', type: 'branch', 'max-ref-age-ms': 86_400_000 },
    wap: { 'snapshot-id': '5', type: 'branch' },
    t: { 'snapshot-id': '1', type: 'tag' },
  },
  snapshots: [snap('1'), snap('2', '1'), snap('3', '2'), snap('4', '2'), snap('5', '3'), snap('6', '99')],
} as unknown as TableMetadata

describe('snapshot ancestry', () => {
  it('walks parent-snapshot-id, newest first, and stops at an expired parent', () => {
    expect(ancestorIds(hist, '5')).toEqual(['5', '3', '2', '1'])
    expect(ancestorIds(hist, '6')).toEqual(['6'])
    expect(ancestorIds(hist, 'nope')).toEqual([])
    expect(ancestorIds(hist, null)).toEqual([])
  })
  it('terminates on a cycle', () => {
    const cyc = { ...hist, snapshots: [snap('1', '2'), snap('2', '1')] } as unknown as TableMetadata
    expect(ancestorIds(cyc, '1')).toEqual(['1', '2'])
  })
  it('classifies a snapshot relative to a branch head', () => {
    expect(isAncestorOf(hist, '1', '3')).toBe(true)
    expect(isAncestorOf(hist, '3', '3')).toBe(true)
    expect(isAncestorOf(hist, '4', '3')).toBe(false)
    expect(['3', '1', '5', '4', '6'].map((s) => lineage(hist, s, '3'))).toEqual(['same', 'ancestor', 'descendant', 'unrelated', 'unrelated'])
    expect(lineage(hist, '1', null)).toBe('unrelated')
  })
  it('finds branch heads and names, main first', () => {
    expect(branchNames(hist)).toEqual(['main', 'audit', 'wap'])
    expect(branchHead(hist, 'audit')).toBe('4')
    expect(branchHead(hist, 't')).toBeNull()
    // A table without refs still has main at its current snapshot.
    const legacy = { ...hist, refs: undefined } as unknown as TableMetadata
    expect(branchNames(legacy)).toEqual(['main'])
    expect(branchHead(legacy, 'main')).toBe('3')
    // -1 is how writers record "no current snapshot".
    const empty = { ...hist, refs: {}, snapshots: [], 'current-snapshot-id': '-1' } as unknown as TableMetadata
    expect(branchNames(empty)).toEqual([])
    expect(branchHead(empty, 'main')).toBeNull()
  })
})

describe('branch operations', () => {
  it('rolls main back to an ancestor only, keeping its retention', () => {
    expect(rollbackChange(hist, id, '1')).toEqual({
      identifier: id,
      kind: 'ref:main',
      summary: 'Roll back main to snapshot 1',
      requirements: [
        { type: 'assert-table-uuid', uuid: 'u-1' },
        { type: 'assert-ref-snapshot-id', ref: 'main', 'snapshot-id': '3' },
      ],
      updates: [{ action: 'set-snapshot-ref', 'ref-name': 'main', type: 'branch', 'snapshot-id': '1', 'min-snapshots-to-keep': 5 }],
    })
    expect(() => rollbackChange(hist, id, '4')).toThrow(/not an ancestor/)
    expect(() => rollbackChange(hist, id, '5')).toThrow(/not an ancestor/)
    expect(() => rollbackChange(hist, id, '3')).toThrow(/not an ancestor/)
  })
  it('serialises 64-bit ids as JSON numbers', () => {
    const big = {
      ...hist,
      'current-snapshot-id': '1559874333001450338',
      refs: { main: { 'snapshot-id': '1559874333001450338', type: 'branch' } },
      snapshots: [snap('1315409071128668664'), snap('1559874333001450338', '1315409071128668664')],
    } as unknown as TableMetadata
    const json = stringifyJSON(rollbackChange(big, id, '1315409071128668664'))
    expect(json).toContain('"snapshot-id":1559874333001450338')
    expect(json).toContain('"snapshot-id":1315409071128668664')
  })
  it('sets any other snapshot as current, including one that is not an ancestor', () => {
    const ch = setCurrentSnapshotChange(hist, id, '4')
    expect(ch.summary).toBe('Set current snapshot of main to 4')
    expect(ch.requirements[1]).toEqual({ type: 'assert-ref-snapshot-id', ref: 'main', 'snapshot-id': '3' })
    expect(ch.updates).toEqual([{ action: 'set-snapshot-ref', 'ref-name': 'main', type: 'branch', 'snapshot-id': '4', 'min-snapshots-to-keep': 5 }])
    expect(() => setCurrentSnapshotChange(hist, id, '3')).toThrow(/already points/)
    expect(() => setCurrentSnapshotChange(hist, id, '42')).toThrow(/does not exist/)
  })
  it('moves any branch, asserting its head; tags and unknown branches are refused', () => {
    expect(moveBranchChange(hist, id, 'audit', '1')).toEqual({
      identifier: id,
      kind: 'ref:audit',
      summary: 'Move branch audit to snapshot 1',
      requirements: [
        { type: 'assert-table-uuid', uuid: 'u-1' },
        { type: 'assert-ref-snapshot-id', ref: 'audit', 'snapshot-id': '4' },
      ],
      updates: [{ action: 'set-snapshot-ref', 'ref-name': 'audit', type: 'branch', 'snapshot-id': '1', 'max-ref-age-ms': 86_400_000 }],
    })
    expect(() => moveBranchChange(hist, id, 't', '2')).toThrow(/tag/)
    expect(() => moveBranchChange(hist, id, 'nope', '2')).toThrow(/unknown branch/)
  })
  it('fast-forwards only to a descendant of the branch head', () => {
    expect(fastForwardBlocked(hist, 'main', 'wap')).toBeNull()
    expect(fastForwardChange(hist, id, 'main', 'wap')).toEqual({
      identifier: id,
      kind: 'ref:main',
      summary: 'Fast-forward main to wap (5)',
      requirements: [
        { type: 'assert-table-uuid', uuid: 'u-1' },
        { type: 'assert-ref-snapshot-id', ref: 'main', 'snapshot-id': '3' },
      ],
      updates: [{ action: 'set-snapshot-ref', 'ref-name': 'main', type: 'branch', 'snapshot-id': '5', 'min-snapshots-to-keep': 5 }],
    })
    // audit diverged from main at 2; t and main are behind wap.
    expect(fastForwardBlocked(hist, 'main', 'audit')).toMatch(/diverged/)
    expect(fastForwardBlocked(hist, 'wap', 'main')).toMatch(/behind/)
    expect(fastForwardBlocked(hist, 'audit', 't')).toMatch(/behind/)
    expect(fastForwardBlocked(hist, 't', 'main')).toMatch(/not a branch/)
    expect(fastForwardBlocked(hist, 'main', 'nope')).toMatch(/does not exist/)
    const same = { ...hist, refs: { ...hist.refs, copy: { 'snapshot-id': '3', type: 'tag' } } } as unknown as TableMetadata
    expect(fastForwardBlocked(same, 'main', 'copy')).toMatch(/already points/)
    expect(() => fastForwardChange(hist, id, 'main', 'audit')).toThrow(/Cannot fast-forward main to audit/)
    // A tag ahead of the branch is a valid target too.
    const tagged = { ...hist, refs: { ...hist.refs, rc: { 'snapshot-id': '5', type: 'tag' } } } as unknown as TableMetadata
    expect(fastForwardChange(tagged, id, 'main', 'rc').updates[0]).toMatchObject({ 'snapshot-id': '5' })
  })
})

describe('metadata hygiene', () => {
  const schema = (sid: number) => ({ type: 'struct', 'schema-id': sid, fields: [{ id: 1, name: 'id', type: 'long', required: true }] })
  const evolved = {
    ...hist,
    'current-schema-id': 3,
    schemas: [schema(0), schema(1), schema(2), schema(3)],
    snapshots: hist.snapshots!.map((s, i) => ({ ...s, 'schema-id': i < 2 ? 1 : 3 })),
    'default-spec-id': 2,
    'partition-specs': [
      { 'spec-id': 0, fields: [] },
      { 'spec-id': 1, fields: [{ name: 'ts_day', transform: 'day', 'source-id': 2, 'field-id': 1000 }] },
      { 'spec-id': 2, fields: [{ name: 'id_bucket', transform: 'bucket[8]', 'source-id': 1, 'field-id': 1001 }] },
    ],
  } as unknown as TableMetadata
  const branchReqs = [
    { type: 'assert-ref-snapshot-id', ref: 'main', 'snapshot-id': '3' },
    { type: 'assert-ref-snapshot-id', ref: 'audit', 'snapshot-id': '4' },
    { type: 'assert-ref-snapshot-id', ref: 'wap', 'snapshot-id': '5' },
  ]
  it('finds schemas that are neither current nor the schema of a snapshot', () => {
    expect(unusedSchemas(evolved)).toEqual({ ids: [0, 2] })
    const noSnaps = { ...evolved, snapshots: [], refs: {}, 'current-snapshot-id': null } as unknown as TableMetadata
    expect(unusedSchemas(noSnaps).ids).toEqual([0, 1, 2])
  })
  it('offers no schema when a snapshot does not record its schema', () => {
    const v1 = { ...evolved, snapshots: [...evolved.snapshots!, { ...snap('7', '5'), 'schema-id': undefined }] } as unknown as TableMetadata
    const r = unusedSchemas(v1)
    expect(r.ids).toEqual([])
    expect(r.blocked).toMatch(/1 snapshot does not record/)
  })
  it('removes schemas asserting the current schema and every branch head', () => {
    expect(removeSchemasChange(evolved, id, [2, 0])).toEqual({
      identifier: id,
      kind: 'schema',
      summary: 'Remove unused schemas 0, 2',
      requirements: [{ type: 'assert-table-uuid', uuid: 'u-1' }, { type: 'assert-current-schema-id', 'current-schema-id': 3 }, ...branchReqs],
      updates: [{ action: 'remove-schemas', 'schema-ids': [0, 2] }],
    })
    expect(() => removeSchemasChange(evolved, id, [3])).toThrow(/current, used by a snapshot/)
    expect(() => removeSchemasChange(evolved, id, [1])).toThrow(/Schema 1/)
    expect(() => removeSchemasChange(evolved, id, [])).toThrow()
    // A schema removal cannot be staged next to a schema evolution built from the same metadata.
    const staged = stageChange([], removeSchemasChange(evolved, id, [0]))
    expect(() => stageChange(staged, schemaChange(md, id, md.schemas[0].fields, 3, 'x'))).toThrow(/already staged/)
  })
  it('finds partition specs that are neither default nor used by a manifest', () => {
    expect(unusedSpecs(evolved, [1])).toEqual([0])
    expect(unusedSpecs(evolved, [])).toEqual([0, 1])
    expect(unusedSpecs(evolved, [0, 1, 2])).toEqual([])
  })
  it('removes specs asserting the default spec and every branch head', () => {
    expect(removeSpecsChange(evolved, id, [0], [1])).toEqual({
      identifier: id,
      kind: 'spec',
      summary: 'Remove unused partition spec 0',
      requirements: [{ type: 'assert-table-uuid', uuid: 'u-1' }, { type: 'assert-default-spec-id', 'default-spec-id': 2 }, ...branchReqs],
      updates: [{ action: 'remove-partition-specs', 'spec-ids': [0] }],
    })
    expect(() => removeSpecsChange(evolved, id, [1], [1])).toThrow(/used by a manifest/)
    expect(() => removeSpecsChange(evolved, id, [2], [])).toThrow(/default/)
  })
  it('checks spec usage only when every snapshot has a manifest list, and not for huge histories', () => {
    expect(specUsageBlocked(evolved, 10)).toBeNull()
    expect(specUsageBlocked(evolved, 5)).toMatch(/all 6 snapshots \(at most 5 here\)/)
    const v1 = { ...evolved, snapshots: [{ ...snap('1'), 'manifest-list': undefined }] } as unknown as TableMetadata
    expect(specUsageBlocked(v1, 10)).toMatch(/no manifest list/)
  })
})

describe('views', () => {
  const view = {
    'view-uuid': 'v-1',
    'format-version': 1,
    location: 's3://w/v',
    'current-version-id': 2,
    versions: [
      { 'version-id': 1, 'timestamp-ms': 1, 'schema-id': 0, representations: [] },
      { 'version-id': 2, 'timestamp-ms': 2, 'schema-id': 0, representations: [] },
    ],
    schemas: [],
  } as unknown as ViewMetadata
  it('reverts to an existing version with set-current-view-version, guarded by the view UUID', () => {
    expect(revertViewChange(view, 1)).toEqual({
      summary: 'Make version 1 current',
      requirements: [{ type: 'assert-view-uuid', uuid: 'v-1' }],
      updates: [{ action: 'set-current-view-version', 'view-version-id': 1 }],
    })
    expect(() => revertViewChange(view, 2)).toThrow(/already current/)
    expect(() => revertViewChange(view, 3)).toThrow(/does not exist/)
  })
})

describe('refs and snapshots', () => {
  it('creating a ref asserts it does not exist', () => {
    expect(createRefChange(md, id, 'audit', 'branch', '99', { 'min-snapshots-to-keep': 3 }).requirements[1]).toEqual({ type: 'assert-ref-snapshot-id', ref: 'audit', 'snapshot-id': null })
  })
  it('main cannot be removed', () => {
    expect(() => removeRefChange(md, id, 'main')).toThrow()
    expect(removeRefChange(md, id, 't1').updates[0]).toEqual({ action: 'remove-snapshot-ref', 'ref-name': 't1' })
  })
  it('format can only go up, to v2 or v3', () => {
    expect(() => upgradeFormatChange(md, id, 2)).toThrow()
    expect(upgradeFormatChange(md, id, 3).updates[0]).toEqual({ action: 'upgrade-format-version', 'format-version': 3 })
    expect(() => upgradeFormatChange(md, id, 4)).toThrow(/v2 to v4 is not supported/)
    expect(upgradeFormatChange({ ...md, 'format-version': 1 }, id, 3).summary).toBe('Upgrade format v1 → v3')
    expect([canUpgradeFormat(1, 2), canUpgradeFormat(1, 3), canUpgradeFormat(2, 3), canUpgradeFormat(3, 4), canUpgradeFormat(3, 2)]).toEqual([true, true, true, false, false])
  })
  it('preflights a v3 upgrade from the branch heads\' snapshot summaries', () => {
    const snaps = (summaries: Record<string, Record<string, string>>) =>
      Object.entries(summaries).map(([sid, summary]) => ({ 'snapshot-id': sid, 'timestamp-ms': 0, summary: { operation: 'delete', ...summary } }))
    const t = {
      ...md,
      refs: { main: { 'snapshot-id': '1', type: 'branch' }, audit: { 'snapshot-id': '2', type: 'branch' }, old: { 'snapshot-id': '3', type: 'tag' }, legacy: { 'snapshot-id': '4', type: 'branch' } },
      snapshots: snaps({ 1: { 'total-position-deletes': '1200' }, 2: { 'total-position-deletes': '0', 'total-delete-files': '0' }, 3: { 'total-position-deletes': '9' }, 4: { 'total-delete-files': '2' } }),
    } as unknown as TableMetadata
    const p = upgradePreflight(t, 3)
    // Tags are not written to, so only branches count.
    expect(p).toEqual({ positionDeletes: [{ ref: 'main', records: 1200 }], unknownDeletes: ['legacy'] })
    expect(preflightSummary(p)).toBe('main: 1,200 position deletes · legacy: delete files of unrecorded kind')
    expect(upgradePreflight(t, 2)).toEqual({ positionDeletes: [], unknownDeletes: [] })
    expect(preflightSummary(upgradePreflight({ ...t, 'format-version': 3 }, 3))).toBeNull()
  })
})

describe('change sets', () => {
  it('merges property changes and refuses a second schema change', () => {
    let set = stageChange([], propertiesChange(md, id, { a: '1' }, []))
    set = stageChange(set, propertiesChange(md, id, { b: '2' }, ['c']))
    expect(set).toHaveLength(1)
    expect(set[0].requirements).toHaveLength(1)
    expect(set[0].updates).toHaveLength(3)
    set = stageChange(set, schemaChange(md, id, md.schemas[0].fields, 3, 's'))
    expect(() => stageChange(set, schemaChange(md, id, md.schemas[0].fields, 3, 's2'))).toThrow(/already staged/)
    const other = { namespace: ['ns'], name: 'u' }
    set = stageChange(set, propertiesChange({ ...md, 'table-uuid': 'u-2' }, other, { a: '1' }, []))
    expect(toTransaction(set)['table-changes'].map((c) => c.identifier.name)).toEqual(['t', 't', 'u'])
  })
})

describe('snapshot expiry and row keys', () => {
  const withSnaps = {
    ...md,
    'current-snapshot-id': '9007199254740993',
    snapshots: [
      { 'snapshot-id': '9007199254740991', 'timestamp-ms': 1, summary: { operation: 'append' } },
      { 'snapshot-id': '9007199254740992', 'timestamp-ms': 2, summary: { operation: 'append' } },
      { 'snapshot-id': '9007199254740993', 'timestamp-ms': 3, summary: { operation: 'append' } },
    ],
    refs: { main: { 'snapshot-id': '9007199254740993', type: 'branch' }, v1: { 'snapshot-id': '9007199254740992', type: 'tag' } },
  } as unknown as TableMetadata
  const id = { namespace: ['ns'], name: 't' }

  it('removes unreferenced snapshots with exact 64-bit ids and asserts every ref', () => {
    const c = removeSnapshotsChange(withSnaps, id, ['9007199254740991'])
    expect(stringifyJSON(c.updates)).toBe('[{"action":"remove-snapshots","snapshot-ids":[9007199254740991]}]')
    expect(c.requirements.filter((r) => r.type === 'assert-ref-snapshot-id').map((r) => r.ref)).toEqual(['main', 'v1'])
  })

  it('refuses to remove referenced snapshots', () => {
    expect(() => removeSnapshotsChange(withSnaps, id, ['9007199254740992'])).toThrow(/referenced/)
    expect(() => removeSnapshotsChange(withSnaps, id, [])).toThrow()
  })

  it('replaces identifier fields only when asked', () => {
    const fields = md.schemas[0].fields
    const keep = schemaChange(md, id, fields, 3, 's')
    expect((keep.updates[0].schema as { 'identifier-field-ids'?: number[] })['identifier-field-ids']).toEqual([1])
    const none = schemaChange(md, id, fields, 3, 's', [])
    expect((none.updates[0].schema as { 'identifier-field-ids'?: number[] })['identifier-field-ids']).toBeUndefined()
  })
})

describe('identifier candidates', () => {
  it('accepts required primitives through required structs only', () => {
    const fields = [
      { id: 1, name: 'id', type: 'long', required: true },
      { id: 2, name: 'score', type: 'double', required: true },
      { id: 3, name: 'opt', type: 'string', required: false },
      { id: 4, name: 'k', type: { type: 'struct', fields: [{ id: 5, name: 'region', type: 'string', required: true }] }, required: true },
      { id: 6, name: 'o', type: { type: 'struct', fields: [{ id: 7, name: 'x', type: 'int', required: true }] }, required: false },
      { id: 8, name: 'l', type: { type: 'list', 'element-id': 9, element: 'int', 'element-required': true }, required: true },
    ] as NestedField[]
    expect(identifierCandidates(fields)).toEqual([
      { id: 1, path: 'id' },
      { id: 5, path: 'k.region' },
    ])
  })
})
