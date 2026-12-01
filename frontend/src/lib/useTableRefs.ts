import { useQuery, useQueryClient } from '@tanstack/react-query'
import { loadTable } from './catalog'
import type { LoadTableResult } from './iceberg'
import type { Namespace } from './namespace'
import { qk } from './queryKeys'

/**
 * A table's schema and current state without its full snapshot history
 * (`snapshots=refs`), for the explorer tree and inline column lists. Reuses
 * the full metadata when the table page has already loaded it.
 */
export function useTableRefs(cluster: string, wh: string, ns: Namespace, table: string) {
  const qc = useQueryClient()
  const full = qk.table(cluster, wh, ns, table)
  return useQuery({
    queryKey: qk.tableRefs(cluster, wh, ns, table),
    queryFn: () => loadTable(cluster, wh, ns, table, 'refs'),
    initialData: () => qc.getQueryData<LoadTableResult>(full),
    initialDataUpdatedAt: () => qc.getQueryState(full)?.dataUpdatedAt,
    staleTime: 60_000,
  })
}
