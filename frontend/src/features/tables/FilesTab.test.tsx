import { describe, expect, it, vi } from 'vitest'
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { TooltipProvider } from '@/components/ui/tooltip'
import type { InspectResult } from '@/lib/catalog'
import type { TableMetadata } from '@/lib/iceberg'
import { FilesTab } from './FilesTab'

const loc = 's3://wh/ns/t'
const md = {
  'format-version': 3,
  'table-uuid': 'u',
  location: loc,
  'last-updated-ms': 0,
  'last-column-id': 2,
  'current-schema-id': 0,
  schemas: [{ type: 'struct', 'schema-id': 0, fields: [{ id: 1, name: 'id', type: 'long', required: true }, { id: 2, name: 'region', type: 'string', required: false }] }],
  'partition-specs': [{ 'spec-id': 0, fields: [] }],
  'default-spec-id': 0,
} as unknown as TableMetadata

const dv = (ref: string, offset: number, records: number) => ({
  path: `${loc}/data/dv.puffin`,
  content: 'deletion-vector' as const,
  format: 'puffin',
  specId: 0,
  records,
  size: 600,
  status: 'added' as const,
  referencedDataFile: `${loc}/data/${ref}`,
  contentOffset: offset,
  contentSizeInBytes: 40,
})

const result: InspectResult = {
  snapshotId: '7',
  manifestList: `${loc}/metadata/list.avro`,
  summary: {
    manifests: 2,
    dataManifests: 1,
    deleteManifests: 1,
    dataFiles: 2,
    positionDeleteFiles: 0,
    equalityDeleteFiles: 1,
    deletionVectors: 2,
    puffinFiles: 1,
    records: 150,
    deleteFileRecords: 12,
    positionDeleteRecords: 0,
    equalityDeleteRecords: 7,
    deletionVectorRecords: 5,
    liveRecords: 145,
    liveRecordsUpperBound: true,
    dataSize: 1 << 20,
    deleteSize: 880,
    entriesScanned: 5,
    manifestsScanned: 2,
    filesWithoutStats: 0,
  },
  manifests: [],
  files: [
    { path: `${loc}/data/a.parquet`, content: 'data', format: 'parquet', specId: 0, records: 100, size: 1 << 19, status: 'added', firstRowId: 0, firstRowIdInherited: true },
    { path: `${loc}/data/b.parquet`, content: 'data', format: 'parquet', specId: 0, records: 50, size: 1 << 19, status: 'added', firstRowId: 100, firstRowIdInherited: true },
    dv('a.parquet', 4, 2),
    dv('b.parquet', 44, 3),
    { path: `${loc}/data/eq.parquet`, content: 'equality-deletes', format: 'parquet', specId: 0, records: 7, size: 800, status: 'added', equalityIds: [1, 2] },
  ],
  partitions: [],
  columns: [],
  truncated: false,
  filesTruncated: false,
}

describe('FilesTab', () => {
  it('shows deletion vectors, equality delete columns and live rows', async () => {
    const errors = vi.spyOn(console, 'error')
    render(
      <TooltipProvider>
        <FilesTab q={{ data: result, error: null, isPending: false, refetch: () => undefined }} md={md} />
      </TooltipProvider>,
    )
    expect(screen.getByText(/at most: equality deletes not applied/)).toBeInTheDocument()
    expect(screen.getByText('145', { exact: false })).toBeInTheDocument()
    expect(screen.getByText(/2 deletion vectors in 1 Puffin file/)).toBeInTheDocument()
    await userEvent.click(screen.getByRole('button', { name: /^Files/ }))
    expect(screen.getAllByText('deletion vector')).toHaveLength(2)
    expect(screen.getAllByText('data/a.parquet')).toHaveLength(2) // the data file, and the vector that applies to it
    expect(screen.getAllByText(/applies to/)).toHaveLength(2)
    expect(screen.getByText('id, region')).toBeInTheDocument()
    // v3: row ids of data files, marked when inherited from the manifest.
    expect(screen.getByRole('columnheader', { name: 'First row ID' })).toBeInTheDocument()
    expect(screen.getAllByTitle('Inherited from the manifest').map((e) => e.textContent)).toEqual(['0*', '100*'])
    // Each vector is its own row although both share the Puffin file.
    expect(errors.mock.calls.flat().join(' ')).not.toMatch(/same key/)
    errors.mockRestore()
  })
})
