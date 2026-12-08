import { useMemo, useState } from 'react'
import { Download, FileJson } from 'lucide-react'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { CopyText } from '@/components/ui/copy-button'
import { JsonView } from '@/components/ui/json-view'
import { Card, CardHeader } from '@/components/ui/layout'
import { formatDateTime, formatNumber } from '@/lib/format'
import type { Snapshot } from '@/lib/iceberg'
import { stringifyJSON, type Int64 } from '@/lib/json'

/** Snapshot-log entries rendered at a time. */
const LOG_PAGE = 100

/**
 * The table's snapshot log: every change of the current snapshot of main, in
 * order (commits, rollbacks, set-current). Entries whose snapshot has since
 * been expired are marked.
 */
function SnapshotLog({ log, snapshots, current }: { log: { 'snapshot-id': Int64; 'timestamp-ms': number }[]; snapshots?: Snapshot[]; current?: Int64 | null }) {
  const live = useMemo(() => new Set((snapshots ?? []).map((s) => String(s['snapshot-id']))), [snapshots])
  const [shown, setShown] = useState(LOG_PAGE)
  const newest = useMemo(() => [...log].reverse(), [log])
  const visible = newest.slice(0, shown)
  return (
    <Card>
      <CardHeader title="Snapshot log" description={`Changes of the current snapshot of main, newest first (${formatNumber(log.length)})`} />
      <ol className="max-h-[50vh] overflow-auto" aria-label="Snapshot log">
        {visible.map((e, i) => (
          <li key={`${String(e['snapshot-id'])}-${e['timestamp-ms']}-${i}`} className="flex flex-wrap items-center gap-x-3 gap-y-0.5 border-b border-border px-4 py-2 last:border-0">
            <span className="text-[12px] text-muted">{formatDateTime(e['timestamp-ms'])}</span>
            <span className="font-mono text-[12px]">{String(e['snapshot-id'])}</span>
            {i === 0 && current != null && String(current) === String(e['snapshot-id']) && <Badge tone="accent">current</Badge>}
            {!live.has(String(e['snapshot-id'])) && <Badge>expired</Badge>}
          </li>
        ))}
      </ol>
      {newest.length > visible.length && (
        <div className="flex items-center justify-between gap-2 border-t border-border px-4 py-2.5 text-[12px] text-muted">
          <span aria-live="polite">
            Showing {formatNumber(visible.length)} of {formatNumber(newest.length)}
          </span>
          <Button size="sm" variant="outline" onClick={() => setShown((n) => n + LOG_PAGE)}>
            Show older
          </Button>
        </div>
      )}
    </Card>
  )
}

/** Raw (credential-redacted) metadata document plus the metadata-file history and, for tables, the snapshot log. */
export function MetadataTab({
  name,
  metadata,
  location,
  log,
  snapshotLog,
  snapshots,
  currentSnapshot,
}: {
  name: string
  metadata: unknown
  location?: string | null
  log?: { 'metadata-file': string; 'timestamp-ms': number }[]
  snapshotLog?: { 'snapshot-id': Int64; 'timestamp-ms': number }[]
  snapshots?: Snapshot[]
  currentSnapshot?: Int64 | null
}) {
  const download = () => {
    const pretty = JSON.stringify(JSON.parse(stringifyJSON(metadata)), null, 2)
    const url = URL.createObjectURL(new Blob([pretty], { type: 'application/json' }))
    const a = document.createElement('a')
    a.href = url
    a.download = `${name}.metadata.json`
    a.click()
    window.setTimeout(() => URL.revokeObjectURL(url), 1000)
  }
  return (
    <div className="grid gap-4 xl:grid-cols-[minmax(0,1.6fr)_minmax(0,1fr)]">
      <Card>
        <CardHeader
          title={<span className="flex items-center gap-2"><FileJson className="size-4 text-muted" />Metadata</span>}
          description="As returned by the catalog, with any storage credentials removed by the server."
          actions={
            <Button size="sm" variant="outline" onClick={download}>
              <Download /> Download
            </Button>
          }
        />
        <div className="max-h-[70vh] overflow-auto p-3">
          <JsonView value={metadata} defaultDepth={1} />
        </div>
      </Card>
      <div className="flex flex-col gap-4">
        {location && (
          <Card>
            <CardHeader title="Current metadata file" />
            <div className="p-4">
              <CopyText value={location} className="max-w-full" />
            </div>
          </Card>
        )}
        {log && log.length > 0 && (
          <Card>
            <CardHeader title="Metadata history" description={`${log.length} previous metadata files`} />
            <ol className="max-h-[50vh] overflow-auto">
              {[...log].reverse().map((m) => (
                <li key={m['metadata-file']} className="border-b border-border px-4 py-2 last:border-0">
                  <div className="text-[12px] text-muted">{formatDateTime(m['timestamp-ms'])}</div>
                  <CopyText value={m['metadata-file']} className="max-w-full" />
                </li>
              ))}
            </ol>
          </Card>
        )}
        {snapshotLog && snapshotLog.length > 0 && <SnapshotLog log={snapshotLog} snapshots={snapshots} current={currentSnapshot} />}
      </div>
    </div>
  )
}
