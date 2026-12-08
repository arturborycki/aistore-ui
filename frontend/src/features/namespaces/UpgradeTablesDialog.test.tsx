import { describe, expect, it, vi } from 'vitest'
import { render, screen } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { ToastProvider } from '@/components/ui/toast'
import { TooltipProvider } from '@/components/ui/tooltip'
import * as catalog from '@/lib/catalog'
import type { LoadTableResult } from '@/lib/iceberg'
import { UpgradeTablesDialog } from './UpgradeTablesDialog'

vi.mock('@/lib/catalog', async (orig) => ({ ...(await orig<typeof import('@/lib/catalog')>()), listAllTables: vi.fn(), loadTable: vi.fn() }))

function table(version: number, summary: Record<string, string>): LoadTableResult {
  return {
    metadata: {
      'format-version': version,
      'table-uuid': 'u',
      location: 's3://wh/t',
      'last-updated-ms': 0,
      'last-column-id': 1,
      'current-schema-id': 0,
      schemas: [],
      'default-spec-id': 0,
      'partition-specs': [],
      'current-snapshot-id': '5',
      refs: { main: { 'snapshot-id': '5', type: 'branch' } },
      snapshots: [{ 'snapshot-id': '5', 'timestamp-ms': 0, summary: { operation: 'delete', ...summary } }],
    },
  }
}

describe('UpgradeTablesDialog', () => {
  it('flags tables with position deletes before upgrading to v3', async () => {
    vi.mocked(catalog.listAllTables).mockResolvedValue({
      items: [
        { namespace: ['ns'], name: 'orders' },
        { namespace: ['ns'], name: 'clean' },
        { namespace: ['ns'], name: 'done' },
      ],
      truncated: false,
    })
    const tables: Record<string, LoadTableResult> = {
      orders: table(2, { 'total-position-deletes': '1200', 'total-delete-files': '3' }),
      clean: table(2, { 'total-position-deletes': '0', 'total-delete-files': '0' }),
      done: table(3, { 'total-position-deletes': '10' }), // already v3: nothing to check
    }
    vi.mocked(catalog.loadTable).mockImplementation(async (_c, _w, _n, name) => tables[name])
    render(
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
        <ToastProvider>
          <TooltipProvider>
            <UpgradeTablesDialog cluster="c" wh="wh" ns={['ns']} open onOpenChange={() => undefined} />
          </TooltipProvider>
        </ToastProvider>
      </QueryClientProvider>,
    )
    expect(await screen.findByText('main: 1,200 position deletes')).toBeInTheDocument()
    expect(screen.getAllByText(/position deletes/).filter((e) => e.textContent?.includes('main:'))).toHaveLength(1)
    expect(screen.getByText(/1 table has position deletes \(see the list\)\. Existing position delete files stay valid/)).toBeInTheDocument()
    expect(screen.getByText(/every engine that reads or writes these tables support Iceberg v3/)).toBeInTheDocument()
    expect(catalog.loadTable).toHaveBeenCalledWith('c', 'wh', ['ns'], 'orders', 'refs')
  })
})
