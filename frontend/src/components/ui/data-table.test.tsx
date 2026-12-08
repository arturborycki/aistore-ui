import { describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/react'
import { MemoryRouter } from 'react-router'
import { dataRows, fakeLayout, scrollTo } from '@/test/layout'
import { DataTable } from './data-table'

describe('DataTable row clicks', () => {
  it('leaves clicks on links and buttons in a row to those elements', () => {
    const onRowClick = vi.fn()
    render(
      <MemoryRouter>
        <DataTable
          rows={[{ name: 'orders' }]}
          rowKey={(r) => r.name}
          onRowClick={onRowClick}
          columns={[
            { key: 'name', header: 'Name', cell: (r) => <a href={`/t/${r.name}`} onClick={(e) => e.preventDefault()}>{r.name}</a> },
            { key: 'x', header: 'Other', cell: () => <span>3 files</span> },
          ]}
          rowActions={() => <button type="button">Actions</button>}
        />
      </MemoryRouter>,
    )
    fireEvent.click(screen.getByRole('link', { name: 'orders' }), { ctrlKey: true })
    fireEvent.click(screen.getByRole('button', { name: 'Actions' }))
    expect(onRowClick).not.toHaveBeenCalled()
    fireEvent.click(screen.getByText('3 files'))
    expect(onRowClick).toHaveBeenCalledOnce()
  })
})

describe('DataTable long lists', () => {
  const rows = Array.from({ length: 5000 }, (_, i) => ({ name: `file-${String(i).padStart(4, '0')}` }))
  const columns = [{ key: 'name', header: 'Name', cell: (r: { name: string }) => r.name }]

  it('renders only the rows in view and reaches the last row by scrolling', async () => {
    const restore = fakeLayout()
    try {
      const { container } = render(<DataTable label="Files" rows={rows} rowKey={(r) => r.name} columns={columns} />)
      const table = screen.getByRole('table', { name: 'Files' })
      expect(table).toHaveAttribute('aria-rowcount', '5001')
      expect(dataRows(container).length).toBeGreaterThan(10)
      expect(dataRows(container).length).toBeLessThan(60)
      expect(dataRows(container)[0]).toHaveAttribute('aria-rowindex', '2')
      expect(screen.getByText('file-0000')).toBeInTheDocument()
      // The header stays put while the rows scroll under it.
      expect(container.querySelector('thead')).toHaveClass('sticky')

      scrollTo(container.querySelector<HTMLElement>('[data-virtual]')!, 5000 * 37)
      expect(await screen.findByText('file-4999')).toBeInTheDocument()
      expect(screen.queryByText('file-0000')).toBeNull()
      expect(dataRows(container).length).toBeLessThan(60)
      expect(dataRows(container).at(-1)).toHaveAttribute('aria-rowindex', '5001')
    } finally {
      restore()
    }
  })

  it('stays windowed without layout (a hidden container), instead of rendering every row', () => {
    const { container } = render(<DataTable rows={rows} rowKey={(r) => r.name} columns={columns} />)
    expect(dataRows(container).length).toBeLessThan(60)
  })

  it('renders a short list in full, as before', () => {
    const { container } = render(<DataTable rows={rows.slice(0, 50)} rowKey={(r) => r.name} columns={columns} />)
    expect(container.querySelector('[data-virtual]')).toBeNull()
    expect(screen.getByRole('table')).not.toHaveAttribute('aria-rowcount')
    expect(container.querySelectorAll('tbody tr')).toHaveLength(50)
  })
})
