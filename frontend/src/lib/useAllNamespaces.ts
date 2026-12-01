import { useMemo } from 'react'
import { useQuery } from '@tanstack/react-query'
import { allNamespaces } from './catalog'
import { sameNamespace, type Namespace } from './namespace'
import { qk } from './queryKeys'

/**
 * Namespaces of a warehouse for a picker. `include` (e.g. the current
 * namespace) is always an option, even when the walk was capped; `note`
 * says so when the list is incomplete.
 */
export function useAllNamespaces(cluster: string, wh: string, { enabled, include }: { enabled: boolean; include?: Namespace }) {
  const q = useQuery({ queryKey: qk.allNamespaces(cluster, wh), queryFn: () => allNamespaces(cluster, wh), enabled, staleTime: 30_000 })
  const options = useMemo(() => {
    const list = q.data?.namespaces ?? []
    return include?.length && !list.some((n) => sameNamespace(n, include)) ? [include, ...list] : list
  }, [q.data, include])
  const note = q.data?.truncated ? `Showing the first ${q.data.limit.toLocaleString()} namespaces of this warehouse.` : undefined
  return { options, note, isPending: q.isPending && enabled, error: q.error }
}
