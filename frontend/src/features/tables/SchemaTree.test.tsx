import { afterEach, beforeEach, describe, expect, it } from 'vitest'
import { render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { TooltipProvider } from '@/components/ui/tooltip'
import type { Schema } from '@/lib/iceberg'
import { dataRows, fakeLayout, scrollTo } from '@/test/layout'
import { SchemaTree } from './SchemaTree'

const schema = (n: number): Schema =>
  ({ type: 'struct', 'schema-id': 0, fields: Array.from({ length: n }, (_, i) => ({ id: i + 1, name: `c${String(i).padStart(5, '0')}`, type: 'double', required: false })) }) as Schema

const show = (n: number) =>
  render(
    <TooltipProvider>
      <SchemaTree schemas={[schema(n)]} currentId={0} />
    </TooltipProvider>,
  )

let restore: () => void
beforeEach(() => {
  restore = fakeLayout(33)
})
afterEach(() => restore())

describe('SchemaTree with thousands of columns', () => {
  it('renders a window of rows, reaches the last column by scrolling, and filters all of them', async () => {
    const { container } = show(3000)
    const grid = screen.getByRole('treegrid', { name: 'Schema' })
    expect(grid).toHaveAttribute('aria-rowcount', '3001')
    expect(dataRows(container).length).toBeLessThan(60)
    expect(container.querySelector('thead')).toHaveClass('sticky')
    scrollTo(grid.parentElement!, 3000 * 33)
    expect(await screen.findByText('c02999')).toBeInTheDocument()
    // The filter searches every column, not only the rendered ones.
    await userEvent.type(screen.getByRole('textbox', { name: 'Filter columns' }), 'c0150')
    expect(await screen.findByText('c01500')).toBeInTheDocument()
    expect(dataRows(container)).toHaveLength(10)
    expect(grid).not.toHaveAttribute('aria-rowcount')
  })

  it('lists the first changes of a schema version that adds many columns', async () => {
    const before = { ...schema(10), 'schema-id': 0 }
    const after = { ...schema(110), 'schema-id': 1 }
    render(
      <TooltipProvider>
        <SchemaTree schemas={[before, after]} currentId={1} />
      </TooltipProvider>,
    )
    const box = screen.getByText(/Changes from schema 0/).parentElement!
    expect(within(box).getAllByRole('listitem')).toHaveLength(50)
    await userEvent.click(screen.getByRole('button', { name: 'Show all 100 changes' }))
    expect(within(box).getAllByRole('listitem')).toHaveLength(100)
  })

  it('a usual schema renders every row as before', () => {
    const { container } = show(12)
    expect(screen.getByRole('treegrid')).not.toHaveAttribute('aria-rowcount')
    expect(dataRows(container)).toHaveLength(12)
  })
})
