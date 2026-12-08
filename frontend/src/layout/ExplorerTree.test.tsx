import { beforeEach, describe, expect, it, vi } from 'vitest'
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { createMemoryRouter, RouterProvider, useLocation } from 'react-router'
import { TooltipProvider } from '@/components/ui/tooltip'
import * as catalog from '@/lib/catalog'
import { ExplorerTree, TREE_PAGE } from './ExplorerTree'

vi.mock('@/lib/catalog', async (orig) => ({
  ...(await orig<typeof import('@/lib/catalog')>()),
  listWarehousesPage: vi.fn(),
  listNamespacesPage: vi.fn(),
  listTablesPage: vi.fn(),
  listViewsPage: vi.fn(),
  loadTable: vi.fn(),
}))

function Location() {
  return <output aria-label="Location">{useLocation().pathname}</output>
}

/** Serves `all` the way the catalog pages it: pageSize items per page, the offset as token. */
function paged<T>(all: T[], p?: catalog.PageParams): catalog.TokenPage<T> {
  const start = Number(p?.pageToken ?? 0)
  const end = start + (p?.pageSize ?? 1000)
  return { items: all.slice(start, end), next: end < all.length ? String(end) : undefined }
}

function setup(warehouses = ['analytics', 'staging'], tables: string[] = ['orders'], views: string[] = []) {
  vi.mocked(catalog.listWarehousesPage).mockImplementation(async (_c, p) => paged(warehouses.filter((w) => !p?.search || w.includes(p.search)), p))
  vi.mocked(catalog.listNamespacesPage).mockImplementation(async (_c, wh, parent, p) => paged(wh === 'analytics' && !parent?.length ? [['sales'], ['finance']] : [], p))
  vi.mocked(catalog.listTablesPage).mockImplementation(async (_c, _wh, ns, p) => paged(ns[0] === 'sales' ? tables.map((name) => ({ namespace: ns, name })) : [], p))
  vi.mocked(catalog.listViewsPage).mockImplementation(async (_c, _wh, ns, p) => paged(ns[0] === 'sales' ? views.map((name) => ({ namespace: ns, name })) : [], p))
  const router = createMemoryRouter(
    [
      {
        path: '/c/:cluster/*',
        element: (
          <>
            <ExplorerTree cluster="local" />
            <Location />
          </>
        ),
      },
    ],
    { initialEntries: ['/c/local'] },
  )
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  render(
    <QueryClientProvider client={qc}>
      <TooltipProvider>
        <RouterProvider router={router} />
      </TooltipProvider>
    </QueryClientProvider>,
  )
}

const item = (name: string) => screen.getByRole('treeitem', { name })

beforeEach(() => {
  window.localStorage.clear()
  vi.clearAllMocks()
})

describe('ExplorerTree keyboard navigation', () => {
  it('is a single tab stop and follows the ARIA tree pattern', async () => {
    const user = userEvent.setup()
    setup()
    await screen.findByRole('treeitem', { name: 'analytics' })
    const tabStops = () => screen.getAllByRole('treeitem').filter((el) => el.tabIndex === 0)
    expect(tabStops()).toHaveLength(1)
    expect(item('analytics')).toHaveAttribute('aria-level', '1')
    expect(item('analytics')).toHaveAttribute('aria-expanded', 'false')

    await user.click(screen.getByRole('textbox', { name: 'Filter warehouses' }))
    await user.tab()
    expect(item('analytics')).toHaveFocus()

    await user.keyboard('{ArrowDown}')
    expect(item('staging')).toHaveFocus()
    expect(tabStops()).toEqual([item('staging')])
    await user.keyboard('{Home}')
    expect(item('analytics')).toHaveFocus()

    // Right expands, then moves to the first child.
    await user.keyboard('{ArrowRight}')
    expect(item('analytics')).toHaveAttribute('aria-expanded', 'true')
    await screen.findByRole('treeitem', { name: 'finance' })
    await user.keyboard('{ArrowRight}')
    expect(item('finance')).toHaveFocus()
    expect(item('finance')).toHaveAttribute('aria-level', '2')
    // Children sit in a role="group" that the parent owns (aria-owns).
    const group = item('finance').closest('[role="group"]')!
    expect(group.id).not.toBe('')
    expect(item('analytics')).toHaveAttribute('aria-owns', group.id)
    expect(item('analytics')).not.toContainElement(item('finance'))

    await user.keyboard('{ArrowDown}{ArrowRight}')
    expect(item('sales')).toHaveAttribute('aria-expanded', 'true')
    await screen.findByRole('treeitem', { name: 'orders' })
    await user.keyboard('{ArrowRight}')
    expect(item('orders')).toHaveFocus()
    expect(item('orders')).toHaveAttribute('aria-level', '3')

    // Left on a collapsed item moves to its parent, then collapses it.
    await user.keyboard('{ArrowLeft}')
    expect(item('sales')).toHaveFocus()
    await user.keyboard('{ArrowLeft}')
    expect(item('sales')).toHaveAttribute('aria-expanded', 'false')
    expect(screen.queryByRole('treeitem', { name: 'orders' })).toBeNull()

    await user.keyboard('{End}')
    expect(item('staging')).toHaveFocus()
    await user.keyboard('{ArrowUp}{Enter}')
    expect(item('sales')).toHaveFocus()
    expect(screen.getByLabelText('Location')).toHaveTextContent('/c/local/wh/analytics/ns/sales')
  })

  it('caps long levels with a "Show more" item', async () => {
    const user = userEvent.setup()
    const many = Array.from({ length: TREE_PAGE + 5 }, (_, i) => `wh${String(i).padStart(3, '0')}`)
    setup(many)
    await screen.findByRole('treeitem', { name: 'wh000' })
    expect(screen.getAllByRole('treeitem')).toHaveLength(TREE_PAGE + 1)
    // Warehouses are read TREE_PAGE at a time, so the rest is not loaded yet.
    const more = screen.getByRole('treeitem', { name: /^Show more/ })
    more.focus()
    await user.keyboard('{Enter}')
    await waitFor(() => expect(screen.getAllByRole('treeitem')).toHaveLength(TREE_PAGE + 5))
    await waitFor(() => expect(item(`wh${TREE_PAGE}`)).toHaveFocus())
  })

  it('reads a long level one page at a time, up to its last entry', async () => {
    const user = userEvent.setup()
    const name = (i: number) => `t${String(i).padStart(4, '0')}`
    const tables = Array.from({ length: 2 * TREE_PAGE + 50 }, (_, i) => name(i))
    setup(['analytics'], tables, ['v_last'])
    await user.click(await screen.findByRole('button', { name: 'Expand analytics' }))
    await user.click(await screen.findByRole('button', { name: 'Expand sales' }))
    await screen.findByRole('treeitem', { name: name(0) })
    // One page read: the first TREE_PAGE tables and a "Show more" row; views wait for the last table.
    expect(catalog.listTablesPage).toHaveBeenCalledTimes(1)
    expect(catalog.listTablesPage).toHaveBeenLastCalledWith('local', 'analytics', ['sales'], { pageToken: undefined, pageSize: TREE_PAGE })
    expect(screen.queryByRole('treeitem', { name: name(TREE_PAGE) })).toBeNull()
    expect(screen.queryByRole('treeitem', { name: 'v_last' })).toBeNull()
    const more = () => screen.getByRole('treeitem', { name: /^Show more/ })
    more().focus()
    await user.keyboard('{Enter}')
    // The next page arrives and focus moves to its first entry.
    await waitFor(() => expect(item(name(TREE_PAGE))).toHaveFocus())
    expect(catalog.listTablesPage).toHaveBeenCalledTimes(2)
    expect(catalog.listTablesPage).toHaveBeenLastCalledWith('local', 'analytics', ['sales'], { pageToken: String(TREE_PAGE), pageSize: TREE_PAGE })
    await user.click(more())
    await screen.findByRole('treeitem', { name: name(tables.length - 1) })
    await screen.findByRole('treeitem', { name: 'v_last' })
    expect(catalog.listTablesPage).toHaveBeenCalledTimes(3)
    expect(screen.queryByRole('treeitem', { name: /^Show/ })).toBeNull()
  })

  it('a page that fails to load is read again from "Show more"', async () => {
    const user = userEvent.setup()
    const tables = Array.from({ length: TREE_PAGE + 3 }, (_, i) => `t${String(i).padStart(4, '0')}`)
    setup(['analytics'], tables)
    const ok = vi.mocked(catalog.listTablesPage).getMockImplementation()!
    vi.mocked(catalog.listTablesPage).mockImplementation(async (...a) => {
      if (a[3]?.pageToken) throw new Error('boom')
      return ok(...a)
    })
    await user.click(await screen.findByRole('button', { name: 'Expand analytics' }))
    await user.click(await screen.findByRole('button', { name: 'Expand sales' }))
    await screen.findByRole('treeitem', { name: 't0000' })
    await user.click(screen.getByRole('treeitem', { name: /^Show more/ }))
    await screen.findByRole('treeitem', { name: /failed to load/ })
    vi.mocked(catalog.listTablesPage).mockImplementation(ok)
    await user.click(screen.getByRole('treeitem', { name: /failed to load/ }))
    await screen.findByRole('treeitem', { name: `t0${TREE_PAGE + 2}` })
    expect(screen.queryByRole('treeitem', { name: /^Show/ })).toBeNull()
  })

  it('filters loaded warehouses locally and asks the server while more exist', async () => {
    const user = userEvent.setup()
    const many = Array.from({ length: TREE_PAGE + 20 }, (_, i) => `wh${String(i).padStart(3, '0')}`)
    setup(many)
    await screen.findByRole('treeitem', { name: 'wh000' })
    await user.type(screen.getByRole('textbox', { name: 'Filter warehouses' }), 'wh21')
    // wh210…wh219 are on the second page: only the server search finds them.
    await screen.findByRole('treeitem', { name: 'wh219' })
    expect(catalog.listWarehousesPage).toHaveBeenCalledWith('local', expect.objectContaining({ search: 'wh21' }))
    expect(screen.getAllByRole('treeitem')).toHaveLength(10)
  })

  it('a small catalog is read with one request per level', async () => {
    setup()
    await screen.findByRole('treeitem', { name: 'staging' })
    expect(catalog.listWarehousesPage).toHaveBeenCalledTimes(1)
    expect(screen.queryByRole('treeitem', { name: /^Show/ })).toBeNull()
  })
})
