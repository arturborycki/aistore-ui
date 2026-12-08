import { useEffect, useMemo, useRef, useState } from 'react'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { CircleCheck, CircleX, History, TriangleAlert } from 'lucide-react'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Dialog, DialogBody, DialogContent, DialogFooter } from '@/components/ui/dialog'
import { Skeleton } from '@/components/ui/skeleton'
import { ErrorState } from '@/components/ui/states'
import { Checkbox } from '@/components/ui/switch'
import { useToast } from '@/components/ui/toast'
import { commitTableChange, LIST_ALL_MAX, listAllTables, loadTable } from '@/lib/catalog'
import { POSITION_DELETES_IN_V3, preflightSummary, upgradeFormatChange, upgradePreflight, V3_COMPATIBILITY_NOTE } from '@/lib/commits'
import { mapLimit } from '@/lib/limit'
import { namespaceLabel, type Namespace } from '@/lib/namespace'
import { invalidateCluster } from '@/features/warehouses/WarehouseDialogs'

const TARGET = 3

/** `deletes`: the preflight finding (position deletes on a branch head), from snapshot summaries. */
type Row = { name: string; version?: number; deletes?: string | null; error?: string }
type Outcome = { ok: true } | { ok: false; error: string }

const message = (e: unknown) => (e instanceof Error ? e.message : String(e))

/**
 * Upgrades the tables of a namespace to Iceberg format v3, one commit per
 * table (each with assert-table-uuid), so one failure does not stop the rest.
 */
export function UpgradeTablesDialog({ cluster, wh, ns, open, onOpenChange }: { cluster: string; wh: string; ns: Namespace; open: boolean; onOpenChange: (v: boolean) => void }) {
  const qc = useQueryClient()
  const toast = useToast()
  const [selected, setSelected] = useState<Set<string>>(new Set())
  const [outcomes, setOutcomes] = useState<Map<string, Outcome>>(new Map())
  const [running, setRunning] = useState(false)
  const cancelled = useRef(false)

  // Each table's format version comes from its metadata (refs only, to keep it small).
  const scan = useQuery({
    queryKey: ['upgrade-scan', cluster, wh, ns],
    enabled: open,
    staleTime: 0,
    gcTime: 0,
    queryFn: async (): Promise<{ rows: Row[]; truncated: boolean }> => {
      // Every table must be checked: list them all, up to LIST_ALL_MAX (said below when cut).
      const { items: ids, truncated } = await listAllTables(cluster, wh, ns)
      const rows = await mapLimit(ids, 6, async (id): Promise<Row> => {
        try {
          // 'refs' keeps the branch heads, whose summaries the preflight reads.
          const r = await loadTable(cluster, wh, ns, id.name, 'refs')
          return { name: id.name, version: r.metadata['format-version'], deletes: preflightSummary(upgradePreflight(r.metadata, TARGET)) }
        } catch (e) {
          return { name: id.name, error: message(e) }
        }
      })
      return { rows, truncated }
    },
  })
  const rows = useMemo(() => scan.data?.rows ?? [], [scan.data])
  const upgradable = rows.filter((r) => r.version != null && r.version < TARGET)
  const withDeletes = upgradable.filter((r) => r.deletes).length

  useEffect(() => {
    if (open && scan.data) setSelected(new Set(scan.data.rows.filter((r) => r.version != null && r.version < TARGET).map((r) => r.name)))
  }, [open, scan.data])
  useEffect(() => {
    if (!open) {
      setOutcomes(new Map())
      setRunning(false)
    }
  }, [open])

  const run = async () => {
    cancelled.current = false
    setRunning(true)
    setOutcomes(new Map())
    const names = upgradable.filter((r) => selected.has(r.name)).map((r) => r.name)
    const results = await mapLimit(names, 4, async (name) => {
      if (cancelled.current) return false
      let out: Outcome
      try {
        // Reload so the commit asserts the table as it is now.
        const { metadata } = await loadTable(cluster, wh, ns, name, 'refs')
        if (metadata['format-version'] < TARGET) await commitTableChange(cluster, wh, upgradeFormatChange(metadata, { namespace: ns, name }, TARGET))
        out = { ok: true }
      } catch (e) {
        out = { ok: false, error: message(e) }
      }
      setOutcomes((m) => new Map(m).set(name, out))
      return out.ok
    })
    setRunning(false)
    invalidateCluster(qc, cluster)
    const ok = results.filter(Boolean).length
    const failed = names.length - ok
    if (failed === 0) toast.success(`Upgraded ${ok} table${ok === 1 ? '' : 's'} to Iceberg v${TARGET}`)
    else toast.error(`${failed} of ${names.length} upgrades did not complete`, 'See the list for the reasons.')
  }

  const done = outcomes.size > 0 && !running
  const toggle = (name: string, v: boolean) =>
    setSelected((s) => {
      const n = new Set(s)
      if (v) n.add(name)
      else n.delete(name)
      return n
    })
  const count = upgradable.filter((r) => selected.has(r.name)).length

  return (
    <Dialog
      open={open}
      onOpenChange={(v) => {
        if (!v) cancelled.current = true
        onOpenChange(v)
      }}
    >
      <DialogContent title={`Upgrade tables to Iceberg v${TARGET}`} description={<span className="font-mono">{wh}.{namespaceLabel(ns)}</span>} wide>
        <DialogBody>
          {scan.isError ? (
            <ErrorState error={scan.error} compact onRetry={() => scan.refetch()} />
          ) : scan.isPending ? (
            <Skeleton className="h-40" />
          ) : rows.length === 0 ? (
            <p className="text-[12.5px] text-muted">This namespace has no tables.</p>
          ) : (
            <>
              <div className="flex items-center gap-3 text-[12.5px] text-muted">
                <span>
                  {rows.length} table{rows.length === 1 ? '' : 's'}; {upgradable.length} below v{TARGET}. Tables in child namespaces are not included.
                  {scan.data?.truncated && ` Only the first ${LIST_ALL_MAX.toLocaleString()} tables of this namespace are listed.`}
                </span>
                {upgradable.length > 0 && !running && !done && (
                  <span className="ml-auto flex gap-2">
                    <Button size="sm" variant="ghost" onClick={() => setSelected(new Set(upgradable.map((r) => r.name)))}>
                      Select all
                    </Button>
                    <Button size="sm" variant="ghost" onClick={() => setSelected(new Set())}>
                      Select none
                    </Button>
                  </span>
                )}
              </div>
              <ul className="max-h-72 overflow-y-auto rounded-[var(--radius-control)] border border-border text-[12.5px]">
                {rows.map((r) => {
                  const o = outcomes.get(r.name)
                  const can = r.version != null && r.version < TARGET
                  return (
                    <li key={r.name} className="flex items-center gap-3 border-b border-border px-3 py-1.5 last:border-0">
                      <Checkbox aria-label={`Upgrade ${r.name}`} checked={can && selected.has(r.name)} disabled={!can || running || done} onCheckedChange={(v) => toggle(r.name, v)} />
                      <span className="font-mono">{r.name}</span>
                      {r.version != null && <Badge tone={r.version >= TARGET ? 'success' : 'neutral'}>v{r.version}</Badge>}
                      {r.deletes && can && !o && (
                        <span className="flex min-w-0 items-center gap-1 text-warning" title={r.deletes}>
                          <TriangleAlert className="size-3.5 shrink-0" />
                          <span className="truncate">{r.deletes}</span>
                        </span>
                      )}
                      <span className="ml-auto flex min-w-0 items-center gap-1.5">
                        {r.error && <span className="truncate text-danger" title={r.error}>could not load: {r.error}</span>}
                        {o?.ok && (
                          <span className="flex items-center gap-1 text-success">
                            <CircleCheck className="size-3.5" /> v{TARGET}
                          </span>
                        )}
                        {o && !o.ok && (
                          <span className="flex min-w-0 items-center gap-1 text-danger" title={o.error}>
                            <CircleX className="size-3.5 shrink-0" /> <span className="truncate">{o.error}</span>
                          </span>
                        )}
                        {!o && running && selected.has(r.name) && can && <span className="text-subtle">waiting…</span>}
                      </span>
                    </li>
                  )
                })}
              </ul>
              {withDeletes > 0 && (
                <p className="flex items-start gap-2 rounded-[var(--radius-control)] border border-warning/40 px-3 py-2 text-[12.5px] text-warning">
                  <TriangleAlert className="mt-0.5 size-4 shrink-0" />
                  <span>
                    {withDeletes} table{withDeletes === 1 ? ' has' : 's have'} position deletes (see the list). {POSITION_DELETES_IN_V3}
                  </span>
                </p>
              )}
              <p className="flex items-start gap-2 rounded-[var(--radius-control)] bg-warning-subtle px-3 py-2 text-[12.5px] text-warning">
                <History className="mt-0.5 size-4 shrink-0" />
                <span>
                  Upgrading cannot be undone. {V3_COMPATIBILITY_NOTE} Each table is upgraded on its own, so a failure leaves the others upgraded.
                </span>
              </p>
            </>
          )}
        </DialogBody>
        <DialogFooter>
          <Button variant="ghost" onClick={() => onOpenChange(false)}>
            {done ? 'Close' : 'Cancel'}
          </Button>
          {!done && (
            <Button variant="primary" disabled={count === 0} loading={running} onClick={() => void run()}>
              Upgrade {count} table{count === 1 ? '' : 's'}
            </Button>
          )}
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
