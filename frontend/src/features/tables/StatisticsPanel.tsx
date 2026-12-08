import { useEffect, useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { BarChart3, FileSearch, KeyRound, Lock, Trash2, TriangleAlert } from 'lucide-react'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { CopyText } from '@/components/ui/copy-button'
import { DataTable, type Column } from '@/components/ui/data-table'
import { Dialog, DialogBody, DialogContent, DialogFooter } from '@/components/ui/dialog'
import { Card, CardHeader } from '@/components/ui/layout'
import { Skeleton } from '@/components/ui/skeleton'
import { EmptyState, ErrorState } from '@/components/ui/states'
import { Checkbox } from '@/components/ui/switch'
import { statisticsFooter } from '@/lib/catalog'
import { formatBytes, formatDateTime, formatNumber } from '@/lib/format'
import { shortId, type TableIdentifier, type TableMetadata } from '@/lib/iceberg'
import type { Int64 } from '@/lib/json'
import type { Namespace } from '@/lib/namespace'
import {
  allColumnNames,
  blobTypeLabel,
  encryptionKeyRows,
  hasEncryptionMetadata,
  partitionStatisticsRows,
  removeStatisticsChange,
  snapshotsWithUnknownKey,
  statisticsRows,
  type BlobRow,
  type PartitionStatisticsRow,
  type StatisticsRow,
} from '@/lib/statistics'
import { CommitBar, type TableCommit } from './CommitBar'

interface Where {
  cluster: string
  wh: string
  ns: Namespace
  table: string
}

function SnapshotLabel({ id, snapshot, current }: { id: Int64; snapshot?: { 'timestamp-ms': number }; current: boolean }) {
  return (
    <span className="inline-flex flex-wrap items-center gap-1.5">
      <span className="font-mono text-[12px]" title={String(id)}>
        {shortId(id)}
      </span>
      {current && <Badge tone="accent">current</Badge>}
      {!snapshot && (
        <Badge tone="warning" dot>
          snapshot expired
        </Badge>
      )}
      {snapshot && <span className="text-[12px] text-muted">{formatDateTime(snapshot['timestamp-ms'])}</span>}
    </span>
  )
}

const blobCols: Column<BlobRow>[] = [
  { key: 'type', header: 'Statistic', cell: (b) => <span title={b.type}>{b.label}</span> },
  { key: 'cols', header: 'Columns', cell: (b) => <span className="font-mono text-[12px]">{b.columns.join(', ') || '—'}</span> },
  { key: 'ndv', header: 'Distinct values', align: 'right', cell: (b) => <span className="tabular">{b.ndv != null ? formatNumber(b.ndv) : '—'}</span> },
  {
    key: 'from',
    header: 'Computed from',
    cell: (b) => (
      <span className="font-mono text-[12px] text-muted" title={String(b.snapshotId)}>
        {shortId(b.snapshotId)}
        {b.sequenceNumber != null && ` · seq ${b.sequenceNumber}`}
      </span>
    ),
  },
  {
    key: 'props',
    header: 'Properties',
    cell: (b) =>
      b.properties.length ? (
        <span className="font-mono text-[11.5px] text-muted">{b.properties.map(([k, v]) => `${k}=${v}`).join(', ')}</span>
      ) : (
        <span className="text-subtle">—</span>
      ),
  },
]

/** The footer of one statistics file, read on demand by the server. */
function FooterDetails({ where, path, md }: { where: Where; path: string; md: TableMetadata }) {
  const q = useQuery({
    queryKey: ['statistics-footer', where.cluster, where.wh, where.ns, where.table, path],
    queryFn: () => statisticsFooter(where.cluster, where.wh, where.ns, where.table, path),
    retry: false,
    staleTime: 5 * 60_000,
  })
  if (q.isPending) return <Skeleton className="h-16" />
  if (q.isError) return <ErrorState error={q.error} compact />
  const f = q.data
  const names = allColumnNames(md)
  return (
    <div className="flex flex-col gap-2 rounded-[var(--radius-control)] border border-border bg-bg-subtle p-3 text-[12.5px]">
      <div className="flex flex-wrap gap-x-4 gap-y-1 text-muted">
        <span>
          Footer payload <span className="tabular text-fg">{formatBytes(f.payloadSize)}</span>
          {f.compressed && ' (LZ4)'}
        </span>
        {Object.entries(f.properties ?? {}).map(([k, v]) => (
          <span key={k}>
            {k} <span className="font-mono text-fg">{v}</span>
          </span>
        ))}
      </div>
      <table className="w-full text-[12px]">
        <thead>
          <tr className="text-left text-[11px] text-subtle">
            <th className="pb-1 font-medium">Blob</th>
            <th className="pb-1 font-medium">Columns</th>
            <th className="pb-1 text-right font-medium">Offset</th>
            <th className="pb-1 text-right font-medium">Length</th>
            <th className="pb-1 pl-3 font-medium">Compression</th>
          </tr>
        </thead>
        <tbody>
          {f.blobs.map((b, i) => (
            <tr key={i}>
              <td className="py-0.5" title={b.type}>
                {blobTypeLabel(b.type)}
              </td>
              <td className="py-0.5 font-mono">{b.fields.map((id) => names.get(id) ?? `#${id}`).join(', ')}</td>
              <td className="py-0.5 text-right tabular">{formatNumber(b.offset)}</td>
              <td className="py-0.5 text-right tabular">{formatBytes(b.length)}</td>
              <td className="py-0.5 pl-3 text-muted">{b.compressionCodec ?? 'none'}</td>
            </tr>
          ))}
        </tbody>
      </table>
      {f.problems?.map((p) => (
        <p key={p} className="flex items-center gap-1.5 text-warning">
          <TriangleAlert className="size-3.5 shrink-0" /> {p}
        </p>
      ))}
    </div>
  )
}

function StatisticsFileItem({ row, md, where, onRemove }: { row: StatisticsRow; md: TableMetadata; where: Where; onRemove: () => void }) {
  const [footer, setFooter] = useState(false)
  return (
    <li className="flex flex-col gap-2 px-4 py-3" aria-label={`Statistics of snapshot ${String(row.snapshotId)}`}>
      <div className="flex flex-wrap items-center gap-2">
        <SnapshotLabel id={row.snapshotId} snapshot={row.snapshot} current={row.current} />
        {row.partition && <Badge>+ partition statistics</Badge>}
        {row.keyMetadataLength != null && (
          <Badge tone="info">
            <Lock className="size-3" /> encrypted ({formatNumber(row.keyMetadataLength)}-byte key metadata)
          </Badge>
        )}
        <span className="ml-auto flex gap-1.5">
          <Button size="sm" variant="outline" aria-expanded={footer} onClick={() => setFooter((v) => !v)}>
            <FileSearch /> {footer ? 'Hide footer' : 'Read footer'}
          </Button>
          <Button size="sm" variant="danger-outline" onClick={onRemove}>
            <Trash2 /> Remove…
          </Button>
        </span>
      </div>
      <div className="flex flex-wrap items-center gap-x-4 gap-y-1 text-[12px] text-muted">
        <CopyText value={row.path} className="max-w-full" />
        <span>
          <span className="tabular text-fg">{formatBytes(row.size)}</span> · footer <span className="tabular text-fg">{formatBytes(row.footerSize)}</span>
        </span>
      </div>
      <DataTable columns={blobCols} rows={row.blobs} rowKey={(b) => `${b.type}|${b.columns.join(',')}|${String(b.snapshotId)}`} empty={<p className="p-3 text-[12px] text-subtle">The metadata lists no blobs.</p>} />
      {footer && <FooterDetails where={where} path={row.path} md={md} />}
    </li>
  )
}

/**
 * Table statistics registered in the metadata: Puffin statistics files
 * (`statistics`) and partition statistics files (`partition-statistics`),
 * with "Remove" through the regular commit path.
 */
export function StatisticsPanel({ md, where, id, commit }: { md: TableMetadata; where: Where; id: TableIdentifier; commit: TableCommit }) {
  const rows = statisticsRows(md)
  const parts = partitionStatisticsRows(md)
  const [removing, setRemoving] = useState<Int64 | null>(null)
  const partCols: Column<PartitionStatisticsRow>[] = [
    { key: 'snap', header: 'Snapshot', cell: (p) => <SnapshotLabel id={p.snapshotId} snapshot={p.snapshot} current={p.current} /> },
    { key: 'path', header: 'File', cell: (p) => <CopyText value={p.path} className="max-w-[520px]" /> },
    { key: 'size', header: 'Size', align: 'right', cell: (p) => <span className="tabular">{formatBytes(p.size)}</span> },
    {
      key: 'rm',
      header: <span className="sr-only">Actions</span>,
      align: 'right',
      cell: (p) => (
        <Button size="sm" variant="danger-outline" onClick={() => setRemoving(p.snapshotId)} aria-label={`Remove partition statistics of snapshot ${String(p.snapshotId)}`}>
          <Trash2 /> Remove…
        </Button>
      ),
    },
  ]
  return (
    <>
      <Card>
        <CardHeader
          title={
            <span className="flex items-center gap-2">
              <BarChart3 className="size-4 text-muted" />
              Statistics files
            </span>
          }
          description="Puffin files of column statistics (such as distinct-value sketches) that engines like Trino and Spark write with ANALYZE and use for query planning. Readers may ignore them."
        />
        {rows.length ? (
          <ul className="flex flex-col divide-y divide-border">
            {rows.map((r) => (
              <StatisticsFileItem key={r.path} row={r} md={md} where={where} onRemove={() => setRemoving(r.snapshotId)} />
            ))}
          </ul>
        ) : (
          <EmptyState icon={<BarChart3 />} title="No statistics files" className="m-4">
            Engines write them when statistics are computed, for example with <span className="font-mono">ANALYZE</span> in Trino or <span className="font-mono">compute_table_stats</span> in Spark.
          </EmptyState>
        )}
      </Card>
      {parts.length > 0 && (
        <Card>
          <CardHeader title="Partition statistics" description="Per-partition record, file and delete counts of a snapshot, in a data file registered in the metadata." />
          <DataTable columns={partCols} rows={parts} rowKey={(p) => p.path} />
        </Card>
      )}
      <RemoveStatisticsDialog md={md} id={id} commit={commit} snapshotId={removing} onOpenChange={(v) => !v && setRemoving(null)} />
    </>
  )
}

export function RemoveStatisticsDialog({
  md,
  id,
  commit,
  snapshotId,
  onOpenChange,
}: {
  md: TableMetadata
  id: TableIdentifier
  commit: TableCommit
  snapshotId: Int64 | null
  onOpenChange: (v: boolean) => void
}) {
  const open = snapshotId != null
  const stats = open ? (md.statistics ?? []).find((s) => String(s['snapshot-id']) === String(snapshotId)) : undefined
  const part = open ? (md['partition-statistics'] ?? []).find((s) => String(s['snapshot-id']) === String(snapshotId)) : undefined
  const [which, setWhich] = useState({ statistics: true, partition: true })
  useEffect(() => {
    if (open) {
      commit.reset()
      setWhich({ statistics: true, partition: true })
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, snapshotId])
  if (snapshotId == null) return null
  const chosen = { statistics: which.statistics && !!stats, partition: which.partition && !!part }
  const none = !chosen.statistics && !chosen.partition
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent title="Remove statistics" description={`Snapshot ${String(snapshotId)}`}>
        <DialogBody>
          <ul className="flex flex-col gap-2 text-[12.5px]">
            {stats && (
              <li className="flex items-start gap-2">
                <Checkbox id="rm-stats" checked={which.statistics} onCheckedChange={(v) => setWhich((w) => ({ ...w, statistics: v }))} disabled={!part} />
                <label htmlFor="rm-stats" className="min-w-0">
                  Statistics file <span className="text-muted">({stats['blob-metadata']?.length ?? 0} blobs, {formatBytes(stats['file-size-in-bytes'])})</span>
                  <span className="block break-all font-mono text-[11.5px] text-subtle">{stats['statistics-path']}</span>
                </label>
              </li>
            )}
            {part && (
              <li className="flex items-start gap-2">
                <Checkbox id="rm-part" checked={which.partition} onCheckedChange={(v) => setWhich((w) => ({ ...w, partition: v }))} disabled={!stats} />
                <label htmlFor="rm-part" className="min-w-0">
                  Partition statistics file <span className="text-muted">({formatBytes(part['file-size-in-bytes'])})</span>
                  <span className="block break-all font-mono text-[11.5px] text-subtle">{part['statistics-path']}</span>
                </label>
              </li>
            )}
          </ul>
          <p className="flex items-start gap-2 rounded-[var(--radius-control)] bg-warning-subtle px-3 py-2 text-[12.5px] text-warning">
            <TriangleAlert className="mt-0.5 size-4 shrink-0" />
            Query engines stop using these statistics for planning until they are computed again. Table data is not changed; the files stay in storage until table maintenance removes unreferenced files.
          </p>
        </DialogBody>
        <DialogFooter className="block">
          <CommitBar
            commit={commit}
            build={() => (none ? null : removeStatisticsChange(md, id, snapshotId, chosen))}
            disabled={none}
            onDone={() => onOpenChange(false)}
            onCancel={() => onOpenChange(false)}
            applyLabel="Remove statistics"
          />
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

/** v3 encryption keys and the snapshots that use them (read-only; key material stays opaque). */
export function EncryptionKeysCard({ md }: { md: TableMetadata }) {
  if (!hasEncryptionMetadata(md)) return null
  const keys = encryptionKeyRows(md)
  const unknown = snapshotsWithUnknownKey(md)
  return (
    <Card>
      <CardHeader
        title={
          <span className="flex items-center gap-2">
            <KeyRound className="size-4 text-muted" />
            Encryption keys
          </span>
        }
        description="Iceberg v3 table encryption keys listed in the metadata (read-only). Key metadata is encrypted by the table's key management and shown only by size."
      />
      <ul className="flex flex-col divide-y divide-border text-[12.5px]">
        {keys.map((k) => (
          <li key={k.keyId} className="flex flex-col gap-1 px-4 py-2.5">
            <div className="flex flex-wrap items-center gap-2">
              <span className="font-mono font-medium">{k.keyId}</span>
              {k.encryptedById && (
                <span className="text-muted">
                  wrapped by <span className="font-mono">{k.encryptedById}</span>
                </span>
              )}
              {k.metadataLength != null && <Badge>{formatNumber(k.metadataLength)}-byte key metadata</Badge>}
            </div>
            <div className="text-[12px] text-muted">
              {k.snapshots.length ? `Encrypts the manifest lists of ${formatNumber(k.snapshots.length)} snapshot${k.snapshots.length === 1 ? '' : 's'}` : 'Used by no snapshot'}
              {k.snapshots.length > 0 && (
                <span className="font-mono">
                  {' '}
                  ({k.snapshots.slice(0, 4).map(shortId).join(', ')}
                  {k.snapshots.length > 4 && ', …'})
                </span>
              )}
              {k.wraps.length > 0 && <> · wraps {k.wraps.join(', ')}</>}
              {k.propertyKeys.length > 0 && <> · properties: {k.propertyKeys.join(', ')}</>}
            </div>
          </li>
        ))}
        {unknown.length > 0 && (
          <li className="flex items-center gap-1.5 px-4 py-2.5 text-warning">
            <TriangleAlert className="size-3.5 shrink-0" />
            {formatNumber(unknown.length)} snapshot{unknown.length === 1 ? ' names a key' : 's name keys'} not listed in the metadata ({[...new Set(unknown.map((s) => s['key-id']))].join(', ')}).
          </li>
        )}
      </ul>
    </Card>
  )
}
