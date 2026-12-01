import { beforeAll, describe, expect, it } from 'vitest'
import { render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { TooltipProvider } from '@/components/ui/tooltip'
import type { TableMetadata } from '@/lib/iceberg'
import { downsample, HISTORY_PAGE, SnapshotsTab } from './SnapshotsTab'

beforeAll(() => {
  globalThis.ResizeObserver ??= class {
    observe() {}
    unobserve() {}
    disconnect() {}
  } as unknown as typeof ResizeObserver
})

function metadata(n: number): TableMetadata {
  const t0 = Date.UTC(2026, 0, 1)
  const snapshots = Array.from({ length: n }, (_, i) => ({
    'snapshot-id': 1000 + i,
    'parent-snapshot-id': i ? 999 + i : undefined,
    'sequence-number': i + 1,
    'timestamp-ms': t0 + i * 60_000,
    summary: { operation: 'append', 'added-records': '10', 'total-records': String((i + 1) * 10) },
  }))
  return {
    'format-version': 2,
    'table-uuid': 'u',
    location: 's3://b/t',
    'last-updated-ms': t0,
    schemas: [],
    'current-schema-id': 0,
    'partition-specs': [],
    'default-spec-id': 0,
    'current-snapshot-id': 1000 + n - 1,
    refs: { main: { 'snapshot-id': 1000 + n - 1, type: 'branch' } },
    snapshots,
  } as unknown as TableMetadata
}

describe('downsample', () => {
  it('keeps short series and thins long ones to the limit, keeping both ends', () => {
    expect(downsample([1, 2, 3], 5)).toEqual([1, 2, 3])
    const long = Array.from({ length: 10_000 }, (_, i) => i)
    const d = downsample(long, 400)
    expect(d).toHaveLength(400)
    expect(d[0]).toBe(0)
    expect(d[399]).toBe(9_999)
  })
})

describe('SnapshotsTab', () => {
  it('renders a very long history without overflowing and pages the timeline', async () => {
    const n = 150_000
    render(
      <TooltipProvider>
        <SnapshotsTab md={metadata(n)} />
      </TooltipProvider>,
    )
    const history = screen.getByRole('list', { name: 'Snapshot history' })
    expect(within(history).getAllByRole('listitem')).toHaveLength(HISTORY_PAGE)
    expect(screen.getByText(/Showing 100 of 150,000 snapshots/)).toBeInTheDocument()
    expect(screen.getByRole('img', { name: /over 150000 snapshots/ })).toBeInTheDocument()

    await userEvent.click(screen.getByRole('button', { name: 'Show 100 older' }))
    expect(within(history).getAllByRole('listitem')).toHaveLength(2 * HISTORY_PAGE)
  })
})
