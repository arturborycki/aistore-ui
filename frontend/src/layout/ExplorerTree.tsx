import { createContext, useContext, useEffect, useId, useLayoutEffect, useMemo, useRef, useState, type ReactNode } from 'react'
import { Link, useParams } from 'react-router'
import { ChevronRight, Columns3, KeyRound, LoaderCircle, LockKeyhole, RefreshCw, Search, TriangleAlert } from 'lucide-react'
import { listNamespacesPage, listTablesPage, listViewsPage, listWarehousesPage } from '@/lib/catalog'
import { currentSchema, typeLabel, type IcebergType, type NestedField } from '@/lib/iceberg'
import { ApiError } from '@/lib/api'
import { cn } from '@/lib/cn'
import { decodeNamespaceParam, encodeNamespace, sameNamespace, type Namespace } from '@/lib/namespace'
import { useTokenList } from '@/lib/paged'
import { getPref, setPref } from '@/lib/prefs'
import { useDebounced } from '@/lib/useStatsList'
import { useTableRefs } from '@/lib/useTableRefs'
import { EntityIcon } from '@/components/ui/entity-icon'
import { Tooltip } from '@/components/ui/tooltip'
import { paths } from './paths'

const INDENT = 14
/**
 * Rows rendered per level before a "Show more" row (large catalogs), and
 * entries read per request: levels are listed one page at a time.
 */
export const TREE_PAGE = 200

/** Cached as InfiniteData<TokenPage<…>> (see lib/paged). */
export const treeKeys = {
  warehouses: (cluster: string) => ['tree', cluster, 'warehouses'] as const,
  warehouseSearch: (cluster: string, search: string) => ['tree', cluster, 'warehouse-search', search] as const,
  namespaces: (cluster: string, wh: string, parent: Namespace) => ['tree', cluster, 'ns', wh, parent.join('\u001f')] as const,
  tables: (cluster: string, wh: string, ns: Namespace) => ['tree', cluster, 'tables', wh, ns.join('\u001f')] as const,
  views: (cluster: string, wh: string, ns: Namespace) => ['tree', cluster, 'views', wh, ns.join('\u001f')] as const,
}

/** The tree item that is the tree's single tab stop (roving tabindex). */
const FocusCtx = createContext<string | null>(null)

/** Children of a nested type that can be shown as rows (struct fields, list/map of struct). */
function nestedFields(t: IcebergType): NestedField[] | null {
  if (typeof t === 'string') return null
  if (t.type === 'struct') return t.fields
  if (t.type === 'list') return nestedFields(t.element)
  if (t.type === 'map') return nestedFields(t.value)
  return null
}

/** A level listed page by page (see useTokenList). */
interface More {
  hasMore: boolean
  loadMore: () => Promise<unknown>
  loadingMore: boolean
  /** the last page request failed: wait for the user instead of retrying */
  failed: boolean
}

/**
 * Renders `items` TREE_PAGE at a time, followed by a "Show more" tree item.
 * With `more`, the level is listed page by page: showing more reads the next
 * page when the loaded items run out.
 */
function Capped<T>({
  items,
  depth,
  moreId,
  more,
  fill = true,
  children,
}: {
  items: T[]
  depth: number
  moreId: string
  more?: More
  /** read pages until `items` fills the window (off while a local filter narrows them) */
  fill?: boolean
  children: (item: T) => ReactNode
}) {
  const [limit, setLimit] = useState(TREE_PAGE)
  const hasMore = !!more?.hasMore
  // Fill the window: read pages until `limit` items are loaded or the listing ends.
  const short = fill && items.length < limit && hasMore && !more!.loadingMore && !more!.failed
  useEffect(() => {
    if (short) void more!.loadMore()
  }, [short, more])
  const hidden = Math.max(0, items.length - limit)
  return (
    <>
      {(items.length > limit ? items.slice(0, limit) : items).map(children)}
      {(hidden > 0 || hasMore) && (
        <MoreRow
          id={moreId}
          depth={depth}
          remaining={hidden}
          more={hasMore}
          loading={!!more?.loadingMore}
          failed={!!more?.failed}
          // The effect above reads the next page when the loaded items run out;
          // after a failed read, showing more tries it again.
          onMore={() => {
            if (more?.failed) void more.loadMore()
            else setLimit((l) => l + TREE_PAGE)
          }}
        />
      )}
    </>
  )
}

function MoreRow({ id, depth, remaining, more, loading, failed, onMore }: { id: string; depth: number; remaining: number; more: boolean; loading: boolean; failed: boolean; onMore: () => void }) {
  const focusId = useContext(FocusCtx)
  return (
    <div
      role="treeitem"
      data-tree-id={id}
      data-more=""
      aria-level={depth + 1}
      aria-selected={false}
      aria-busy={loading || undefined}
      tabIndex={focusId === id ? 0 : -1}
      onClick={loading ? undefined : onMore}
      className="flex h-7 cursor-pointer items-center rounded-[5px] pr-1 text-[12.5px] text-accent-text hover:bg-surface focus-visible:outline-offset-[-2px]"
      style={{ paddingLeft: depth * INDENT + 24 }}
    >
      {loading ? (
        <>
          <LoaderCircle className="mr-1.5 size-3 animate-spin" /> Loading…
        </>
      ) : more ? (
        <>
          Show more
          {failed ? (
            <span className="ml-1.5 text-subtle">(failed to load, try again)</span>
          ) : (
            remaining > 0 && <span className="ml-1.5 text-subtle">({remaining.toLocaleString()}+ not shown)</span>
          )}
        </>
      ) : (
        <>
          Show {Math.min(remaining, TREE_PAGE).toLocaleString()} more
          <span className="ml-1.5 text-subtle">({remaining.toLocaleString()} not shown)</span>
        </>
      )}
    </div>
  )
}

function moreOf(list: { hasMore: boolean; loadMore: () => Promise<unknown>; loadingMore: boolean; query: { isFetchNextPageError: boolean } }): More {
  return { hasMore: list.hasMore, loadMore: list.loadMore, loadingMore: list.loadingMore, failed: list.query.isFetchNextPageError }
}

/** Columns of an expanded table (current schema only: snapshots=refs). */
function ColumnNodes({ cluster, wh, ns, table, depth, expanded, toggle }: { cluster: string; wh: string; ns: Namespace; table: string; depth: number; expanded: Set<string>; toggle: (id: string, open?: boolean) => void }) {
  const q = useTableRefs(cluster, wh, ns, table)
  if (q.isPending)
    return (
      <div className="flex h-6 items-center gap-1.5 text-[12px] text-subtle" style={{ paddingLeft: depth * INDENT + 24 }}>
        <LoaderCircle className="size-3 animate-spin" /> Loading columns…
      </div>
    )
  if (q.isError) return <div style={{ paddingLeft: depth * INDENT + 24 }}>{nodeError(q.error)}</div>
  const schema = currentSchema(q.data.metadata)
  const idents = new Set(schema?.['identifier-field-ids'] ?? [])
  const base = paths.table(cluster, wh, ns, table, 'schema')
  const field = (f: NestedField, d: number, prefix: string): ReactNode => {
    const kids = nestedFields(f.type)
    const id = `c:${wh}/${encodeNamespace(ns)}/${table}/${prefix}${f.id}`
    const open = expanded.has(id)
    return (
      <Row
        key={f.id}
        id={id}
        depth={d}
        to={`${base}&col=${f.id}`}
        active={false}
        expandable={!!kids}
        open={open}
        onToggle={() => toggle(id)}
        icon={idents.has(f.id) ? <KeyRound className="size-3.5 shrink-0 text-accent-text" aria-label="Row key" /> : <Columns3 className="size-3.5 shrink-0 text-subtle" aria-hidden />}
        label={f.name}
        trailing={typeLabel(f.type)}
        strong={f.required}
        dense
      >
        {kids && kids.map((k) => field(k, d + 1, `${prefix}${f.id}.`))}
      </Row>
    )
  }
  // Wide tables: top-level columns TREE_PAGE at a time.
  return (
    <Capped items={schema?.fields ?? []} depth={depth} moreId={`more:cols:${wh}/${encodeNamespace(ns)}/${table}`}>
      {(f) => field(f, depth, '')}
    </Capped>
  )
}

/** Tables and views of an expanded namespace (leaf rows). */
function LeafNodes({ cluster, wh, ns, depth, expanded, toggle }: { cluster: string; wh: string; ns: Namespace; depth: number; expanded: Set<string>; toggle: (id: string, open?: boolean) => void }) {
  const params = useParams()
  const activeNs = decodeNamespaceParam(params.ns)
  const here = params.wh === wh && sameNamespace(activeNs, ns)
  // Tables first, then views (each read TREE_PAGE at a time); views show once every table is listed.
  const tables = useTokenList(treeKeys.tables(cluster, wh, ns), (pageToken) => listTablesPage(cluster, wh, ns, { pageToken, pageSize: TREE_PAGE }), { staleTime: 30_000 })
  const views = useTokenList(treeKeys.views(cluster, wh, ns), (pageToken) => listViewsPage(cluster, wh, ns, { pageToken, pageSize: TREE_PAGE }), { staleTime: 30_000 })
  const tablesDone = !tables.hasMore && !tables.query.isPending
  const leaves = useMemo(
    () => [...tables.items.map((t) => ({ kind: 'table' as const, name: t.name })), ...(tablesDone ? views.items.map((v) => ({ kind: 'view' as const, name: v.name })) : [])],
    [tables.items, views.items, tablesDone],
  )
  const tablesMore = moreOf(tables)
  const viewsMore = moreOf(views)
  const more: More = tables.hasMore ? tablesMore : viewsMore
  return (
    <>
      {tables.query.isError && !tables.items.length && <div style={{ paddingLeft: depth * INDENT + 24 }}>{nodeError(tables.query.error)}</div>}
      <Capped items={leaves} depth={depth} moreId={`more:leaves:${wh}/${encodeNamespace(ns)}`} more={more}>
        {({ kind, name }) => {
          const id = `${kind === 'table' ? 't' : 'v'}:${wh}/${encodeNamespace(ns)}/${name}`
          const open = kind === 'table' && expanded.has(id)
          return (
            <Row
              key={id}
              id={id}
              depth={depth}
              to={kind === 'table' ? paths.table(cluster, wh, ns, name) : paths.view(cluster, wh, ns, name)}
              active={here && (kind === 'table' ? params.table === name : params.view === name)}
              expandable={kind === 'table'}
              open={open}
              onToggle={() => toggle(id)}
              icon={<EntityIcon kind={kind} />}
              label={name}
            >
              {open && <ColumnNodes cluster={cluster} wh={wh} ns={ns} table={name} depth={depth + 1} expanded={expanded} toggle={toggle} />}
            </Row>
          )
        }}
      </Capped>
    </>
  )
}

function useExpanded(cluster: string) {
  const key = `tree-expanded:${cluster}`
  const [expanded, setExpanded] = useState<Set<string>>(() => new Set(getPref<string[]>(key, [])))
  const toggle = (id: string, open?: boolean) =>
    setExpanded((prev) => {
      const next = new Set(prev)
      const want = open ?? !next.has(id)
      if (want) next.add(id)
      else next.delete(id)
      setPref(key, [...next].slice(-300))
      return next
    })
  return { expanded, toggle }
}

function nodeError(error: unknown) {
  const denied = error instanceof ApiError && error.isAccessDenied
  return (
    <Tooltip content={denied ? `No access${(error as ApiError).action ? ` (${(error as ApiError).action})` : ''}` : (error as Error)?.message}>
      <span className="flex h-6 items-center gap-1.5 text-[12px] text-subtle">
        {denied ? <LockKeyhole className="size-3.5" /> : <TriangleAlert className="size-3.5 text-warning" />}
        {denied ? 'No access' : 'Failed to load'}
      </span>
    </Tooltip>
  )
}

/**
 * One tree item (the row) followed by its children in a role="group" that the
 * item owns (aria-owns), so the hierarchy is exposed while the item's name and
 * visible text stay its own label. Keyboard handling lives on the tree (see
 * ExplorerTree).
 */
function Row({
  id,
  depth,
  to,
  active,
  expandable,
  open,
  onToggle,
  icon,
  label,
  loading,
  trailing,
  strong,
  dense,
  children,
}: {
  /** unique within the tree */
  id: string
  depth: number
  to: string
  active: boolean
  expandable: boolean
  open: boolean
  onToggle: () => void
  icon: ReactNode
  label: string
  loading?: boolean
  /** secondary text on the right (e.g. a column type) */
  trailing?: string
  strong?: boolean
  dense?: boolean
  children?: ReactNode
}) {
  const focusId = useContext(FocusCtx)
  const labelId = useId()
  const trailingId = useId()
  const groupId = useId()
  const group = open && children != null && children !== false
  return (
    <div>
      <div
        role="treeitem"
        data-tree-id={id}
        aria-level={depth + 1}
        aria-expanded={expandable ? open : undefined}
        aria-selected={active}
        aria-labelledby={trailing ? `${labelId} ${trailingId}` : labelId}
        aria-owns={group ? groupId : undefined}
        tabIndex={focusId === id ? 0 : -1}
        className={cn(
          'group relative flex items-center rounded-[5px] pr-1 focus-visible:outline-offset-[-2px]',
          dense ? 'h-6 text-[12px]' : 'h-7 text-[13px]',
          active ? 'bg-accent-subtle text-accent-text' : 'text-fg hover:bg-surface',
        )}
        style={{ paddingLeft: depth * INDENT + 2 }}
      >
        <button
          type="button"
          tabIndex={-1}
          data-toggle
          aria-label={open ? `Collapse ${label}` : `Expand ${label}`}
          onClick={onToggle}
          className={cn('flex size-5 shrink-0 items-center justify-center rounded text-subtle hover:text-fg', !expandable && 'invisible')}
        >
          {loading ? <LoaderCircle className="size-3 animate-spin" /> : <ChevronRight className={cn('size-3.5 transition-transform duration-150', open && 'rotate-90')} />}
        </button>
        <Link to={to} tabIndex={-1} onDoubleClick={onToggle} className="flex min-w-0 flex-1 items-center gap-1.5 py-1 focus-visible:outline-offset-[-2px]">
          {icon}
          <span id={labelId} className={cn('truncate', dense && 'font-mono', strong && 'font-semibold')}>
            {label}
          </span>
          {trailing && (
            <span id={trailingId} className="ml-auto max-w-[45%] shrink-0 truncate pl-2 font-mono text-[11px] text-subtle">
              {trailing}
            </span>
          )}
        </Link>
      </div>
      {group && (
        <div role="group" id={groupId}>
          {children}
        </div>
      )}
    </div>
  )
}

function NamespaceNodes({
  cluster,
  wh,
  parent,
  depth,
  expanded,
  toggle,
  activeWh,
  activeNs,
}: {
  cluster: string
  wh: string
  parent: Namespace
  depth: number
  expanded: Set<string>
  toggle: (id: string, open?: boolean) => void
  activeWh?: string
  activeNs: Namespace
}) {
  const params = useParams()
  const leafActive = !!(params.table || params.view)
  const list = useTokenList(
    treeKeys.namespaces(cluster, wh, parent),
    async (pageToken) => {
      const p = await listNamespacesPage(cluster, wh, parent, { pageToken, pageSize: TREE_PAGE })
      return { ...p, items: p.items.sort((a, b) => a[a.length - 1].localeCompare(b[b.length - 1])) }
    },
    { staleTime: 30_000 },
  )
  const { items, query: q } = list
  const more = moreOf(list)
  if (q.isPending) return null
  if (q.isError && !items.length) return <div style={{ paddingLeft: depth * INDENT + 24 }}>{nodeError(q.error)}</div>
  if (items.length === 0 && parent.length === 0) {
    return (
      <div className="flex h-6 items-center text-[12px] text-subtle" style={{ paddingLeft: depth * INDENT + 24 }}>
        No namespaces
      </div>
    )
  }
  return (
    <Capped items={items} depth={depth} moreId={`more:ns:${wh}/${encodeNamespace(parent)}`} more={more}>
      {(ns) => {
        const id = `${wh}/${encodeNamespace(ns)}`
        const open = expanded.has(id)
        const active = activeWh === wh && sameNamespace(ns, activeNs) && !leafActive
        return (
          <Row
            key={id}
            id={id}
            depth={depth}
            to={paths.namespace(cluster, wh, ns)}
            active={active}
            expandable
            open={open}
            onToggle={() => toggle(id)}
            icon={<EntityIcon kind="namespace" open={open} />}
            label={ns[ns.length - 1]}
          >
            {open && (
              <>
                <NamespaceNodes cluster={cluster} wh={wh} parent={ns} depth={depth + 1} expanded={expanded} toggle={toggle} activeWh={activeWh} activeNs={activeNs} />
                <LeafNodes cluster={cluster} wh={wh} ns={ns} depth={depth + 1} expanded={expanded} toggle={toggle} />
              </>
            )}
          </Row>
        )
      }}
    </Capped>
  )
}

const treeItems = (root: HTMLElement) => Array.from(root.querySelectorAll<HTMLElement>('[role="treeitem"]'))

export function ExplorerTree({ cluster }: { cluster: string }) {
  const params = useParams()
  const activeWh = params.wh
  const activeNs = useMemo(() => decodeNamespaceParam(params.ns), [params.ns])
  const { expanded, toggle } = useExpanded(cluster)
  const [filter, setFilter] = useState('')
  const [focusId, setFocusId] = useState<string | null>(null)
  const treeRef = useRef<HTMLDivElement>(null)
  const all = useTokenList(treeKeys.warehouses(cluster), (pageToken) => listWarehousesPage(cluster, { pageToken, pageSize: TREE_PAGE }), { staleTime: 30_000 })
  // While more warehouses exist than the loaded pages, the filter asks the server (AIStor's name search).
  const term = useDebounced(filter.trim().toLowerCase(), 250)
  const searching = !!term && (all.hasMore || all.query.isFetchNextPageError)
  const found = useTokenList(treeKeys.warehouseSearch(cluster, term), (pageToken) => listWarehousesPage(cluster, { pageToken, pageSize: TREE_PAGE, search: term }), {
    enabled: searching,
    staleTime: 30_000,
  })
  const list = searching ? found : all
  const q = list.query
  const more = moreOf(list)

  // Reveal the current route in the tree (expand its warehouse and ancestors).
  const nsKey = activeNs.join('\u001f')
  useEffect(() => {
    if (!activeWh) return
    toggle(activeWh, true)
    const upto = params.table || params.view ? activeNs.length : activeNs.length - 1
    for (let i = 1; i <= upto; i++) toggle(`${activeWh}/${encodeNamespace(activeNs.slice(0, i))}`, true)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [activeWh, nsKey, params.table, params.view])

  const warehouses = useMemo(() => {
    const f = filter.trim().toLowerCase()
    const out = list.items.filter((w) => !f || w.toLowerCase().includes(f))
    // A single page sorts as a whole; across pages, the catalog's order is kept.
    return list.query.data?.pages.length === 1 ? out.sort() : out
  }, [list.items, list.query.data, filter])

  // Keep exactly one tab stop: if the roving item is gone (collapsed, filtered
  // out, not loaded yet), fall back to the selected item or the first one.
  useLayoutEffect(() => {
    const root = treeRef.current
    if (!root) return
    const items = treeItems(root)
    if (focusId && items.some((el) => el.dataset.treeId === focusId)) return
    const next = (items.find((el) => el.getAttribute('aria-selected') === 'true') ?? items[0])?.dataset.treeId ?? null
    if (next !== focusId) setFocusId(next)
  }, [focusId, expanded, warehouses])

  /** ARIA tree keyboard model: arrows, Home/End, Enter opens. */
  const onKeyDown = (e: React.KeyboardEvent) => {
    const root = treeRef.current
    const target = e.target as HTMLElement
    const item = target.closest<HTMLElement>('[role="treeitem"]')
    if (!root || !item || e.altKey || e.ctrlKey || e.metaKey) return
    const items = treeItems(root)
    const i = items.indexOf(item)
    const focus = (el?: HTMLElement | null) => {
      if (!el) return
      setFocusId(el.dataset.treeId ?? null)
      el.focus()
    }
    const expandedAttr = item.getAttribute('aria-expanded')
    const toggleItem = () => item.querySelector<HTMLElement>('[data-toggle]')?.click()
    const owned = item.getAttribute('aria-owns')
    // The parent owns the group this item sits in.
    const parentGroup = item.parentElement?.closest<HTMLElement>('[role="group"]')
    switch (e.key) {
      case 'ArrowDown':
        focus(items[i + 1])
        break
      case 'ArrowUp':
        focus(items[i - 1])
        break
      case 'Home':
        focus(items[0])
        break
      case 'End':
        focus(items[items.length - 1])
        break
      case 'ArrowRight':
        if (expandedAttr === 'false') toggleItem()
        else if (expandedAttr === 'true' && owned) focus(document.getElementById(owned)?.querySelector<HTMLElement>('[role="treeitem"]'))
        break
      case 'ArrowLeft':
        if (expandedAttr === 'true') toggleItem()
        else if (parentGroup?.id) focus(root.querySelector<HTMLElement>(`[role="treeitem"][aria-owns="${parentGroup.id}"]`))
        break
      case 'Enter':
        if (target.tagName === 'A') return // the focused link opens itself
        if (item.dataset.more != null) {
          item.click()
          // Move to the first newly shown row, which takes the "Show more" row's
          // place once shown (after the next page arrives when one is read).
          let tries = 0
          const next = () => {
            const el = treeItems(root)[i]
            if (el && el.dataset.more == null) focus(el)
            else if (tries++ < 200) window.setTimeout(next, 50)
          }
          window.setTimeout(next)
        } else item.querySelector<HTMLElement>('a')?.click()
        break
      default:
        return
    }
    e.preventDefault()
  }

  return (
    <div className="flex min-h-0 flex-1 flex-col">
      <div className="flex items-center gap-1 px-3 pb-1.5 pt-3">
        <span className="flex-1 text-[11px] font-medium uppercase tracking-wide text-subtle">Explorer</span>
        <Tooltip content="Refresh">
          <button
            type="button"
            onClick={() => all.query.refetch()}
            className="rounded p-1 text-subtle hover:bg-surface hover:text-fg"
            aria-label="Refresh explorer"
          >
            <RefreshCw className={cn('size-3.5', all.query.isFetching && 'animate-spin')} />
          </button>
        </Tooltip>
      </div>
      <div className="px-2 pb-2">
        <div className="relative">
          <Search className="pointer-events-none absolute left-2 top-1/2 size-3.5 -translate-y-1/2 text-subtle" />
          <input
            value={filter}
            onChange={(e) => setFilter(e.target.value)}
            placeholder="Filter warehouses"
            aria-label="Filter warehouses"
            className="h-7 w-full rounded-[var(--radius-control)] border border-border-control bg-bg pl-7 pr-2 text-[12.5px] placeholder:text-subtle focus:border-accent focus:outline-none"
          />
        </div>
      </div>
      <FocusCtx.Provider value={focusId}>
        <div
          ref={treeRef}
          role="tree"
          aria-label="Catalog explorer"
          className="min-h-0 flex-1 overflow-y-auto px-2 pb-3"
          onKeyDown={onKeyDown}
          onFocus={(e) => {
            const id = (e.target as HTMLElement).closest<HTMLElement>('[role="treeitem"]')?.dataset.treeId
            if (id && id !== focusId) setFocusId(id)
          }}
        >
          {q.isPending &&
            Array.from({ length: 4 }).map((_, i) => (
              <div key={i} className="flex h-7 items-center gap-2 pl-6">
                <div className="h-3 w-24 animate-pulse rounded bg-surface" />
              </div>
            ))}
          {q.isError && !list.items.length && <div className="px-2">{nodeError(q.error)}</div>}
          {q.isSuccess && warehouses.length === 0 && !list.hasMore && (
            <p className="px-2 py-2 text-[12px] text-subtle">{filter ? 'No matching warehouses' : 'No warehouses you can access'}</p>
          )}
          <Capped key={searching ? `search:${term}` : 'all'} items={warehouses} depth={0} moreId="more:warehouses" more={more} fill={searching || !filter.trim()}>
            {(wh) => {
              const open = expanded.has(wh)
              return (
                <Row
                  key={wh}
                  id={wh}
                  depth={0}
                  to={paths.warehouse(cluster, wh)}
                  active={activeWh === wh && activeNs.length === 0}
                  expandable
                  open={open}
                  onToggle={() => toggle(wh)}
                  icon={<EntityIcon kind="warehouse" />}
                  label={wh}
                >
                  {open && <NamespaceNodes cluster={cluster} wh={wh} parent={[]} depth={1} expanded={expanded} toggle={toggle} activeWh={activeWh} activeNs={activeNs} />}
                </Row>
              )
            }}
          </Capped>
        </div>
      </FocusCtx.Provider>
    </div>
  )
}
