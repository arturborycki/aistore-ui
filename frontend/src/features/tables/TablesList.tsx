import { useEffect, useMemo, useState } from 'react'
import { Link, useNavigate } from 'react-router'
import { CreateViewDialog, RegisterDialog } from '@/features/views/ViewEditors'
import { Ellipsis, Eye, FileUp, Pencil, Plus, Search, Table2, Trash2 } from 'lucide-react'
import { Button } from '@/components/ui/button'
import { DataTable, Pagination, type Column } from '@/components/ui/data-table'
import { InlineColumns } from './InlineColumns'
import { Menu, MenuContent, MenuItem, MenuSeparator, MenuTrigger } from '@/components/ui/dropdown'
import { EntityIcon } from '@/components/ui/entity-icon'
import { Input } from '@/components/ui/input'
import { EmptyState, ErrorState } from '@/components/ui/states'
import { LIST_ALL_MAX, listTables, listViewsPage, type EntryStats } from '@/lib/catalog'
import { formatBytes, formatCompact, formatNumber } from '@/lib/format'
import type { TableIdentifier } from '@/lib/iceberg'
import type { Namespace } from '@/lib/namespace'
import { useTokenList } from '@/lib/paged'
import { qk } from '@/lib/queryKeys'
import { useStatsList } from '@/lib/useStatsList'
import { paths } from '@/layout/paths'
import { DropTableDialog, DropViewDialog, RenameDialog } from './EntityDialogs'
import { useLoadCapabilities } from '@/features/load/useLoad'
import { canLoad } from '@/lib/load'

interface Row {
  id: TableIdentifier
  stats?: EntryStats
}

/** Views read per request. */
export const VIEWS_PAGE = 200

type Pending = { kind: 'rename-table' | 'drop-table' | 'rename-view' | 'drop-view'; name: string } | null

function RowMenu({ name, onOpen, onRename, onDrop }: { name: string; onOpen: () => void; onRename: () => void; onDrop: () => void }) {
  return (
    <Menu>
      <MenuTrigger asChild>
        <Button size="icon-sm" variant="ghost" aria-label={`Actions for ${name}`} className="opacity-0 group-hover:opacity-100 focus:opacity-100 data-[state=open]:opacity-100">
          <Ellipsis />
        </Button>
      </MenuTrigger>
      <MenuContent>
        <MenuItem icon={<Eye />} onSelect={onOpen}>Open</MenuItem>
        <MenuItem icon={<Pencil />} onSelect={onRename}>Rename or move…</MenuItem>
        <MenuSeparator />
        <MenuItem icon={<Trash2 />} danger onSelect={onDrop}>Drop…</MenuItem>
      </MenuContent>
    </Menu>
  )
}

export function TablesList({ cluster, wh, ns }: { cluster: string; wh: string; ns: Namespace }) {
  const navigate = useNavigate()
  const [pending, setPending] = useState<Pending>(null)
  const loadable = canLoad(useLoadCapabilities())
  const list = useStatsList(qk.tables(cluster, wh, ns), (p) => listTables(cluster, wh, ns, p), 50)
  const data = list.query.data
  const rows: Row[] = (data?.items ?? []).map((id) => ({ id, stats: data?.stats[id.name] }))
  const columns: Column<Row>[] = [
    {
      key: 'name',
      header: 'Name',
      sortKey: 'name',
      cell: (r) => (
        <span className="flex items-center gap-2">
          <EntityIcon kind="table" />
          <Link to={paths.table(cluster, wh, ns, r.id.name)} className="rounded-[3px] font-mono text-[12.5px] font-medium hover:text-accent-text hover:underline">
            {r.id.name}
          </Link>
        </span>
      ),
    },
    { key: 'records', header: 'Records', sortKey: 'records', align: 'right', cell: (r) => <span title={formatNumber(r.stats?.records)}>{formatCompact(r.stats?.records)}</span> },
    { key: 'size', header: 'Size', sortKey: 'size', align: 'right', cell: (r) => formatBytes(r.stats?.size) },
  ]
  return (
    <div className="flex flex-col gap-3">
      <div className="flex flex-wrap items-center gap-2">
        <div className="relative w-72">
          <Search className="pointer-events-none absolute left-2.5 top-1/2 size-3.5 -translate-y-1/2 text-subtle" />
          <Input value={list.search} onChange={(e) => list.setSearch(e.target.value)} placeholder="Search tables" aria-label="Search tables" className="pl-8" />
        </div>
        <div className="flex-1" />
        <RegisterDialog kind="table" cluster={cluster} wh={wh} ns={ns} />
        {loadable && (
          <Link to={`${paths.createTable(cluster, wh, ns)}?source=file`} className="inline-flex h-7 items-center gap-1.5 rounded-[var(--radius-control)] border border-border bg-bg px-2.5 text-[12px] font-medium text-fg hover:bg-surface [&_svg]:size-4">
            <FileUp /> From a file
          </Link>
        )}
        <Link to={paths.createTable(cluster, wh, ns)} className="inline-flex h-7 items-center gap-1.5 rounded-[var(--radius-control)] bg-accent px-2.5 text-[12px] font-medium text-accent-fg hover:bg-accent-hover [&_svg]:size-4">
          <Plus /> New table
        </Link>
      </div>
      {list.query.isError ? (
        <ErrorState error={list.query.error} onRetry={() => list.query.refetch()} />
      ) : (
        <div>
          <DataTable
            columns={columns}
            rows={rows}
            rowKey={(r) => r.id.name}
            loading={list.query.isPending}
            sort={list.sort}
            onSort={list.setSort}
            onRowClick={(r) => navigate(paths.table(cluster, wh, ns, r.id.name))}
            expandable={{ label: (r) => `columns of ${r.id.name}`, render: (r) => <InlineColumns cluster={cluster} wh={wh} ns={ns} table={r.id.name} /> }}
            rowActions={(r) => (
              <RowMenu
                name={r.id.name}
                onOpen={() => navigate(paths.table(cluster, wh, ns, r.id.name))}
                onRename={() => setPending({ kind: 'rename-table', name: r.id.name })}
                onDrop={() => setPending({ kind: 'drop-table', name: r.id.name })}
              />
            )}
            empty={
              <EmptyState icon={<Table2 />} title={list.search ? 'No matching tables' : 'No tables in this namespace'} className="m-3 border-0">
                {list.search ? 'Try a different search.' : (
                  <>
                    Create tables with any Iceberg engine pointed at <span className="font-mono">/_iceberg</span> with warehouse <span className="font-mono">{wh}</span>, for example Spark, Trino or PyIceberg.
                  </>
                )}
              </EmptyState>
            }
          />
          <Pagination page={list.page} pageSize={list.pageSize} total={data?.total ?? null} count={rows.length} onPage={list.setPage} />
        </div>
      )}
      {pending?.kind === 'rename-table' && (
        <RenameDialog kind="table" cluster={cluster} wh={wh} ns={ns} name={pending.name} open onOpenChange={(v) => !v && setPending(null)} onRenamed={(nns, n) => navigate(paths.table(cluster, wh, nns, n))} />
      )}
      {pending?.kind === 'drop-table' && <DropTableDialog cluster={cluster} wh={wh} ns={ns} name={pending.name} open onOpenChange={(v) => !v && setPending(null)} />}
    </div>
  )
}

export function ViewsList({ cluster, wh, ns }: { cluster: string; wh: string; ns: Namespace }) {
  const navigate = useNavigate()
  const [pending, setPending] = useState<Pending>(null)
  const [filter, setFilter] = useState('')
  // Views are read VIEWS_PAGE at a time; AIStor has no server-side filter for
  // views, so filtering reads the remaining pages (up to LIST_ALL_MAX).
  const list = useTokenList(qk.views(cluster, wh, ns), (pageToken) => listViewsPage(cluster, wh, ns, { pageToken, pageSize: VIEWS_PAGE }))
  const q = list.query
  const f = filter.toLowerCase()
  const rows = useMemo(() => (f ? list.items.filter((v) => v.name.toLowerCase().includes(f)) : list.items), [list.items, f])
  const capped = list.items.length >= LIST_ALL_MAX
  const { loadMore } = list
  useEffect(() => {
    if (f && list.hasMore && !list.loadingMore && !q.isError && !capped) void loadMore()
  }, [f, list.hasMore, list.loadingMore, q.isError, capped, loadMore])
  return (
    <div className="flex flex-col gap-3">
      <div className="flex flex-wrap items-center gap-2">
        <div className="relative w-72">
          <Search className="pointer-events-none absolute left-2.5 top-1/2 size-3.5 -translate-y-1/2 text-subtle" />
          <Input value={filter} onChange={(e) => setFilter(e.target.value)} placeholder="Filter views" aria-label="Filter views" className="pl-8" />
        </div>
        <div className="flex-1" />
        <RegisterDialog kind="view" cluster={cluster} wh={wh} ns={ns} />
        <CreateViewDialog cluster={cluster} wh={wh} ns={ns} />
      </div>
      {q.isError ? (
        <ErrorState error={q.error} onRetry={() => q.refetch()} />
      ) : (
        <DataTable
          columns={[
            {
              key: 'name',
              header: 'Name',
              cell: (r: TableIdentifier) => (
                <span className="flex items-center gap-2">
                  <EntityIcon kind="view" />
                  <Link to={paths.view(cluster, wh, ns, r.name)} className="rounded-[3px] font-mono text-[12.5px] font-medium hover:text-accent-text hover:underline">
                    {r.name}
                  </Link>
                </span>
              ),
            },
          ]}
          rows={rows}
          rowKey={(r) => r.name}
          loading={q.isPending}
          onRowClick={(r) => navigate(paths.view(cluster, wh, ns, r.name))}
          rowActions={(r) => (
            <RowMenu
              name={r.name}
              onOpen={() => navigate(paths.view(cluster, wh, ns, r.name))}
              onRename={() => setPending({ kind: 'rename-view', name: r.name })}
              onDrop={() => setPending({ kind: 'drop-view', name: r.name })}
            />
          )}
          empty={
            list.hasMore && f ? undefined : (
              <EmptyState icon={<Eye />} title={filter ? 'No matching views' : 'No views in this namespace'} className="m-3 border-0">
                {filter ? 'Try a different filter.' : 'Views are saved SQL queries created by engines such as Spark or Trino.'}
              </EmptyState>
            )
          }
        />
      )}
      {list.hasMore && !q.isError && (
        <div className="flex flex-wrap items-center justify-between gap-2 px-1 text-[12px] text-muted">
          <span aria-live="polite" className="tabular">
            {f ? (capped ? `Filtered the first ${list.items.length.toLocaleString()} views` : `Filtering… ${list.items.length.toLocaleString()} views read`) : `${list.items.length.toLocaleString()} views loaded`}
          </span>
          {!f && (
            <Button size="sm" variant="outline" disabled={list.loadingMore} onClick={() => void list.loadMore()}>
              {list.loadingMore ? 'Loading…' : 'Load more views'}
            </Button>
          )}
        </div>
      )}
      {pending?.kind === 'rename-view' && (
        <RenameDialog kind="view" cluster={cluster} wh={wh} ns={ns} name={pending.name} open onOpenChange={(v) => !v && setPending(null)} onRenamed={(nns, n) => navigate(paths.view(cluster, wh, nns, n))} />
      )}
      {pending?.kind === 'drop-view' && <DropViewDialog cluster={cluster} wh={wh} ns={ns} name={pending.name} open onOpenChange={(v) => !v && setPending(null)} />}
    </div>
  )
}
