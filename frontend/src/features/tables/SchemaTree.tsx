import { useMemo, useRef, useState } from 'react'
import { ArrowDownUp, ChevronRight, ChevronsDownUp, ChevronsUpDown, KeyRound, Layers, Search } from 'lucide-react'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { ScrollX } from '@/components/ui/scroll-x'
import { Tooltip } from '@/components/ui/tooltip'
import { TypeChip } from '@/components/ui/type-chip'
import { SpacerRow, useRowWindow, VIRTUAL_MIN } from '@/components/ui/virtual-rows'
import { cn } from '@/lib/cn'
import { diffSchemas, flattenSchema, typeLabel, type FieldChange, type FlatField, type Schema } from '@/lib/iceberg'
import type { InspectColumn } from '@/lib/catalog'
import { formatCompact } from '@/lib/format'

export interface FieldMarkers {
  identifier?: Set<number>
  partition?: Map<number, string>
  sort?: Map<number, string>
}

/** Schema changes listed before "Show all" (a wide schema can add thousands of columns at once). */
const CHANGES_SHOWN = 50

function ChangeBadge({ change }: { change: FieldChange }) {
  switch (change.kind) {
    case 'added':
      return <Badge tone="success">added</Badge>
    case 'removed':
      return <Badge tone="danger">dropped</Badge>
    case 'renamed':
      return <Badge tone="accent">renamed</Badge>
    case 'type':
      return <Badge tone="warning">type changed</Badge>
    case 'nullability':
      return <Badge tone="warning">nullability</Badge>
    case 'doc':
      return <Badge>doc</Badge>
  }
}

function describe(c: FieldChange): string {
  switch (c.kind) {
    case 'added':
      return `${c.field.path.join('.')} (${typeLabel(c.field.type)})`
    case 'removed':
      return c.field.path.join('.')
    case 'renamed':
      return `${c.from.path.join('.')} → ${c.to.path.join('.')}`
    case 'type':
      return `${c.to.path.join('.')}: ${typeLabel(c.from.type)} → ${typeLabel(c.to.type)}`
    case 'nullability':
      return `${c.to.path.join('.')}: ${c.from.required ? 'required' : 'optional'} → ${c.to.required ? 'required' : 'optional'}`
    case 'doc':
      return `${c.to.path.join('.')}: documentation updated`
  }
}

/**
 * Tree-table of a (possibly nested) Iceberg schema with version history.
 * Fields are identified by id, so renames are tracked across versions.
 */
/** `initialId` selects a schema other than the current one (time travel). */
export function SchemaTree({
  schemas,
  currentId,
  initialId,
  markers,
  stats,
  selectedField,
  onSelectField,
}: {
  schemas: Schema[]
  currentId: number
  initialId?: number
  markers?: FieldMarkers
  /** per-column statistics of the shown snapshot, by field id */
  stats?: Map<number, InspectColumn>
  selectedField?: number
  onSelectField?: (id: number) => void
}) {
  const withStats = !!stats && stats.size > 0
  const ordered = useMemo(() => [...schemas].sort((a, b) => a['schema-id'] - b['schema-id']), [schemas])
  const shown = initialId ?? currentId
  const [selectedId, setSelectedId] = useState(shown)
  // Follow the table when a new schema becomes current (e.g. after evolving it).
  const [seenCurrent, setSeenCurrent] = useState(shown)
  if (seenCurrent !== shown) {
    setSeenCurrent(shown)
    setSelectedId(shown)
  }
  const schema = ordered.find((s) => s['schema-id'] === selectedId) ?? ordered[ordered.length - 1]
  const idx = ordered.indexOf(schema)
  const prev = idx > 0 ? ordered[idx - 1] : undefined
  const changes = useMemo(() => (prev ? diffSchemas(prev, schema) : []), [prev, schema])
  const changedIds = useMemo(() => {
    const m = new Map<number, FieldChange>()
    for (const c of changes) if (c.kind !== 'removed') m.set(c.kind === 'added' ? c.field.id : c.to.id, c)
    return m
  }, [changes])

  const [allChangesOf, setAllChangesOf] = useState<number | null>(null)
  const allChanges = allChangesOf === schema['schema-id']
  const flat = useMemo(() => flattenSchema(schema), [schema])
  const [collapsed, setCollapsed] = useState<Set<number>>(new Set())
  const [filter, setFilter] = useState('')
  const f = filter.trim().toLowerCase()
  const identifier = new Set(schema['identifier-field-ids'] ?? markers?.identifier ?? [])

  const visible: FlatField[] = []
  if (f) {
    for (const x of flat) if (x.path.join('.').toLowerCase().includes(f) || (x.doc ?? '').toLowerCase().includes(f)) visible.push(x)
  } else {
    const hiddenBelow: number[] = []
    for (const x of flat) {
      while (hiddenBelow.length && x.depth <= hiddenBelow[hiddenBelow.length - 1]) hiddenBelow.pop()
      if (hiddenBelow.length) continue
      visible.push(x)
      if (x.hasChildren && collapsed.has(x.id)) hiddenBelow.push(x.depth)
    }
  }
  const nestedIds = flat.filter((x) => x.hasChildren).map((x) => x.id)
  const topLevel = schema.fields.length
  // Very wide schemas render only the rows in view.
  const virtual = visible.length > VIRTUAL_MIN
  const scrollRef = useRef<HTMLDivElement>(null)
  const win = useRowWindow(scrollRef, { count: visible.length, enabled: virtual, estimate: 33 })
  const rendered = virtual ? win.items.map((it) => ({ x: visible[it.index], index: it.index })) : visible.map((x, index) => ({ x, index }))
  const cols = withStats ? 8 : 5

  return (
    <div className="flex flex-col gap-3">
      <div className="flex flex-wrap items-center gap-2">
        <div className="relative w-64">
          <Search className="pointer-events-none absolute left-2.5 top-1/2 size-3.5 -translate-y-1/2 text-subtle" />
          <Input value={filter} onChange={(e) => setFilter(e.target.value)} placeholder="Filter columns" aria-label="Filter columns" className="pl-8" />
        </div>
        {nestedIds.length > 0 && (
          <>
            <Button size="sm" variant="ghost" onClick={() => setCollapsed(new Set())}>
              <ChevronsUpDown /> Expand all
            </Button>
            <Button size="sm" variant="ghost" onClick={() => setCollapsed(new Set(nestedIds))}>
              <ChevronsDownUp /> Collapse all
            </Button>
          </>
        )}
        <div className="flex-1" />
        <span className="text-[12px] text-muted">
          {topLevel} columns · {flat.length} fields
        </span>
        {ordered.length > 1 && (
          <label className="flex items-center gap-2 text-[12px] text-muted">
            Schema version
            <select
              value={schema['schema-id']}
              onChange={(e) => setSelectedId(Number(e.target.value))}
              className="h-7 rounded-[var(--radius-control)] border border-border-control bg-bg px-2 font-mono text-[12px] text-fg"
              aria-label="Schema version"
            >
              {[...ordered].reverse().map((s) => (
                <option key={s['schema-id']} value={s['schema-id']}>
                  {s['schema-id']}
                  {s['schema-id'] === currentId ? ' (current)' : ''}
                </option>
              ))}
            </select>
          </label>
        )}
      </div>

      {prev && changes.length > 0 && (
        <div className="rounded-[var(--radius-card)] border border-border bg-bg-subtle px-3 py-2.5">
          <div className="mb-1.5 text-[12px] font-medium">
            Changes from schema {prev['schema-id']} → {schema['schema-id']}
          </div>
          <ul className="flex flex-col gap-1">
            {(allChanges ? changes : changes.slice(0, CHANGES_SHOWN)).map((c, i) => (
              <li key={i} className="flex items-center gap-2 text-[12.5px]">
                <ChangeBadge change={c} />
                <span className="font-mono text-[12px]">{describe(c)}</span>
              </li>
            ))}
          </ul>
          {!allChanges && changes.length > CHANGES_SHOWN && (
            <Button size="sm" variant="ghost" className="mt-1" onClick={() => setAllChangesOf(schema['schema-id'])}>
              Show all {changes.length.toLocaleString()} changes
            </Button>
          )}
        </div>
      )}

      <ScrollX className="rounded-[var(--radius-card)] border border-border" scrollRef={scrollRef} scrollClassName={virtual ? 'max-h-[70vh] overflow-y-auto overscroll-contain' : undefined}>
        <table className="w-full border-collapse whitespace-nowrap text-[13px]" role="treegrid" aria-label="Schema" aria-rowcount={virtual ? visible.length + 1 : undefined}>
          <thead className={cn('bg-bg-subtle', virtual && 'sticky top-0 z-[1]')}>
            <tr className="border-b border-border text-left text-[11.5px] font-medium text-muted" aria-rowindex={virtual ? 1 : undefined}>
              <th className="h-8 w-14 px-3 text-right">ID</th>
              <th className="px-3">Column</th>
              <th className="px-3">Type</th>
              <th className="px-3">Nullability</th>
              <th className="px-3">Description</th>
              {withStats && (
                <>
                  <th className="px-3 text-right">Nulls</th>
                  <th className="px-3">Min</th>
                  <th className="px-3">Max</th>
                </>
              )}
            </tr>
          </thead>
          <tbody>
            {virtual && <SpacerRow height={win.padTop} colSpan={cols} />}
            {rendered.map(({ x, index }) => {
              const open = !collapsed.has(x.id)
              const change = changedIds.get(x.id)
              return (
                <tr
                  key={x.path.join('.')}
                  ref={virtual ? win.measure : undefined}
                  data-index={virtual ? index : undefined}
                  aria-rowindex={virtual ? index + 2 : undefined}
                  aria-selected={selectedField === x.id}
                  className={cn('border-b border-border last:border-0 hover:bg-bg-subtle', change?.kind === 'added' && 'bg-success-subtle/50', selectedField === x.id && 'bg-accent-subtle/60')}
                >
                  <td className="h-8 px-3 text-right font-mono text-[11.5px] text-subtle tabular">{x.id}</td>
                  <td className="px-3">
                    <div className="flex items-center gap-1" style={{ paddingLeft: f ? 0 : x.depth * 18 }}>
                      {x.hasChildren && !f ? (
                        <button
                          type="button"
                          aria-label={open ? `Collapse ${x.name}` : `Expand ${x.name}`}
                          aria-expanded={open}
                          onClick={() =>
                            setCollapsed((s) => {
                              const n = new Set(s)
                              if (n.has(x.id)) n.delete(x.id)
                              else n.add(x.id)
                              return n
                            })
                          }
                          className="rounded p-0.5 text-subtle hover:text-fg"
                        >
                          <ChevronRight className={cn('size-3.5 transition-transform', open && 'rotate-90')} />
                        </button>
                      ) : (
                        <span className="inline-block w-[18px]" />
                      )}
                      {onSelectField ? (
                        <button
                          type="button"
                          onClick={() => onSelectField(x.id)}
                          aria-label={`Details of ${x.path.join('.')}`}
                          className={cn('rounded font-mono text-[12.5px] hover:text-accent-text hover:underline', x.role ? 'italic text-muted' : 'font-medium')}
                        >
                          {f ? x.path.join('.') : x.name}
                        </button>
                      ) : (
                        <span className={cn('font-mono text-[12.5px]', x.role ? 'italic text-muted' : 'font-medium')}>{f ? x.path.join('.') : x.name}</span>
                      )}
                      {identifier.has(x.id) && (
                        <Tooltip content="Identifier field (row key)">
                          <KeyRound className="size-3.5 text-warning" aria-label="Identifier field" />
                        </Tooltip>
                      )}
                      {markers?.partition?.has(x.id) && (
                        <Tooltip content={`Partitioned by ${markers.partition.get(x.id)}`}>
                          <Layers className="size-3.5 text-ent-namespace" aria-label="Partition source" />
                        </Tooltip>
                      )}
                      {markers?.sort?.has(x.id) && (
                        <Tooltip content={`Sort order: ${markers.sort.get(x.id)}`}>
                          <ArrowDownUp className="size-3.5 text-info" aria-label="Sort field" />
                        </Tooltip>
                      )}
                      {change && change.kind !== 'doc' && <ChangeBadge change={change} />}
                    </div>
                  </td>
                  <td className="max-w-[320px] px-3">
                    <TypeChip type={x.type} />
                  </td>
                  <td className="px-3 text-[12px]">{x.required ? <span className="font-medium">required</span> : <span className="text-subtle">optional</span>}</td>
                  <td className="max-w-[360px] truncate px-3 text-[12.5px] text-muted" title={x.doc}>
                    {x.doc ?? ''}
                  </td>
                  {withStats && <StatCells col={stats!.get(x.id)} />}
                </tr>
              )
            })}
            {virtual && <SpacerRow height={win.padBottom} colSpan={cols} />}
            {visible.length === 0 && (
              <tr>
                <td colSpan={cols} className="px-3 py-6 text-center text-[12.5px] text-subtle">
                  No columns match “{filter}”.
                </td>
              </tr>
            )}
          </tbody>
        </table>
      </ScrollX>
    </div>
  )
}

function StatCells({ col }: { col?: InspectColumn }) {
  if (!col || col.filesWithStats === 0) {
    return (
      <>
        <td className="px-3 text-right text-[12px] text-subtle">—</td>
        <td className="px-3 text-[12px] text-subtle">—</td>
        <td className="px-3 text-[12px] text-subtle">—</td>
      </>
    )
  }
  const nullPct = col.valueCount ? ((col.nullCount ?? 0) / col.valueCount) * 100 : 0
  return (
    <>
      <td className="px-3 text-right font-mono text-[12px] tabular" title={`${col.nullCount ?? 0} of ${col.valueCount ?? 0}`}>
        {col.nullCount == null ? '—' : col.nullCount === 0 ? '0' : `${formatCompact(col.nullCount)} (${nullPct < 0.1 ? '<0.1' : nullPct.toFixed(nullPct < 10 ? 1 : 0)}%)`}
      </td>
      <td className="max-w-[180px] truncate px-3 font-mono text-[12px]" title={col.lower}>
        {col.lower ?? '—'}
      </td>
      <td className="max-w-[180px] truncate px-3 font-mono text-[12px]" title={col.upper}>
        {col.upper ?? '—'}
      </td>
    </>
  )
}
