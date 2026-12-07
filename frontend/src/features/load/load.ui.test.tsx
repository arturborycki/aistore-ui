import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest'
import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { createMemoryRouter, RouterProvider } from 'react-router'
import { ToastProvider } from '@/components/ui/toast'
import { TooltipProvider } from '@/components/ui/tooltip'
import type { Me } from '@/lib/session'
import { CreateTablePage } from '@/features/tables/CreateTablePage'
import { LoadDataDialog } from './LoadDataDialog'

const auth = vi.hoisted(() => ({ me: null as unknown }))
vi.mock('@/auth/AuthContext', () => ({
  useAuth: () => ({ me: auth.me }),
  useMe: () => auth.me,
}))

function me(load?: NonNullable<Me['features']>['load']): Me {
  return {
    user: { sub: 's', username: 'alice', method: 'builtin', admin: false },
    csrfToken: 'tok',
    clusters: [{ id: 'local', name: 'Local', available: true }],
    expiresAt: '',
    idleTimeoutSeconds: 900,
    features: load ? { load } : {},
    version: 'test',
  }
}

beforeAll(() => {
  globalThis.ResizeObserver ??= class {
    observe() {}
    unobserve() {}
    disconnect() {}
  } as unknown as typeof ResizeObserver
})

const json = (status: number, body: unknown) => new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } })

const BASE = '/c/local/wh/wh/ns/sales'

function renderAt(path: string, element: React.ReactNode, routePath: string) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  const router = createMemoryRouter(
    [
      { path: routePath, element },
      { path: '/c/:cluster/wh/:wh/ns/:ns/t/:table', element: <p>table page</p> },
    ],
    { initialEntries: [path] },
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
  return router
}

// ---------------------------------------------------------------- XHR

class FakeXHR {
  static last: FakeXHR | null = null
  static respond: (x: FakeXHR) => void = () => {}
  url = ''
  body: FormData | null = null
  status = 0
  statusText = ''
  responseText = ''
  upload: { onprogress: ((e: ProgressEvent) => void) | null; onload: ((e: ProgressEvent) => void) | null } = { onprogress: null, onload: null }
  onload: ((e: ProgressEvent) => void) | null = null
  onerror: ((e: ProgressEvent) => void) | null = null
  onabort: ((e: ProgressEvent) => void) | null = null
  open(_m: string, u: string) {
    this.url = u
    FakeXHR.last = this
  }
  setRequestHeader() {}
  getAllResponseHeaders() {
    return ''
  }
  send(b: FormData) {
    this.body = b
    queueMicrotask(() => FakeXHR.respond(this))
  }
  abort() {
    this.onabort?.(new ProgressEvent('abort'))
  }
  finish(status: number, body: unknown) {
    this.upload.onload?.(new ProgressEvent('load'))
    this.status = status
    this.responseText = JSON.stringify(body)
    this.onload?.(new ProgressEvent('load'))
  }
}

const fetchMock = vi.fn<typeof fetch>()
beforeEach(() => {
  fetchMock.mockReset()
  vi.stubGlobal('fetch', fetchMock)
  vi.stubGlobal('XMLHttpRequest', FakeXHR)
  FakeXHR.last = null
})
afterEach(() => vi.unstubAllGlobals())

const csvFile = () => new File(['Order ID,amount,city\n1,9.50,Oslo\n2,3.25,\n'], 'orders-2026.csv', { type: 'text/csv' })

const inferred = {
  schema: {
    type: 'struct',
    'schema-id': 0,
    fields: [
      { id: 1, name: 'Order ID', type: 'long', required: false },
      { id: 2, name: 'amount', type: 'decimal(9, 2)', required: false },
      { id: 3, name: 'city', type: 'string', required: false },
    ],
  },
  columns: ['Order ID', 'amount', 'city'],
  rows: [
    ['1', '9.50', 'Oslo'],
    ['2', '3.25', null],
  ],
  rowCount: -1,
  warnings: [{ column: 'city', message: '1 of 2 sampled values are empty' }],
}

describe('capability gating', () => {
  it('hides "From a file" when loading is off', async () => {
    auth.me = me()
    renderAt(`${BASE}/new-table?source=file`, <CreateTablePage />, '/c/:cluster/wh/:wh/ns/:ns/new-table')
    expect(await screen.findByRole('heading', { name: 'Create table' })).toBeVisible()
    expect(screen.queryByRole('radio', { name: 'From a file' })).toBeNull()
    expect(screen.queryByLabelText('File to load')).toBeNull()
    expect(screen.getByRole('button', { name: 'Create table' })).toBeVisible()
  })

  it('offers it when the server allows a format', async () => {
    auth.me = me({ enabled: true, maxBytes: 1 << 20, formats: ['csv'] })
    renderAt(`${BASE}/new-table`, <CreateTablePage />, '/c/:cluster/wh/:wh/ns/:ns/new-table')
    await userEvent.click(await screen.findByRole('radio', { name: 'From a file' }))
    expect(screen.getByLabelText('File to load')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Create and load' })).toBeVisible()
  })
})

describe('create a table from a file', () => {
  it('infers the schema, creates the table, then loads with the mapping back to file columns', async () => {
    auth.me = me({ enabled: true, maxBytes: 1 << 20, formats: ['csv', 'parquet'] })
    let created: Record<string, unknown> | null = null
    fetchMock.mockImplementation(async (url, init) => {
      const u = String(url)
      if (u.endsWith('/load/preview')) {
        const fd = init!.body as FormData
        expect([...fd.keys()]).toEqual(['options', 'sample'])
        expect(JSON.parse(fd.get('options') as string)).toMatchObject({ format: 'csv', fileSize: csvFile().size, formatVersion: 2 })
        return json(200, inferred)
      }
      if (u.endsWith('/ns/sales/tables') && init?.method === 'POST') {
        created = JSON.parse(init.body as string)
        return json(200, { metadata: { 'current-schema-id': 0, 'format-version': 2, schemas: [] } })
      }
      return json(404, { error: { message: 'unexpected ' + u, type: 'NotFound', code: 404 } })
    })
    FakeXHR.respond = (x) => x.finish(200, { snapshotId: '7477310329839270000', rows: 2, dataFiles: 1, bytesRead: 40, bytesWritten: 900, warnings: [] })

    const router = renderAt(`${BASE}/new-table?source=file`, <CreateTablePage />, '/c/:cluster/wh/:wh/ns/:ns/new-table')
    await userEvent.upload(await screen.findByLabelText('File to load'), csvFile())

    // The table name follows the file name; the schema and sample come from the preview.
    expect(screen.getByLabelText('Table name')).toHaveValue('orders_2026')
    const names = await screen.findAllByLabelText('Column name')
    expect(names.map((n) => (n as HTMLInputElement).value)).toEqual(['Order ID', 'amount', 'city'])
    expect(screen.getByRole('list', { name: 'Warnings' })).toHaveTextContent('1 of 2 sampled values are empty')
    expect(within(screen.getByRole('table', { name: 'Sample rows of the file' })).getByText('Oslo')).toBeVisible()

    // A space is not allowed in a column name: rename it.
    await userEvent.clear(names[0])
    await userEvent.type(names[0], 'order_id')
    await userEvent.click(screen.getByRole('button', { name: 'Create and load' }))

    await waitFor(() => expect(router.state.location.pathname).toBe(`${BASE}/t/orders_2026`))
    expect(router.state.location.search).toBe('?tab=preview')
    expect(created).toMatchObject({ name: 'orders_2026' })
    const plan = JSON.parse(FakeXHR.last!.body!.get('plan') as string)
    expect([...FakeXHR.last!.body!.keys()]).toEqual(['plan', 'file'])
    expect(FakeXHR.last!.url).toBe('/api/c/local/wh/wh/ns/sales/t/orders_2026/data')
    expect(plan).toMatchObject({
      format: 'csv',
      schemaId: 0,
      fileSize: csvFile().size,
      mapping: [
        { table: 'order_id', file: 'Order ID' },
        { table: 'amount', file: 'amount' },
        { table: 'city', file: 'city' },
      ],
    })
    expect(plan.loadId).toMatch(/^[0-9a-f-]{36}$/)
    expect(await screen.findByText(/2 rows · 1 data file · snapshot 7477310329839270000/)).toBeVisible()
  })

  it('keeps the created table and shows row errors when the load is rejected', async () => {
    auth.me = me({ enabled: true, maxBytes: 1 << 20, formats: ['csv'] })
    fetchMock.mockImplementation(async (url) => {
      const u = String(url)
      if (u.endsWith('/load/preview')) return json(200, { ...inferred, schema: { ...inferred.schema, fields: inferred.schema.fields.map((f) => (f.name === 'Order ID' ? { ...f, name: 'order_id' } : f)) }, columns: ['order_id', 'amount', 'city'] })
      return json(200, { metadata: { 'current-schema-id': 0 } })
    })
    FakeXHR.respond = (x) =>
      x.finish(422, { error: { message: '1 row error(s)', type: 'LoadRejected', code: 422, details: { errors: [{ line: 3, row: 2, column: 'amount', message: 'not a decimal: "abc"' }] } } })

    const router = renderAt(`${BASE}/new-table?source=file`, <CreateTablePage />, '/c/:cluster/wh/:wh/ns/:ns/new-table')
    await userEvent.upload(await screen.findByLabelText('File to load'), csvFile())
    await screen.findAllByLabelText('Column name')
    await userEvent.click(screen.getByRole('button', { name: 'Create and load' }))

    const table = await screen.findByRole('table', { name: 'Rejected rows' })
    expect(within(table).getByText('not a decimal: "abc"')).toBeVisible()
    expect(within(table).getByText('amount')).toBeVisible()
    expect(screen.getByText(/The table orders_2026 was created, but no rows were loaded/)).toBeVisible()
    expect(screen.getByRole('button', { name: 'Load again…' })).toBeVisible()
    expect(screen.getByRole('link', { name: 'Open table' })).toHaveAttribute('href', `${BASE}/t/orders_2026`)
    expect(router.state.location.pathname).toBe(`${BASE}/new-table`)
  })
})

describe('append to a table', () => {
  const appendPreview = {
    ...inferred,
    columns: ['order_id', 'amount', 'city', 'extra'],
    tableSchema: {
      type: 'struct',
      'schema-id': 4,
      fields: [
        { id: 1, name: 'order_id', type: 'long', required: true },
        { id: 2, name: 'amount', type: 'decimal(9, 2)', required: false },
        { id: 3, name: 'town', type: 'string', required: false },
      ],
    },
    schemaId: 4,
    formatVersion: 2,
    mapping: [
      { table: 'order_id', file: 'order_id' },
      { table: 'amount', file: 'amount' },
      { table: 'town', file: '' },
    ],
    problems: [],
  }

  function openDialog() {
    return renderAt(`${BASE}/t/orders`, <LoadDataDialog cluster="local" wh="wh" ns={['sales']} table="orders" onOpenChange={() => {}} />, '/c/:cluster/wh/:wh/ns/:ns/t/:table')
  }

  it('lets the user change matches and loads with the schema id of the preview', async () => {
    auth.me = me({ enabled: true, maxBytes: 1 << 20, formats: ['csv'] })
    fetchMock.mockImplementation(async (_url, init) => {
      expect(JSON.parse((init!.body as FormData).get('options') as string)).toMatchObject({ table: 'orders' })
      return json(200, appendPreview)
    })
    FakeXHR.respond = (x) => x.finish(200, { snapshotId: 5, rows: 2, dataFiles: 1, bytesRead: 40, bytesWritten: 900, warnings: [] })
    openDialog()
    await userEvent.upload(await screen.findByLabelText('File to load'), csvFile())
    const town = await screen.findByLabelText('File column for town')
    expect(town).toHaveValue('')
    expect(screen.getByText(/Ignored file columns/)).toHaveTextContent('city, extra')

    await userEvent.selectOptions(town, 'city')
    expect(screen.getByText(/Ignored file columns/)).toHaveTextContent('extra')
    // A required column without a file column blocks the load.
    await userEvent.selectOptions(screen.getByLabelText('File column for order_id'), '')
    expect(screen.getByRole('button', { name: 'Load' })).toBeDisabled()
    expect(screen.getByText(/order_id is required/)).toBeVisible()
    await userEvent.selectOptions(screen.getByLabelText('File column for order_id'), 'order_id')

    await userEvent.click(screen.getByRole('button', { name: 'Load' }))
    await waitFor(() => expect(FakeXHR.last).not.toBeNull())
    const plan = JSON.parse(FakeXHR.last!.body!.get('plan') as string)
    expect(plan.schemaId).toBe(4)
    expect(plan.mapping).toEqual([
      { table: 'order_id', file: 'order_id' },
      { table: 'amount', file: 'amount' },
      { table: 'town', file: 'city' },
    ])
    expect(await screen.findByText(/Data loaded/)).toBeVisible()
  })

  it('previews again when the table schema changed (409)', async () => {
    auth.me = me({ enabled: true, maxBytes: 1 << 20, formats: ['csv'] })
    fetchMock.mockImplementation(async () => json(200, appendPreview))
    FakeXHR.respond = (x) => x.finish(409, { error: { message: 'schema changed', type: 'SchemaChanged', code: 409 } })
    openDialog()
    await userEvent.upload(await screen.findByLabelText('File to load'), csvFile())
    await screen.findByLabelText('File column for town')
    expect(fetchMock).toHaveBeenCalledTimes(1)
    await userEvent.click(screen.getByRole('button', { name: 'Load' }))
    expect(await screen.findByText(/schema changed since the preview/)).toBeVisible()
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2))
  })

  it('shows a busy server as a failure with Load again', async () => {
    auth.me = me({ enabled: true, maxBytes: 1 << 20, formats: ['csv'] })
    fetchMock.mockImplementation(async () => json(200, appendPreview))
    FakeXHR.respond = (x) => x.finish(429, { error: { message: 'no free load slot', type: 'LoadBusy', code: 429 } })
    openDialog()
    await userEvent.upload(await screen.findByLabelText('File to load'), csvFile())
    await screen.findByLabelText('File column for town')
    await userEvent.click(screen.getByRole('button', { name: 'Load' }))
    expect(await screen.findByText('Too many loads')).toBeVisible()
    await userEvent.click(screen.getByRole('button', { name: 'Load again' }))
    expect(screen.queryByText('Too many loads')).toBeNull()
    expect(screen.getByRole('button', { name: 'Load' })).toBeEnabled()
  })
})
