import { describe, expect, it, vi } from 'vitest'
import { render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import type { ReactNode } from 'react'
import { TooltipProvider } from '@/components/ui/tooltip'
import type { InspectColumn, InspectResult } from '@/lib/catalog'
import type { TableMetadata } from '@/lib/iceberg'
import { parseJSON } from '@/lib/json'
import { ColumnStats } from './ColumnDetail'
import type { TableCommit } from './CommitBar'
import { EncryptionKeysCard, StatisticsPanel } from './StatisticsPanel'

const footer = vi.hoisted(() => vi.fn())
vi.mock('@/lib/catalog', async (orig) => ({ ...(await orig<typeof import('@/lib/catalog')>()), statisticsFooter: footer }))

const S = '1152921504606846977'
const md = parseJSON<TableMetadata>(`{
  "format-version": 3, "table-uuid": "u", "location": "s3://wh/ns/t", "last-updated-ms": 0, "last-column-id": 2, "current-schema-id": 0,
  "schemas": [{"type": "struct", "schema-id": 0, "fields": [{"id": 1, "name": "id", "type": "long", "required": true}, {"id": 2, "name": "region", "type": "string", "required": false}]}],
  "partition-specs": [{"spec-id": 0, "fields": []}], "default-spec-id": 0, "current-snapshot-id": ${S},
  "snapshots": [{"snapshot-id": ${S}, "timestamp-ms": 1700000000000, "summary": {"operation": "append"}, "key-id": "tk-1"}],
  "statistics": [{"snapshot-id": ${S}, "statistics-path": "s3://wh/ns/t/metadata/s.stats", "file-size-in-bytes": 1200, "file-footer-size-in-bytes": 400,
    "blob-metadata": [{"type": "apache-datasketches-theta-v1", "snapshot-id": ${S}, "sequence-number": 4, "fields": [2], "properties": {"ndv": "12345"}}]}],
  "partition-statistics": [{"snapshot-id": ${S}, "statistics-path": "s3://wh/ns/t/metadata/p.parquet", "file-size-in-bytes": 2048}],
  "encryption-keys": [{"key-id": "tk-1", "encrypted-key-metadata": "c2VjcmV0LWtleS1tYXRlcmlhbA==", "encrypted-by-id": "kms-master"}]
}`)

function fakeCommit(): TableCommit {
  return { apply: vi.fn(), stage: vi.fn(), pending: false, error: null, conflict: false, reset: vi.fn(), reload: vi.fn() } as unknown as TableCommit
}

function wrap(ui: ReactNode) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return render(
    <QueryClientProvider client={qc}>
      <TooltipProvider>{ui}</TooltipProvider>
    </QueryClientProvider>,
  )
}

const where = { cluster: 'dev', wh: 'wh', ns: ['ns'], table: 't' }

describe('StatisticsPanel', () => {
  it('lists statistics files with their blobs and partition statistics', () => {
    wrap(<StatisticsPanel md={md} where={where} id={{ namespace: ['ns'], name: 't' }} commit={fakeCommit()} />)
    const item = screen.getByRole('listitem', { name: `Statistics of snapshot ${S}` })
    expect(within(item).getByText('current')).toBeInTheDocument()
    expect(within(item).getByText('Theta sketch')).toBeInTheDocument()
    expect(within(item).getByText('region')).toBeInTheDocument()
    expect(within(item).getByText('12,345')).toBeInTheDocument()
    expect(within(item).getByText('s3://wh/ns/t/metadata/s.stats')).toBeInTheDocument()
    expect(screen.getByText('Partition statistics')).toBeInTheDocument()
    expect(screen.getByText('s3://wh/ns/t/metadata/p.parquet')).toBeInTheDocument()
  })

  it('reads the footer on demand', async () => {
    footer.mockResolvedValue({
      blobs: [{ type: 'apache-datasketches-theta-v1', fields: [2], snapshotId: S, sequenceNumber: '4', offset: 4, length: 96, compressionCodec: 'zstd' }],
      properties: { 'created-by': 'Trino version 476' },
      payloadSize: 300,
      compressed: false,
      problems: ['the file is 1100 bytes, the table metadata records 1200'],
    })
    wrap(<StatisticsPanel md={md} where={where} id={{ namespace: ['ns'], name: 't' }} commit={fakeCommit()} />)
    await userEvent.click(screen.getByRole('button', { name: /Read footer/ }))
    expect(await screen.findByText('Trino version 476')).toBeInTheDocument()
    expect(footer).toHaveBeenCalledWith('dev', 'wh', ['ns'], 't', 's3://wh/ns/t/metadata/s.stats')
    expect(screen.getByText('zstd')).toBeInTheDocument()
    expect(screen.getByText(/the table metadata records 1200/)).toBeInTheDocument()
  })

  it('removes a snapshot statistics after confirmation', async () => {
    const commit = fakeCommit()
    wrap(<StatisticsPanel md={md} where={where} id={{ namespace: ['ns'], name: 't' }} commit={commit} />)
    const item = screen.getByRole('listitem', { name: `Statistics of snapshot ${S}` })
    await userEvent.click(within(item).getByRole('button', { name: /Remove/ }))
    const dialog = await screen.findByRole('dialog')
    expect(within(dialog).getByText(/Query engines stop using these statistics/)).toBeInTheDocument()
    // Keep the partition statistics: only remove-statistics is committed.
    await userEvent.click(within(dialog).getAllByRole('checkbox')[1])
    await userEvent.click(within(dialog).getByRole('button', { name: 'Remove statistics' }))
    expect(commit.apply).toHaveBeenCalledTimes(1)
    const change = vi.mocked(commit.apply).mock.calls[0][0]
    expect(change.updates).toEqual([{ action: 'remove-statistics', 'snapshot-id': S }])
    expect(change.requirements).toEqual([{ type: 'assert-table-uuid', uuid: 'u' }])
  })

  it('explains how statistics are produced when there are none', () => {
    wrap(<StatisticsPanel md={{ ...md, statistics: [], 'partition-statistics': [] }} where={where} id={{ namespace: ['ns'], name: 't' }} commit={fakeCommit()} />)
    expect(screen.getByText('No statistics files')).toBeInTheDocument()
    expect(screen.queryByText('Partition statistics')).not.toBeInTheDocument()
  })
})

describe('EncryptionKeysCard', () => {
  it('shows key ids and sizes, never key material', () => {
    const { container } = wrap(<EncryptionKeysCard md={md} />)
    expect(screen.getByText('tk-1')).toBeInTheDocument()
    expect(screen.getByText('kms-master')).toBeInTheDocument()
    expect(screen.getByText('19-byte key metadata')).toBeInTheDocument()
    expect(screen.getByText(/Encrypts the manifest lists of 1 snapshot/)).toBeInTheDocument()
    expect(container.textContent).not.toContain('c2VjcmV0')
    expect(screen.queryByRole('button')).not.toBeInTheDocument()
  })

  it('renders nothing without encryption metadata', () => {
    const { container } = wrap(<EncryptionKeysCard md={{ ...md, 'encryption-keys': undefined, snapshots: [] }} />)
    expect(container.textContent).toBe('')
  })
})

describe('ColumnStats for v3 bounds', () => {
  const result = { summary: { dataFiles: 2, dataSize: 100 }, truncated: false } as InspectResult
  const base: InspectColumn = { id: 2, path: 'c', type: 'geometry', valueCount: 10, nullCount: 0, filesWithStats: 2 }
  it('shows a geometry bounding box', () => {
    wrap(<ColumnStats col={{ ...base, lower: 'POINT (-3 0)', upper: 'POINT (10 8)', bbox: { xmin: -3, ymin: 0, xmax: 10, ymax: 8, zmin: 1, zmax: 2 } }} result={result} />)
    expect(screen.getByText('Bounding box')).toBeInTheDocument()
    expect(screen.getByText('x -3 … 10')).toBeInTheDocument()
    expect(screen.getByText('y 0 … 8')).toBeInTheDocument()
    expect(screen.getByText('z 1 … 2')).toBeInTheDocument()
    expect(screen.queryByText('Minimum')).not.toBeInTheDocument()
  })

  it('notes a geography box across the antimeridian', () => {
    wrap(<ColumnStats col={{ ...base, type: 'geography', bbox: { xmin: -180, ymin: -10, xmax: 180, ymax: 10, crossesAntimeridian: true } }} result={result} />)
    expect(screen.getByText(/crosses the antimeridian/)).toBeInTheDocument()
  })

  it('shows variant bounds per path', () => {
    wrap(
      <ColumnStats
        col={{
          ...base,
          type: 'variant',
          lower: "$['age']=18",
          upper: "$['age']=30",
          variantBounds: [
            { path: "$['age']", type: 'long', lower: '18', upper: '30' },
            { path: "$['tag']", mixedTypes: true },
          ],
        }}
        result={result}
      />,
    )
    const table = screen.getByRole('table', { name: 'Variant field bounds' })
    expect(within(table).getByText("$['age']")).toBeInTheDocument()
    expect(within(table).getByText('30')).toBeInTheDocument()
    expect(within(table).getByText(/mixed types/)).toBeInTheDocument()
    expect(screen.getByText('2 field paths (below)')).toBeInTheDocument()
  })
})
