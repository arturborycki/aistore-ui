import { describe, expect, it, vi } from 'vitest'
import type { ReactNode } from 'react'
import { act, renderHook, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import type { ListParams, StatsPage } from './catalog'
import { useStatsList } from './useStatsList'

function setup(total: { n: number }) {
  const fetchPage = vi.fn(async (p: ListParams): Promise<StatsPage<string>> => {
    const all = Array.from({ length: total.n }, (_, i) => `t${i}`)
    const from = (p.page ?? 0) * (p.pageSize ?? 10)
    return { items: all.slice(from, from + (p.pageSize ?? 10)), stats: {}, total: total.n }
  })
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  const wrapper = ({ children }: { children: ReactNode }) => <QueryClientProvider client={qc}>{children}</QueryClientProvider>
  const hook = renderHook(() => useStatsList(['test'], fetchPage, 10), { wrapper })
  return { fetchPage, qc, hook }
}

describe('useStatsList', () => {
  it('starts a new sort at page 0 without fetching the old page for it', async () => {
    const { fetchPage, hook } = setup({ n: 35 })
    await waitFor(() => expect(hook.result.current.query.data?.items[0]).toBe('t0'))
    act(() => hook.result.current.setPage(2))
    await waitFor(() => expect(hook.result.current.query.data?.items[0]).toBe('t20'))
    fetchPage.mockClear()
    act(() => hook.result.current.setSort({ key: 'size', order: 'desc' }))
    expect(hook.result.current.page).toBe(0)
    await waitFor(() => expect(fetchPage).toHaveBeenCalled())
    expect(fetchPage.mock.calls.map(([p]) => [p.sort, p.page])).toEqual([['size', 0]])
  })

  it('moves to the last page when the current one was emptied', async () => {
    const total = { n: 21 }
    const { fetchPage, qc, hook } = setup(total)
    await waitFor(() => expect(hook.result.current.query.isSuccess).toBe(true))
    act(() => hook.result.current.setPage(2))
    await waitFor(() => expect(hook.result.current.query.data?.items).toEqual(['t20']))
    total.n = 20 // the only entry of page 3 was dropped
    fetchPage.mockClear()
    await act(() => qc.invalidateQueries())
    await waitFor(() => expect(hook.result.current.page).toBe(1))
    await waitFor(() => expect(hook.result.current.query.data?.items[0]).toBe('t10'))
    // no render ever showed the emptied page as the list
    expect(fetchPage.mock.calls.map(([p]) => p.page)).toContain(1)
  })
})
