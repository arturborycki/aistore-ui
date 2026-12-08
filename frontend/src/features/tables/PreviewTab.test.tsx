import { describe, expect, it, vi } from 'vitest'
import { render, screen } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import type { Schema } from '@/lib/iceberg'
import { PreviewTab, previewBlockedColumn } from './PreviewTab'

const preview = vi.hoisted(() => vi.fn())
vi.mock('@/lib/catalog', async (orig) => ({ ...(await orig<typeof import('@/lib/catalog')>()), previewTable: preview }))

const schema = (fields: Schema['fields']) => ({ type: 'struct', 'schema-id': 0, fields }) as Schema

function wrap(s: Schema) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return render(
    <QueryClientProvider client={qc}>
      <PreviewTab cluster="c" wh="wh" ns={['ns']} table="t" schema={s} />
    </QueryClientProvider>,
  )
}

describe('previewBlockedColumn', () => {
  it('finds geometry and geography columns at any depth', () => {
    expect(previewBlockedColumn(schema([{ id: 1, name: 'v', type: 'variant', required: false }]))).toBeUndefined()
    expect(previewBlockedColumn(schema([{ id: 1, name: 'g', type: 'geometry(srid:4326)', required: false }]))).toEqual({ path: 'g', type: 'geometry' })
    const nested = schema([
      { id: 1, name: 'id', type: 'long', required: true },
      { id: 2, name: 'm', type: { type: 'map', 'key-id': 3, key: 'string', 'value-id': 4, value: { type: 'list', 'element-id': 5, 'element-required': false, element: 'geography(srid:4326, karney)' }, 'value-required': false } as never, required: false },
    ])
    expect(previewBlockedColumn(nested)).toEqual({ path: 'm.value.element', type: 'geography' })
  })
})

describe('PreviewTab', () => {
  it('does not ask AIStor to preview a table with a geometry column', async () => {
    preview.mockReset()
    wrap(schema([{ id: 1, name: 'location', type: 'geometry', required: false }]))
    expect(await screen.findByRole('alert')).toHaveTextContent(/AIStor cannot preview this table/)
    expect(screen.getByText('location')).toBeInTheDocument()
    expect(preview).not.toHaveBeenCalled()
  })

  it('previews other tables', async () => {
    preview.mockReset().mockResolvedValue({ schema: [{ name: 'id', type: 'int64' }], rows: [[7]], row_count: 1 })
    wrap(schema([{ id: 1, name: 'id', type: 'long', required: true }]))
    expect(await screen.findByText('7')).toBeInTheDocument()
    expect(preview).toHaveBeenCalledOnce()
  })
})
