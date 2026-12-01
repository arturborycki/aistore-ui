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
  listAllWarehouses: vi.fn(),
  listAllNamespaces: vi.fn(),
  listAllTables: vi.fn(),
  listAllViews: vi.fn(),
  loadTable: vi.fn(),
}))

function Location() {
  return <output aria-label="Location">{useLocation().pathname}</output>
}

function setup(warehouses = ['analytics', 'staging']) {
  vi.mocked(catalog.listAllWarehouses).mockResolvedValue(warehouses)
  vi.mocked(catalog.listAllNamespaces).mockImplementation(async (_c, wh, parent) => (wh === 'analytics' && !parent?.length ? [['sales'], ['finance']] : []))
  vi.mocked(catalog.listAllTables).mockImplementation(async (_c, _wh, ns) => (ns[0] === 'sales' ? [{ namespace: ns, name: 'orders' }] : []))
  vi.mocked(catalog.listAllViews).mockResolvedValue([])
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
    const more = screen.getByRole('treeitem', { name: /Show 5 more/ })
    more.focus()
    await user.keyboard('{Enter}')
    await waitFor(() => expect(screen.getAllByRole('treeitem')).toHaveLength(TREE_PAGE + 5))
    await waitFor(() => expect(item(`wh${TREE_PAGE}`)).toHaveFocus())
  })
})
