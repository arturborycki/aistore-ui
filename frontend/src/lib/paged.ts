import { useCallback, useMemo } from 'react'
import { useInfiniteQuery, type InfiniteData } from '@tanstack/react-query'
import type { TokenPage } from './catalog'

/** The items of a cached token-paged listing, in page order. */
export function flattenPages<T>(data: InfiniteData<TokenPage<T>> | undefined): T[] {
  return data?.pages.flatMap((p) => p.items) ?? []
}

/**
 * A catalog listing read one page at a time (`pageToken`): the first page
 * loads with the component, `loadMore` reads the next one. The cache holds
 * InfiniteData<TokenPage<T>>; read it with flattenPages.
 */
export function useTokenList<T>(
  queryKey: readonly unknown[],
  fetchPage: (pageToken?: string) => Promise<TokenPage<T>>,
  { enabled = true, staleTime }: { enabled?: boolean; staleTime?: number } = {},
) {
  const query = useInfiniteQuery({
    queryKey,
    queryFn: ({ pageParam }) => fetchPage(pageParam),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (last: TokenPage<T>) => last.next || undefined,
    enabled,
    staleTime,
  })
  const items = useMemo(() => flattenPages(query.data), [query.data])
  const { hasNextPage, isFetchingNextPage, fetchNextPage } = query
  /** Reads the next page (no-op while one is loading or when there is none). */
  const loadMore = useCallback(async () => {
    // cancelRefetch: false joins a page request already in flight instead of restarting it.
    if (hasNextPage && !isFetchingNextPage) await fetchNextPage({ cancelRefetch: false })
  }, [hasNextPage, isFetchingNextPage, fetchNextPage])
  return { query, items, hasMore: !!hasNextPage, loadingMore: isFetchingNextPage, loadMore }
}
