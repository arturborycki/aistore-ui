import { useMemo } from 'react'
import { useQuery } from '@tanstack/react-query'
import { ApiError } from '@/lib/api'
import { MaintenanceSettings } from '@/features/settings/SettingsEditors'
import { CircleCheck, CircleDashed, CircleOff, CircleX, Info, Play, Wrench } from 'lucide-react'
import { Button } from '@/components/ui/button'
import { Badge, type Tone } from '@/components/ui/badge'
import { Card } from '@/components/ui/layout'
import { Skeleton } from '@/components/ui/skeleton'
import { ErrorState } from '@/components/ui/states'
import { Tooltip } from '@/components/ui/tooltip'
import { deleteTableMaintenance, getTableMaintenanceConfig, getTableMaintenanceStatus, putTableMaintenance, type MaintenanceJobStatus, type MaintenanceType } from '@/lib/catalog'
import { expirableSnapshots, type ExpirationPolicy } from '@/lib/commits'
import { formatDateTime, formatRelative } from '@/lib/format'
import type { TableMetadata } from '@/lib/iceberg'
import type { Int64 } from '@/lib/json'
import type { Namespace } from '@/lib/namespace'
import { qk } from '@/lib/queryKeys'

export const MAINTENANCE: { type: MaintenanceType; title: string; description: string }[] = [
  { type: 'icebergCompaction', title: 'Compaction', description: 'Rewrites small data files into larger ones for faster scans.' },
  { type: 'icebergSnapshotManagement', title: 'Snapshot expiration', description: 'Expires old snapshots according to retention settings.' },
  { type: 'icebergUnreferencedFileRemoval', title: 'Unreferenced file removal', description: 'Deletes files no longer referenced by any snapshot.' },
]

export function statusMeta(s?: string): { tone: Tone; label: string; icon: React.ReactNode } {
  switch (s) {
    case 'Successful':
      return { tone: 'success', label: 'Healthy', icon: <CircleCheck className="size-3" /> }
    case 'Failed':
      return { tone: 'danger', label: 'Failed', icon: <CircleX className="size-3" /> }
    case 'Disabled':
      return { tone: 'neutral', label: 'Disabled', icon: <CircleOff className="size-3" /> }
    case undefined:
    case 'Not_Yet_Run':
      return { tone: 'info', label: 'Not yet run', icon: <CircleDashed className="size-3" /> }
    default:
      return { tone: 'neutral', label: s ?? 'Unknown', icon: <CircleDashed className="size-3" /> }
  }
}

export function useMaintenanceStatus(cluster: string, wh: string, ns: Namespace, table: string) {
  return useQuery({
    queryKey: [...qk.table(cluster, wh, ns, table), 'maintenance-status'],
    // AIStor answers 404 (MaintenanceConfigurationNotFound) when no job was
    // ever configured or run for the table: that is "not yet run", not an error.
    queryFn: async () => {
      try {
        return await getTableMaintenanceStatus(cluster, wh, ns, table)
      } catch (e) {
        if (e instanceof ApiError && e.isNotFound) return { status: {} }
        throw e
      }
    },
    staleTime: 60_000,
  })
}

/** Worst status across maintenance jobs, for the table header badge. */
export function MaintenanceHealthBadge({ status }: { status?: Partial<Record<MaintenanceType, MaintenanceJobStatus>> }) {
  const vals = Object.values(status ?? {}).map((s) => s?.status)
  if (vals.length === 0) return null
  const worst = vals.includes('Failed') ? 'Failed' : vals.every((v) => v === 'Disabled') ? 'Disabled' : vals.includes('Successful') ? 'Successful' : 'Not_Yet_Run'
  const m = statusMeta(worst)
  return (
    <Tooltip content="Automated maintenance (worst status across jobs)">
      <span>
        <Badge tone={m.tone}>
          <Wrench className="size-3" /> {worst === 'Successful' ? 'Maintained' : `Maintenance: ${m.label.toLowerCase()}`}
        </Badge>
      </span>
    </Tooltip>
  )
}

/**
 * Defaults used for a manual expiration run when no policy is configured: the
 * S3 Tables defaults, since AIStor does not publish its own.
 */
const DEFAULT_EXPIRATION: ExpirationPolicy = { minSnapshotsToKeep: 1, maxSnapshotAgeHours: 120 }

/** The effective snapshot-expiration policy from a maintenance configuration response. */
export function expirationPolicy(cfg: Record<string, unknown> | undefined): { policy: ExpirationPolicy; configured: boolean } {
  type Entry = { settings?: Record<string, Record<string, number>> }
  const all = ((cfg?.configuration ?? cfg) ?? {}) as Partial<Record<MaintenanceType, Entry>>
  const set = all.icebergSnapshotManagement?.settings?.icebergSnapshotManagement ?? {}
  const min = set.minSnapshotsToKeep
  const age = set.maxSnapshotAgeHours
  return {
    policy: { minSnapshotsToKeep: min ?? DEFAULT_EXPIRATION.minSnapshotsToKeep, maxSnapshotAgeHours: age ?? DEFAULT_EXPIRATION.maxSnapshotAgeHours },
    configured: min != null || age != null,
  }
}

export function MaintenanceTab({
  cluster,
  wh,
  ns,
  table,
  md,
  onExpire,
}: {
  cluster: string
  wh: string
  ns: Namespace
  table: string
  /** the table's metadata with all snapshots, for a manual expiration run */
  md?: TableMetadata
  onExpire?: (ids: Int64[]) => void
}) {
  const status = useMaintenanceStatus(cluster, wh, ns, table)
  const key = qk.table(cluster, wh, ns, table)
  const config = useQuery({ queryKey: [...key, 'maintenance-config'], queryFn: () => getTableMaintenanceConfig(cluster, wh, ns, table) })
  const { policy, configured } = expirationPolicy(config.data)
  const expirable = useMemo(() => (md ? expirableSnapshots(md, policy) : []), [md, policy.minSnapshotsToKeep, policy.maxSnapshotAgeHours]) // eslint-disable-line react-hooks/exhaustive-deps
  return (
    <div className="flex flex-col gap-5">
      <section className="flex flex-col gap-2">
        <h3 className="text-[12px] font-medium uppercase tracking-wide text-subtle">Last runs</h3>
        <p className="flex items-start gap-2 text-[12.5px] text-muted">
          <Info className="mt-0.5 size-3.5 shrink-0" />
          <span>
            AIStor runs enabled jobs by itself, on its own schedule; it has no API to start one now, so compaction and unreferenced file removal cannot be run from here. Snapshot expiration can: “Run now” applies the policy below with your
            credentials, as a catalog commit.
          </span>
        </p>
        {status.isError ? (
          <ErrorState error={status.error} compact onRetry={() => status.refetch()} />
        ) : (
          <div className="grid gap-3 lg:grid-cols-3">
            {MAINTENANCE.map((m) => {
              const s = status.data?.status?.[m.type]
              const meta = statusMeta(s?.status)
              return (
                <Card key={m.type} className="px-4 py-3">
                  <div className="flex items-center justify-between gap-2">
                    <span className="text-[13px] font-medium">{m.title}</span>
                    {status.isPending ? (
                      <Skeleton className="h-5 w-20" />
                    ) : (
                      <Badge tone={meta.tone}>
                        {meta.icon}
                        {meta.label}
                      </Badge>
                    )}
                  </div>
                  {s?.lastRunTimestamp && (
                    <Tooltip content={formatDateTime(s.lastRunTimestamp)}>
                      <span className="text-[12px] text-muted">Last run {formatRelative(s.lastRunTimestamp)}</span>
                    </Tooltip>
                  )}
                  {s?.failureMessage && <p className="mt-2 rounded-[var(--radius-control)] bg-danger-subtle px-2.5 py-1.5 font-mono text-[12px] text-danger">{s.failureMessage}</p>}
                  {m.type === 'icebergSnapshotManagement' && md && onExpire && (
                    <div className="mt-2 flex flex-col gap-1.5 border-t border-border pt-2">
                      <span className="text-[12px] text-muted">
                        Keeps {policy.minSnapshotsToKeep} snapshot{policy.minSnapshotsToKeep === 1 ? '' : 's'} per branch and anything newer than {policy.maxSnapshotAgeHours} h
                        {configured ? '' : ' (not configured; S3 Tables defaults)'}. {expirable.length === 0 ? 'Nothing to expire now.' : `${expirable.length} snapshot${expirable.length === 1 ? '' : 's'} can be expired.`}
                      </span>
                      <div>
                        <Button size="sm" variant="outline" disabled={expirable.length === 0 || config.isPending} onClick={() => onExpire(expirable)}>
                          <Play /> Run now…
                        </Button>
                      </div>
                    </div>
                  )}
                </Card>
              )
            })}
          </div>
        )}
      </section>
      <section className="flex flex-col gap-2">
        <h3 className="text-[12px] font-medium uppercase tracking-wide text-subtle">Configuration</h3>
        <MaintenanceSettings
          queryKey={[...key, 'maintenance-config']}
          types={MAINTENANCE.map((m) => m.type)}
          load={() => getTableMaintenanceConfig(cluster, wh, ns, table)}
          save={async (t, v) => {
            await putTableMaintenance(cluster, wh, ns, table, t, v)
            void status.refetch()
          }}
          reset={(t) => deleteTableMaintenance(cluster, wh, ns, table, t)}
        />
      </section>
    </div>
  )
}
