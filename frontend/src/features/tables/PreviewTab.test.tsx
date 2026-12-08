import { describe, expect, it, vi } from 'vitest'
import { render, screen } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { ApiError } from '@/lib/api'
import { PreviewTab } from './PreviewTab'

const preview = vi.hoisted(() => vi.fn())
vi.mock('@/lib/catalog', async (orig) => ({ ...(await orig<typeof import('@/lib/catalog')>()), previewTable: preview }))

function wrap() {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return render(
    <QueryClientProvider client={qc}>
      <PreviewTab cluster="c" wh="wh" ns={['ns']} table="t" />
    </QueryClientProvider>,
  )
}

describe('PreviewTab', () => {
  it('previews rows read by AIStor without a note', async () => {
    preview.mockReset().mockResolvedValue({ schema: [{ name: 'id', type: 'int64' }], rows: [[7]], row_count: 1 })
    wrap()
    expect(await screen.findByText('7')).toBeInTheDocument()
    expect(preview).toHaveBeenCalledOnce()
    expect(screen.queryByRole('status')).not.toBeInTheDocument()
  })

  it('says when the UI server read the rows, and why', async () => {
    preview.mockReset().mockResolvedValue({
      schema: [{ name: 'location', type: 'geometry(srid:4326)' }],
      rows: [['POINT (10 20)']],
      row_count: 1,
      source: 'ui-server',
      reason: 'Read by this UI’s server, not by AIStor: AIStor’s preview cannot read geometry columns (column "location"). Geometry and geography are shown as WKT.',
      truncated: true,
    })
    wrap()
    expect(await screen.findByText('POINT (10 20)')).toBeInTheDocument()
    expect(screen.getByText('geometry(srid:4326)')).toBeInTheDocument()
    const note = screen.getByRole('status')
    expect(note).toHaveTextContent(/cannot read geometry columns \(column "location"\)/)
    expect(note).toHaveTextContent(/Showing the first 1 rows instead of 100/)
    expect(screen.getByText(/1 of 100 rows/)).toBeInTheDocument()
  })

  it('shows no note for an empty table the UI server read', async () => {
    preview.mockReset().mockResolvedValue({ schema: [{ name: 'g', type: 'geometry' }], rows: [], row_count: 0, source: 'ui-server', reason: 'Read by this UI’s server…' })
    wrap()
    expect(await screen.findByText('This table has never been written to.')).toBeInTheDocument()
    expect(screen.queryByRole('status')).not.toBeInTheDocument()
  })

  it('explains a preview no reader can do', async () => {
    preview.mockReset().mockRejectedValue(new ApiError({ status: 422, type: 'PreviewUnsupported', message: 'AIStor cannot preview tables with geometry columns (column "g")' }))
    wrap()
    expect(await screen.findByText('This table cannot be previewed here')).toBeInTheDocument()
    expect(screen.getByText(/column "g"/)).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: /Try again/ })).not.toBeInTheDocument()
  })

  it('offers a retry when both reads failed, with each reason', async () => {
    preview.mockReset().mockRejectedValue(
      new ApiError({
        status: 502,
        type: 'PreviewFailed',
        message: 'AIStor’s preview was not used (x). The UI server’s own read failed: y',
        body: { error: { type: 'PreviewFailed', details: { notUsed: 'AIStor’s preview cannot read geometry columns (column "g")', readFailed: 'parquet: bad page' } } },
      }),
    )
    wrap()
    expect(await screen.findByText('The preview could not be read')).toBeInTheDocument()
    expect(screen.getByText('Why AIStor’s preview was not used:').parentElement).toHaveTextContent(/column "g"/)
    expect(screen.getByText('Why the UI server’s read failed:').parentElement).toHaveTextContent('parquet: bad page')
    expect(screen.getByRole('button', { name: /Try again/ })).toBeInTheDocument()
  })
})
