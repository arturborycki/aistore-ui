import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter } from 'react-router'
import { ToastProvider } from '@/components/ui/toast'
import { TooltipProvider } from '@/components/ui/tooltip'
import * as catalog from '@/lib/catalog'
import { dataRows, fakeLayout, scrollTo } from '@/test/layout'
import { VIEWS_PAGE, ViewsList } from './TablesList'

vi.mock('@/lib/catalog', async (orig) => ({ ...(await orig<typeof import('@/lib/catalog')>()), listViewsPage: vi.fn() }))

const name = (i: number) => `v${String(i).padStart(5, '0')}`

/** A namespace with `n` views, paged like the catalog (offset tokens). */
function serve(n: number) {
  vi.mocked(catalog.listViewsPage).mockImplementation(async (_c, _w, ns, p) => {
    const start = Number(p?.pageToken ?? 0)
    const end = Math.min(n, start + (p?.pageSize ?? 1000))
    return { items: Array.from({ length: end - start }, (_, i) => ({ namespace: ns, name: name(start + i) })), next: end < n ? String(end) : undefined }
  })
}

function setup() {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return render(
    <QueryClientProvider client={qc}>
      <ToastProvider>
        <TooltipProvider>
          <MemoryRouter>
            <ViewsList cluster="c" wh="wh" ns={['ns']} />
          </MemoryRouter>
        </TooltipProvider>
      </ToastProvider>
    </QueryClientProvider>,
  )
}

let restore: () => void
beforeEach(() => {
  vi.clearAllMocks()
  restore = fakeLayout()
})
afterEach(() => restore())

describe('ViewsList on a large namespace', () => {
  it('reads one page, loads more on request and windows the rows up to the last view', async () => {
    const user = userEvent.setup()
    serve(2000)
    const { container } = setup()
    await screen.findByRole('link', { name: name(0) })
    expect(catalog.listViewsPage).toHaveBeenCalledTimes(1)
    expect(catalog.listViewsPage).toHaveBeenLastCalledWith('c', 'wh', ['ns'], { pageToken: undefined, pageSize: VIEWS_PAGE })
    expect(screen.getByText(`${VIEWS_PAGE} views loaded`)).toBeInTheDocument()

    const more = screen.getByRole('button', { name: 'Load more views' })
    for (let loaded = VIEWS_PAGE; loaded < 2000; loaded += VIEWS_PAGE) {
      await user.click(more)
      await waitFor(() => expect(catalog.listViewsPage).toHaveBeenCalledTimes(loaded / VIEWS_PAGE + 1))
    }
    await waitFor(() => expect(screen.queryByRole('button', { name: 'Load more views' })).toBeNull())
    // 2 000 views, but only a window of rows in the DOM.
    expect(screen.getByRole('table')).toHaveAttribute('aria-rowcount', '2001')
    expect(dataRows(container).length).toBeLessThan(60)
    scrollTo(container.querySelector<HTMLElement>('[data-virtual]')!, 2000 * 37)
    expect(await screen.findByRole('link', { name: name(1999) })).toBeInTheDocument()
  })

  it('filtering reads the remaining pages, so it covers every view', async () => {
    const user = userEvent.setup()
    serve(900)
    setup()
    await screen.findByRole('link', { name: name(0) })
    await user.type(screen.getByRole('textbox', { name: 'Filter views' }), name(899))
    expect(await screen.findByRole('link', { name: name(899) })).toBeInTheDocument()
    expect(catalog.listViewsPage).toHaveBeenCalledTimes(Math.ceil(900 / VIEWS_PAGE))
    expect(screen.queryByText(/views loaded|Filtering/)).toBeNull()
  })

  it('a small namespace looks as before: one request, no paging controls', async () => {
    serve(3)
    const { container } = setup()
    await screen.findByRole('link', { name: name(2) })
    expect(catalog.listViewsPage).toHaveBeenCalledTimes(1)
    expect(screen.queryByRole('button', { name: 'Load more views' })).toBeNull()
    expect(container.querySelector('[data-virtual]')).toBeNull()
    expect(dataRows(container)).toHaveLength(3)
  })
})
