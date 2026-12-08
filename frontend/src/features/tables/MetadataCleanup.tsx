import { useEffect, useMemo, useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { Eraser, Layers, ListTree, ScanSearch } from 'lucide-react'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Dialog, DialogBody, DialogContent, DialogFooter } from '@/components/ui/dialog'
import { Card, CardHeader } from '@/components/ui/layout'
import { InlineError } from '@/components/ui/states'
import { Checkbox } from '@/components/ui/switch'
import { inspectTable } from '@/lib/catalog'
import { removeSchemasChange, removeSpecsChange, specUsageBlocked, unusedSchemas, unusedSpecs } from '@/lib/commits'
import { formatNumber } from '@/lib/format'
import { fieldNames, type TableIdentifier, type TableMetadata } from '@/lib/iceberg'
import { fieldExpression } from '@/lib/sources'
import type { Namespace } from '@/lib/namespace'
import { CommitBar, type TableCommit } from './CommitBar'

/** Most snapshots whose manifest lists are read to find the partition specs in use. */
export const MAX_SPEC_CHECK_SNAPSHOTS = 200
const CONCURRENCY = 4

/**
 * Partition spec ids used by any manifest of any snapshot in the metadata,
 * from each snapshot's manifest list (read by the server's inspect endpoint).
 */
export async function specsInUse(md: TableMetadata, read: (snapshot: string) => Promise<{ manifests: { specId: number }[] }>): Promise<{ used: number[]; snapshots: number; manifests: number }> {
  const ids = (md.snapshots ?? []).map((s) => String(s['snapshot-id']))
  const used = new Set<number>()
  let manifests = 0
  let next = 0
  const worker = async () => {
    while (next < ids.length) {
      const r = await read(ids[next++])
      manifests += r.manifests.length
      for (const m of r.manifests) used.add(m.specId)
    }
  }
  await Promise.all(Array.from({ length: Math.min(CONCURRENCY, ids.length) }, worker))
  return { used: [...used].sort((a, b) => a - b), snapshots: ids.length, manifests }
}

function useIdSelection(ids: number[]) {
  const key = ids.join(',')
  const [selected, setSelected] = useState<Set<number>>(() => new Set(ids))
  useEffect(() => setSelected(new Set(ids)), [key]) // eslint-disable-line react-hooks/exhaustive-deps
  const toggle = (i: number, on: boolean) => {
    const next = new Set(selected)
    if (on) next.add(i)
    else next.delete(i)
    setSelected(next)
  }
  return { selected: ids.filter((i) => selected.has(i)), toggle, has: (i: number) => selected.has(i) }
}

/**
 * Removes schemas and partition specs nothing uses any more (remove-schemas,
 * remove-partition-specs), so the metadata file stops growing with every
 * evolution. Conservative: anything a snapshot might use is kept.
 */
export function MetadataCleanup({ cluster, wh, ns, table, md, id, commit }: { cluster: string; wh: string; ns: Namespace; table: string; md: TableMetadata; id: TableIdentifier; commit: TableCommit }) {
  const schemas = useMemo(() => unusedSchemas(md), [md])
  const schemaSel = useIdSelection(schemas.ids)
  const [removing, setRemoving] = useState<'schemas' | 'specs' | null>(null)

  const snapIds = (md.snapshots ?? []).map((s) => String(s['snapshot-id']))
  const multipleSpecs = md['partition-specs'].length > 1
  const specBlocked = multipleSpecs ? specUsageBlocked(md, MAX_SPEC_CHECK_SNAPSHOTS) : null
  const [checking, setChecking] = useState(false)
  // Keyed by the snapshot set (not under the table key): which specs manifests use only changes with new snapshots.
  const usage = useQuery({
    queryKey: ['spec-usage', cluster, wh, ns.join('\u001f'), table, md['table-uuid'], snapIds.join(',')],
    queryFn: () => specsInUse(md, (snapshot) => inspectTable(cluster, wh, ns, table, { snapshot, files: 0 })),
    enabled: multipleSpecs && !specBlocked && (checking || snapIds.length === 0),
    staleTime: 10 * 60_000,
    retry: false,
  })
  const specIds = useMemo(() => (usage.data ? unusedSpecs(md, usage.data.used) : []), [md, usage.data])
  const specSel = useIdSelection(specIds)

  const names = useMemo(() => {
    const m = new Map<number, string>()
    for (const s of md.schemas) for (const [k, v] of fieldNames(s)) if (!m.has(k)) m.set(k, v)
    return m
  }, [md])
  const specLabel = (specId: number) => {
    const spec = md['partition-specs'].find((s) => s['spec-id'] === specId)
    return spec?.fields.length ? spec.fields.map((f) => fieldExpression(f, (id) => names.get(id) ?? `#${id}`)).join(', ') : 'unpartitioned'
  }

  return (
    <section className="flex flex-col gap-2" aria-labelledby="metadata-cleanup">
      <h3 id="metadata-cleanup" className="text-[12px] font-medium uppercase tracking-wide text-subtle">
        Metadata cleanup
      </h3>
      <div className="grid gap-3 lg:grid-cols-2">
        <Card>
          <CardHeader
            title={<span className="flex items-center gap-2"><ListTree className="size-4 text-muted" />Unused schemas</span>}
            description="Neither the current schema nor the schema of any snapshot."
          />
          <div className="flex flex-col gap-2 px-4 pb-4 pt-1 text-[12.5px]">
            {schemas.blocked ? (
              <p className="text-muted">{schemas.blocked}</p>
            ) : schemas.ids.length === 0 ? (
              <p className="text-muted">
                None: all {md.schemas.length} schema{md.schemas.length === 1 ? ' is' : 's are'} in use.
              </p>
            ) : (
              <>
                <ul className="flex flex-col gap-1" aria-label="Unused schemas">
                  {schemas.ids.map((i) => {
                    const s = md.schemas.find((x) => x['schema-id'] === i)!
                    return (
                      <li key={i} className="flex items-center gap-2">
                        <Checkbox label={`Remove schema ${i}`} checked={schemaSel.has(i)} onCheckedChange={(v) => schemaSel.toggle(i, v)} />
                        <span className="font-mono">schema {i}</span>
                        <span className="text-muted">
                          {s.fields.length} column{s.fields.length === 1 ? '' : 's'}
                        </span>
                      </li>
                    )
                  })}
                </ul>
                <div>
                  <Button size="sm" variant="outline" disabled={schemaSel.selected.length === 0} onClick={() => setRemoving('schemas')}>
                    <Eraser /> Remove {schemaSel.selected.length} schema{schemaSel.selected.length === 1 ? '' : 's'}…
                  </Button>
                </div>
              </>
            )}
          </div>
        </Card>
        <Card>
          <CardHeader
            title={<span className="flex items-center gap-2"><Layers className="size-4 text-muted" />Unused partition specs</span>}
            description="Not the default spec and not used by any manifest of any snapshot."
          />
          <div className="flex flex-col gap-2 px-4 pb-4 pt-1 text-[12.5px]">
            {!multipleSpecs ? (
              <p className="text-muted">None: the table has only its default spec.</p>
            ) : specBlocked ? (
              <p className="text-muted">{specBlocked}</p>
            ) : !usage.data && !usage.isFetching && !usage.isError ? (
              <>
                <p className="text-muted">
                  Which specs are in use is recorded in the manifest list of each snapshot. Checking reads the {formatNumber(snapIds.length)} manifest list{snapIds.length === 1 ? '' : 's'} (and their manifests) with your credentials.
                </p>
                <div>
                  <Button size="sm" variant="outline" onClick={() => setChecking(true)}>
                    <ScanSearch /> Check manifests
                  </Button>
                </div>
              </>
            ) : usage.isFetching && !usage.data ? (
              <p role="status" className="text-muted">
                Reading the manifest lists of {formatNumber(snapIds.length)} snapshot{snapIds.length === 1 ? '' : 's'}…
              </p>
            ) : usage.isError ? (
              <>
                <p className="text-muted">The manifests could not be read, so no spec is offered for removal.</p>
                <InlineError error={usage.error} />
              </>
            ) : (
              <>
                <ul className="flex flex-col gap-1" aria-label="Partition specs">
                  {md['partition-specs'].map((s) => {
                    const i = s['spec-id']
                    const unused = specIds.includes(i)
                    return (
                      <li key={i} className="flex items-center gap-2">
                        {unused ? <Checkbox label={`Remove spec ${i}`} checked={specSel.has(i)} onCheckedChange={(v) => specSel.toggle(i, v)} /> : <span className="size-4 shrink-0" aria-hidden />}
                        <span className="font-mono">spec {i}</span>
                        <span className="truncate font-mono text-[12px] text-muted">{specLabel(i)}</span>
                        <span className="ml-auto">
                          {i === md['default-spec-id'] ? <Badge tone="accent">default</Badge> : unused ? <Badge>unused</Badge> : <Badge tone="info">used by manifests</Badge>}
                        </span>
                      </li>
                    )
                  })}
                </ul>
                <p className="text-[12px] text-muted">
                  {snapIds.length === 0 ? 'The table has no snapshots, so no manifest uses any spec.' : `Checked the manifest lists of ${formatNumber(usage.data!.snapshots)} snapshot${usage.data!.snapshots === 1 ? '' : 's'}.`}
                </p>
                {specIds.length > 0 && (
                  <div>
                    <Button size="sm" variant="outline" disabled={specSel.selected.length === 0} onClick={() => setRemoving('specs')}>
                      <Eraser /> Remove {specSel.selected.length} spec{specSel.selected.length === 1 ? '' : 's'}…
                    </Button>
                  </div>
                )}
              </>
            )}
          </div>
        </Card>
      </div>
      {removing === 'schemas' && (
        <RemoveDialog
          title={`Remove ${schemaSel.selected.length} unused schema${schemaSel.selected.length === 1 ? '' : 's'}`}
          items={schemaSel.selected.map((i) => `schema ${i}`)}
          commit={commit}
          onClose={() => setRemoving(null)}
          build={() => removeSchemasChange(md, id, schemaSel.selected)}
          applyLabel="Remove schemas"
        >
          Removes them from the table metadata (remove-schemas). No snapshot was written with them, and the current schema stays. The Schema tab then no longer shows them in the history. If the current schema changes or a branch gets a new
          snapshot after you opened this page, the change is rejected.
        </RemoveDialog>
      )}
      {removing === 'specs' && usage.data && (
        <RemoveDialog
          title={`Remove ${specSel.selected.length} unused partition spec${specSel.selected.length === 1 ? '' : 's'}`}
          items={specSel.selected.map((i) => `spec ${i} · ${specLabel(i)}`)}
          commit={commit}
          onClose={() => setRemoving(null)}
          build={() => removeSpecsChange(md, id, specSel.selected, usage.data!.used)}
          applyLabel="Remove specs"
        >
          Removes them from the table metadata (remove-partition-specs). No manifest of any snapshot uses them, and the default spec stays. If the default spec changes or a branch gets a new snapshot after you checked, the change is rejected.
        </RemoveDialog>
      )}
    </section>
  )
}

function RemoveDialog({ title, items, children, commit, build, onClose, applyLabel }: { title: string; items: string[]; children: React.ReactNode; commit: TableCommit; build: () => ReturnType<typeof removeSchemasChange>; onClose: () => void; applyLabel: string }) {
  useEffect(() => {
    commit.reset()
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [])
  return (
    <Dialog open onOpenChange={(v) => !v && onClose()}>
      <DialogContent title={title}>
        <DialogBody>
          <ul className="rounded-[var(--radius-control)] border border-border font-mono text-[12px]">
            {items.map((x) => (
              <li key={x} className="border-b border-border px-3 py-1.5 last:border-0">
                {x}
              </li>
            ))}
          </ul>
          <p className="text-[12.5px]">{children}</p>
        </DialogBody>
        <DialogFooter className="block">
          <CommitBar commit={commit} build={build} onDone={onClose} onCancel={onClose} applyLabel={applyLabel} />
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
