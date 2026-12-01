import { beforeEach, describe, expect, it, vi } from 'vitest'
import { render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { TooltipProvider } from '@/components/ui/tooltip'
import { ToastProvider } from '@/components/ui/toast'
import * as session from '@/lib/session'
import { mergeActivityPages, type ActivityPage as Page, type AuditRecord } from '@/lib/session'
import { ActivityPage } from './ActivityPage'

vi.mock('@/auth/AuthContext', () => ({ useMe: () => ({ user: { admin: false, username: 'alice' }, clusters: [] }) }))
vi.mock('@/lib/session', async (orig) => ({ ...(await orig<typeof import('@/lib/session')>()), listActivity: vi.fn() }))

const rec = (i: number): AuditRecord => ({
  time: new Date(Date.UTC(2026, 10, 1, 0, 0, i)).toISOString(),
  requestId: `req-${i}`,
  kind: 'catalog',
  actor: { sub: 'alice', username: 'alice' },
  operation: `Op${i}`,
  action: 's3tables:GetTable',
  cluster: 'local',
  resource: `wh.ns.t${i}`,
  arn: '',
  status: 200,
  outcome: 'success',
  durationMs: 1,
})

/** Newest first: index 0 is the most recent record. */
function feed(n: number) {
  return Array.from({ length: n }, (_, i) => rec(n - i))
}

describe('mergeActivityPages', () => {
  it('drops records repeated across shifted pages and keeps order', () => {
    const all = feed(6)
    const pages: Page[] = [
      { records: all.slice(0, 3), offset: 0, total: 5, retained: 100 },
      // two records arrived before "load more": offset 3 now starts two records earlier
      { records: all.slice(1, 4), offset: 3, total: 7, retained: 100 },
    ]
    expect(mergeActivityPages(pages).map((r) => r.requestId)).toEqual(['req-6', 'req-5', 'req-4', 'req-3'])
  })
})

describe('ActivityPage paging', () => {
  beforeEach(() => vi.mocked(session.listActivity).mockReset())

  it('pauses auto-refresh after "Load more" and offers the new records instead', async () => {
    let records = feed(150)
    vi.mocked(session.listActivity).mockImplementation(async (_f, offset = 0, limit = 100) => ({ records: records.slice(offset, offset + limit), offset, total: records.length, retained: 10_000 }))
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={qc}>
        <TooltipProvider>
          <ToastProvider>
            <ActivityPage />
          </ToastProvider>
        </TooltipProvider>
      </QueryClientProvider>,
    )
    await screen.findByText(/Showing 100 of 150/)
    // Three records arrive, then the next page is loaded: its offset now overlaps the first page.
    records = [rec(153), rec(152), rec(151), ...records]
    await userEvent.click(screen.getByRole('button', { name: 'Load more' }))
    // offset 100 of the grown list repeats three records of the first page
    await screen.findByText(/Showing 150 of 150/)
    const table = screen.getByRole('table')
    const ids = within(table)
      .getAllByRole('row')
      .slice(1)
      .map((r) => r.textContent)
    expect(new Set(ids).size).toBe(ids.length)

    expect(await screen.findByText(/3 new records since this list was loaded/)).toBeInTheDocument()
    await userEvent.click(screen.getByRole('button', { name: 'Show new records' }))
    await screen.findByText(/Showing 153 of 153/)
    expect(screen.queryByText(/new records since/)).toBeNull()
  })
})
