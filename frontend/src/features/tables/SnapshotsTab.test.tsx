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

  it('shows v3 row lineage in the snapshot detail', async () => {
    const md = metadata(2)
    md['format-version'] = 3
    md.snapshots![0]['first-row-id'] = undefined // written before the upgrade
    md.snapshots![1]['first-row-id'] = 1000
    md.snapshots![1]['added-rows'] = 10
    render(
      <TooltipProvider>
        <SnapshotsTab md={md} />
      </TooltipProvider>,
    )
    const [newest, oldest] = within(screen.getByRole('list', { name: 'Snapshot history' })).getAllByRole('button', { expanded: false })
    await userEvent.click(newest)
    expect(screen.getByText('First row ID')).toBeInTheDocument()
    expect(screen.getByText('1,000')).toBeInTheDocument()
    await userEvent.click(oldest)
    expect(screen.getByText('none (written before v3)')).toBeInTheDocument()
  })

  it('shows delete counters next to the record counters', () => {
    const md = metadata(1)
    md.snapshots![0].summary = { operation: 'delete', 'added-position-deletes': '5', 'added-delete-files': '2', 'added-dvs': '2' }
    render(
      <TooltipProvider>
        <SnapshotsTab md={md} />
      </TooltipProvider>,
    )
    expect(screen.getByText('+5 position deletes')).toBeInTheDocument()
    expect(screen.getByText('2 delete files added (2 deletion vectors)')).toBeInTheDocument()
  })

  it('hides row lineage on v2 tables', async () => {
    render(
      <TooltipProvider>
        <SnapshotsTab md={metadata(1)} />
      </TooltipProvider>,
    )
    await userEvent.click(within(screen.getByRole('list', { name: 'Snapshot history' })).getByRole('button', { expanded: false }))
    expect(screen.getByText('Sequence number')).toBeInTheDocument()
    expect(screen.queryByText('First row ID')).not.toBeInTheDocument()
  })
})
