import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest'
import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { createMemoryRouter, RouterProvider } from 'react-router'
import { ToastProvider } from '@/components/ui/toast'
import { TooltipProvider } from '@/components/ui/tooltip'
import { ImportParquetDialog } from './ImportParquetDialog'

beforeAll(() => {
  globalThis.ResizeObserver ??= class {
    observe() {}
    unobserve() {}
    disconnect() {}
  } as unknown as typeof ResizeObserver
})

const json = (status: number, body: unknown) => new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } })
const fetchMock = vi.fn<typeof fetch>()
beforeEach(() => {
  fetchMock.mockReset()
  vi.stubGlobal('fetch', fetchMock)
})
afterEach(() => vi.unstubAllGlobals())

const BASE = '/api/c/local/wh/wh/ns/sales/t/orders/import'

function renderDialog(onImported = vi.fn(), onOpenChange = vi.fn()) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  const router = createMemoryRouter(
    [{ path: '/', element: <ImportParquetDialog cluster="local" wh="wh" ns={['sales']} table="orders" onOpenChange={onOpenChange} onImported={onImported} /> }],
    { initialEntries: ['/'] },
  )
  render(
    <QueryClientProvider client={qc}>
      <ToastProvider>
        <TooltipProvider>
          <RouterProvider router={router} />
        </TooltipProvider>
      </ToastProvider>
    </QueryClientProvider>,
  )
  return { onImported, onOpenChange }
}

type Call = { url: string; method: string; body: unknown }
const calls: Call[] = []

/** Answers the import routes like the server: a landing bucket with one folder. */
function server(opts: { check?: (keys: string[]) => unknown; importStatus?: number; importBody?: unknown } = {}) {
  calls.length = 0
  fetchMock.mockImplementation(async (input, init) => {
    const url = String(input)
    const body = init?.body ? JSON.parse(String(init.body)) : undefined
    calls.push({ url, method: init?.method ?? 'GET', body })
    const u = new URL(url, 'http://x')
    if (u.pathname === `${BASE}/list`) {
      const prefix = u.searchParams.get('prefix') ?? ''
      if (u.searchParams.get('bucket') !== 'landing') return json(403, { error: { message: 'AIStor refused listing the bucket', type: 'AccessDenied', code: 403 } })
      if (prefix === '') return json(200, { bucket: 'landing', prefix: '', folders: ['2026/'], objects: [], other: 0 })
      return json(200, {
        bucket: 'landing',
        prefix,
        folders: [],
        objects: [
          { key: '2026/a.parquet', size: 2048, lastModified: '2026-11-01T10:00:00Z' },
          { key: '2026/b.parquet', size: 1024 },
        ],
        other: 1,
      })
    }
    if (u.pathname === `${BASE}/check`) {
      const keys = (body as { keys: string[] }).keys
      return json(
        200,
        opts.check?.(keys) ?? {
          schemaId: 3,
          formatVersion: 2,
          partitioned: false,
          nameMapping: 'set',
          ok: true,
          files: keys.map((k) => ({ key: k, size: 1, rows: 10, matchedBy: 'name', problems: [], warnings: [], ok: true })),
        },
      )
    }
    if (u.pathname === BASE) {
      const keys = (body as { keys: string[] }).keys
      return json(
        opts.importStatus ?? 200,
        opts.importBody ?? {
          snapshotId: 99,
          rows: 10 * keys.length,
          dataFiles: keys.length,
          bytesRead: 3072,
          bytesWritten: 3072,
          warnings: [],
          nameMappingSet: true,
          imported: keys.map((k) => ({ source: `s3://landing/${k}`, path: `s3://wh/sales/orders/data/import/x/${k.split('/').pop()}`, rows: 10 })),
        },
      )
    }
    return json(404, { error: { message: 'no route', type: 'NotFound', code: 404 } })
  })
}

async function browseTo2026(user: ReturnType<typeof userEvent.setup>) {
  await user.type(screen.getByLabelText('Bucket and folder'), 'landing')
  await user.click(screen.getByRole('button', { name: 'Open' }))
  await user.click(await screen.findByRole('button', { name: '2026/' }))
  await screen.findByRole('checkbox', { name: 'Select a.parquet' })
}

describe('ImportParquetDialog', () => {
  it('browses, checks and adds the selected files', async () => {
    server()
    const user = userEvent.setup()
    const { onImported } = renderDialog()
    const dialog = screen.getByRole('dialog', { name: 'Add Parquet files' })
    expect(within(dialog).getByRole('button', { name: 'Check files' })).toBeDisabled()

    await browseTo2026(user)
    // The breadcrumb leads back to the bucket; non-Parquet objects are counted.
    expect(within(screen.getByRole('navigation', { name: 'Folder' })).getByRole('button', { name: 'landing' })).toBeVisible()
    expect(screen.getByText(/1 other object here/)).toBeVisible()

    await user.click(screen.getByRole('checkbox', { name: 'Select all files shown' }))
    expect(screen.getByText('2 files selected · 3.00 KiB')).toBeVisible()
    await user.click(screen.getByRole('button', { name: 'Check files' }))

    expect(await screen.findByText(/All 2 files can be added \(20 rows\)/)).toBeVisible()
    expect(screen.getByText(/sets the table property/)).toBeVisible()
    const check = calls.find((c) => c.url.endsWith('/import/check'))!
    expect(check.method).toBe('POST')
    expect(check.body).toEqual({ bucket: 'landing', keys: ['2026/a.parquet', '2026/b.parquet'] })

    await user.click(screen.getByRole('button', { name: 'Add 2 files' }))
    const result = await screen.findByRole('region', { name: 'Parquet files added' })
    expect(within(result).getByText('2 files · 20 rows · snapshot 99')).toBeVisible()
    expect(within(result).getByText(/schema.name-mapping.default/)).toBeVisible()
    const run = calls.find((c) => c.url.endsWith('/import'))!
    const sent = run.body as { schemaId: number; loadId: string; keys: string[] }
    expect(sent.schemaId).toBe(3)
    expect(sent.keys).toEqual(['2026/a.parquet', '2026/b.parquet'])
    expect(sent.loadId).toMatch(/^[0-9a-f-]{36}$/)

    await user.click(screen.getByRole('button', { name: 'Done' }))
    expect(onImported).toHaveBeenCalledWith(expect.objectContaining({ snapshotId: 99 }))
  })

  it('lists the problems of files that cannot be added and leaves them out', async () => {
    server({
      check: (keys) => ({
        schemaId: 0,
        formatVersion: 2,
        partitioned: true,
        ok: false,
        files: keys.map((k) =>
          k.endsWith('b.parquet')
            ? { key: k, size: 1, rows: 5, matchedBy: 'name', problems: [{ column: 'ts', message: 'is INT64 TIMESTAMP(MILLIS, UTC) in the file', blocking: true }], warnings: [], ok: false }
            : { key: k, size: 1, rows: 10, matchedBy: 'id', partition: { region: 'eu' }, problems: [], warnings: [], ok: true },
        ),
      }),
    })
    const user = userEvent.setup()
    renderDialog()
    await browseTo2026(user)
    await user.click(screen.getByRole('checkbox', { name: 'Select a.parquet' }))
    await user.click(screen.getByRole('checkbox', { name: 'Select b.parquet' }))
    await user.click(screen.getByRole('button', { name: 'Check files' }))

    expect(await screen.findByText(/1 of 2 files can be added/)).toBeVisible()
    expect(within(screen.getByRole('list', { name: 'Problems of 2026/b.parquet' })).getByText(/TIMESTAMP\(MILLIS, UTC\)/)).toBeVisible()
    expect(screen.getByText('region=eu')).toBeVisible()
    expect(screen.getByRole('button', { name: 'Add 2 files' })).toBeDisabled()

    await user.click(screen.getByRole('button', { name: /Leave out the file that cannot be added/ }))
    await user.click(screen.getByRole('button', { name: 'Add 1 file' }))
    await screen.findByRole('region', { name: 'Parquet files added' })
    const run = calls.find((c) => c.url.endsWith('/import'))!
    expect((run.body as { keys: string[] }).keys).toEqual(['2026/a.parquet'])
  })

  it('lists shared problems once and says what to do when no file fits', async () => {
    const problems = [
      { column: 'shape', message: 'has CRS srid:4326 in the file, but the table column is geometry with the default CRS, OGC:CRS84.', blocking: true },
      { column: '', message: 'The file’s writer produced a variant layout the Parquet spec does not allow. Fix the writer, or try Load data, which reads the values and writes a new file when it can read them.', blocking: true },
    ]
    server({
      check: (keys) => ({
        schemaId: 0,
        formatVersion: 3,
        partitioned: false,
        ok: false,
        files: keys.map((k) => ({ key: k, size: 1, rows: 5, matchedBy: 'id', problems, warnings: [], ok: false })),
      }),
    })
    const user = userEvent.setup()
    renderDialog()
    await browseTo2026(user)
    await user.click(screen.getByRole('checkbox', { name: 'Select all files shown' }))
    await user.click(screen.getByRole('button', { name: 'Check files' }))

    expect(await screen.findByText('All 2 files have the same problems:')).toBeVisible()
    const shared = screen.getByRole('list', { name: 'Problems of every file that cannot be added' })
    expect(within(shared).getAllByRole('listitem')).toHaveLength(2)
    expect(within(shared).getByText(/default CRS, OGC:CRS84/)).toBeVisible()
    // The rows only say the file cannot be added; the problems are not repeated.
    expect(screen.queryByRole('list', { name: 'Problems of 2026/a.parquet' })).toBeNull()
    const table = screen.getByRole('table', { name: 'Checked files' })
    expect(within(table).getAllByText('Cannot be added')).toHaveLength(2)
    // The File column shows the name; the full key is its title.
    expect(within(table).getByText('a.parquet')).toHaveAttribute('title', '2026/a.parquet')
    // No file fits: a next step instead of a disabled button.
    expect(screen.getByText(/None of these files fit the table as they are\. Use Load data to convert a file, or change the table.s schema\./)).toBeVisible()
    expect(screen.queryByRole('button', { name: /^Add \d files?$/ })).toBeNull()
    expect(screen.queryByRole('button', { name: /Leave out/ })).toBeNull()
  })

  it('explains a refused import and a listing the user may not read', async () => {
    server({ importStatus: 403, importBody: { error: { message: 'AIStor refused copying a Parquet file into the table', type: 'AccessDenied', code: 403 } } })
    const user = userEvent.setup()
    renderDialog()
    await user.type(screen.getByLabelText('Bucket and folder'), 'Bad Bucket')
    await user.click(screen.getByRole('button', { name: 'Open' }))
    expect(screen.getByText(/not a valid bucket name/)).toBeVisible()
    expect(screen.getByLabelText('Bucket and folder')).toHaveAttribute('aria-invalid', 'true')

    await user.clear(screen.getByLabelText('Bucket and folder'))
    await user.type(screen.getByLabelText('Bucket and folder'), 's3://secret/')
    await user.click(screen.getByRole('button', { name: 'Open' }))
    expect(await screen.findByText(/AIStor refused listing the bucket/)).toBeVisible()

    await user.clear(screen.getByLabelText('Bucket and folder'))
    await user.type(screen.getByLabelText('Bucket and folder'), 'landing/2026')
    await user.click(screen.getByRole('button', { name: 'Open' }))
    await user.click(await screen.findByRole('checkbox', { name: 'Select a.parquet' }))
    await user.click(screen.getByRole('button', { name: 'Check files' }))
    await user.click(await screen.findByRole('button', { name: 'Add 1 file' }))
    const alert = await screen.findByRole('alert')
    expect(within(alert).getByText("You don't have access")).toBeVisible()
    expect(within(alert).getByText(/copying a Parquet file into the table/)).toBeVisible()
    await waitFor(() => expect(screen.getByRole('button', { name: 'Add 1 file' })).toBeEnabled())
  })
})
