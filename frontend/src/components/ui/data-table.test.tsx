import { describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/react'
import { MemoryRouter } from 'react-router'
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
