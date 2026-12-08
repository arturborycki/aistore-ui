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

let lastQc: QueryClient | null = null

function renderAt(path: string, element: React.ReactNode, routePath: string) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  lastQc = qc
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

    // Without Phase 2 features none of their options are offered.
    expect(screen.queryByRole('checkbox', { name: 'Skip rows with bad values' })).toBeNull()
    expect(screen.queryByRole('radio', { name: /Replace all rows/ })).toBeNull()

    await userEvent.click(screen.getByRole('button', { name: 'Load' }))
    await waitFor(() => expect(FakeXHR.last).not.toBeNull())
    const plan = JSON.parse(FakeXHR.last!.body!.get('plan') as string)
    for (const k of ['mode', 'confirmTable', 'skipBadRows', 'maxSkippedRows', 'addColumns']) expect(plan).not.toHaveProperty(k)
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

// ---------------------------------------------------------------- Phase 2

const ALL_FEATURES = ['skipBadRows', 'replace', 'addColumns', 'createAndLoad']
const tagsType = { type: 'struct', fields: [{ id: 9, name: 'k', type: 'string', required: false }] }

describe('Phase 2: append options', () => {
  const preview2 = {
    ...inferred,
    columns: ['order_id', 'amount', 'city', 'meta'],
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
    extraColumns: [
      { file: 'city', type: 'string' },
      { file: 'meta', type: tagsType },
    ],
  }
  const ok = { snapshotId: 5, rows: 2, dataFiles: 1, bytesRead: 40, bytesWritten: 900, warnings: [] }

  function openDialog(onLoaded = vi.fn(), onOpenChange = vi.fn()) {
    renderAt(`${BASE}/t/orders`, <LoadDataDialog cluster="local" wh="wh" ns={['sales']} table="orders" onOpenChange={onOpenChange} onLoaded={onLoaded} />, '/c/:cluster/wh/:wh/ns/:ns/t/:table')
    return { onLoaded, onOpenChange }
  }

  async function pickFile() {
    await userEvent.upload(await screen.findByLabelText('File to load'), csvFile())
    await screen.findByLabelText('File column for town')
  }

  const sentPlan = () => JSON.parse(FakeXHR.last!.body!.get('plan') as string)

  it('offers only the features the server lists', async () => {
    auth.me = me({ enabled: true, maxBytes: 1 << 20, formats: ['csv'], features: ['skipBadRows'] })
    fetchMock.mockImplementation(async () => json(200, preview2))
    openDialog()
    await pickFile()
    expect(screen.getByRole('checkbox', { name: 'Skip rows with bad values' })).toBeVisible()
    expect(screen.queryByRole('radio', { name: /Replace all rows/ })).toBeNull()
    expect(screen.queryByRole('checkbox', { name: 'Add city to table' })).toBeNull()
    // Without addColumns the extra file columns are simply ignored.
    expect(screen.getByText(/Ignored file columns/)).toHaveTextContent('city, meta')
    expect(screen.getByText(/Ignored file columns/)).toHaveTextContent(/evolve the schema first/)
  })

  it('skips bad rows up to N and shows the skipped rows after the load', async () => {
    auth.me = me({ enabled: true, maxBytes: 1 << 20, formats: ['csv'], features: ALL_FEATURES })
    fetchMock.mockImplementation(async () => json(200, preview2))
    FakeXHR.respond = (x) =>
      x.finish(200, {
        ...ok,
        skippedRows: 3,
        skipped: [
          { line: 4, row: 3, column: 'amount', message: 'not a decimal: "abc"' },
          { line: 9, row: 8, column: 'order_id', message: 'null in a required column' },
        ],
      })
    const { onLoaded, onOpenChange } = openDialog()
    await pickFile()
    const max = screen.getByLabelText('Most rows to skip')
    expect(max).toHaveValue(1000)
    expect(max).toBeDisabled()
    await userEvent.click(screen.getByRole('checkbox', { name: 'Skip rows with bad values' }))
    expect(max).toBeEnabled()
    await userEvent.clear(max)
    await userEvent.type(max, '0')
    expect(screen.getByText(/a whole number, 1 or more/)).toBeVisible()
    expect(screen.getByRole('button', { name: 'Load' })).toBeDisabled()
    await userEvent.clear(max)
    await userEvent.type(max, '50')
    await userEvent.click(screen.getByRole('button', { name: 'Load' }))

    await waitFor(() => expect(FakeXHR.last).not.toBeNull())
    expect(sentPlan()).toMatchObject({ skipBadRows: true, maxSkippedRows: 50 })
    expect(sentPlan()).not.toHaveProperty('mode')
    expect(sentPlan()).not.toHaveProperty('addColumns')

    // The dialog stays open on the result: "3 rows skipped" and the sample, in the row error table.
    const result = await screen.findByRole('region', { name: 'Data loaded' })
    expect(within(result).getByText(/^3 rows skipped/)).toBeVisible()
    expect(within(result).getByText(/the first 2 are listed/)).toBeVisible()
    const skipped = within(result).getByRole('table', { name: 'Skipped rows' })
    expect(within(skipped).getByText('not a decimal: "abc"')).toBeVisible()
    expect(within(skipped).getByText('order_id')).toBeVisible()
    // The toast mentions them too.
    // (hidden: the modal dialog hides the rest of the page from the accessibility tree)
    expect(within(screen.getByRole('region', { name: 'Notifications', hidden: true })).getByText(/3 rows skipped/)).toBeInTheDocument()
    expect(onOpenChange).not.toHaveBeenCalled()
    await userEvent.click(screen.getByRole('button', { name: 'Done' }))
    expect(onLoaded).toHaveBeenCalledWith(expect.objectContaining({ skippedRows: 3 }))
    expect(onOpenChange).toHaveBeenCalledWith(false)
  })

  it('replaces the contents only after the table name is typed', async () => {
    auth.me = me({ enabled: true, maxBytes: 1 << 20, formats: ['csv'], features: ALL_FEATURES })
    fetchMock.mockImplementation(async () => json(200, preview2))
    FakeXHR.respond = (x) => x.finish(200, { ...ok, replaced: true, removedRows: 10, removedFiles: 3 })
    openDialog()
    await pickFile()
    expect(screen.getByRole('radio', { name: /Append rows/ })).toBeChecked()
    expect(screen.queryByLabelText('Type orders to confirm')).toBeNull()

    await userEvent.click(screen.getByRole('radio', { name: /Replace all rows/ }))
    expect(screen.getByText(/Every current row of/)).toHaveTextContent(/Older snapshots keep the removed rows .* until they are expired/)
    const go = screen.getByRole('button', { name: 'Replace contents' })
    expect(go).toBeDisabled()
    const confirm = screen.getByLabelText('Type orders to confirm')
    await userEvent.type(confirm, 'Orders')
    expect(go).toBeDisabled()
    await userEvent.clear(confirm)
    await userEvent.type(confirm, 'orders')
    expect(go).toBeEnabled()
    await userEvent.click(go)

    await waitFor(() => expect(FakeXHR.last).not.toBeNull())
    expect(sentPlan()).toMatchObject({ mode: 'replace', confirmTable: 'orders', schemaId: 4 })
    expect(sentPlan()).not.toHaveProperty('skipBadRows')
    const result = await screen.findByRole('region', { name: 'Table contents replaced' })
    expect(result).toHaveTextContent(/removed 10 rows \(3 data files\) and added 2 rows/)
  })

  it('going back to append sends no replace fields', async () => {
    auth.me = me({ enabled: true, maxBytes: 1 << 20, formats: ['csv'], features: ['replace'] })
    fetchMock.mockImplementation(async () => json(200, preview2))
    FakeXHR.respond = (x) => x.finish(200, ok)
    const { onOpenChange } = openDialog()
    await pickFile()
    await userEvent.click(screen.getByRole('radio', { name: /Replace all rows/ }))
    await userEvent.type(screen.getByLabelText('Type orders to confirm'), 'orders')
    await userEvent.click(screen.getByRole('radio', { name: /Append rows/ }))
    await userEvent.click(screen.getByRole('button', { name: 'Load' }))
    await waitFor(() => expect(onOpenChange).toHaveBeenCalledWith(false))
    expect(sentPlan()).not.toHaveProperty('mode')
    expect(sentPlan()).not.toHaveProperty('confirmTable')
  })

  it('adds checked file columns with a valid new name, and refreshes the table schema', async () => {
    auth.me = me({ enabled: true, maxBytes: 1 << 20, formats: ['csv'], features: ALL_FEATURES })
    fetchMock.mockImplementation(async () => json(200, preview2))
    FakeXHR.respond = (x) => x.finish(200, { ...ok, addedColumns: ['city_name', 'meta'] })
    openDialog()
    await pickFile()
    const invalidate = vi.spyOn(lastQc!, 'invalidateQueries')

    const city = screen.getByRole('checkbox', { name: 'Add city to table' })
    expect(city).not.toBeChecked()
    const name = screen.getByLabelText('Name of new column city')
    expect(name).toHaveValue('city')
    expect(name).toBeDisabled()
    await userEvent.click(city)
    expect(screen.getByText(/Ignored file columns/)).toHaveTextContent('meta')
    expect(screen.getByText(/Ignored file columns/)).not.toHaveTextContent('city')

    // An existing table column (any case) or a name that is not an identifier is refused.
    await userEvent.clear(name)
    await userEvent.type(name, 'Town')
    expect(screen.getByText('The table already has a column named Town')).toBeVisible()
    expect(name).toHaveAttribute('aria-invalid', 'true')
    expect(screen.getByRole('button', { name: 'Load' })).toBeDisabled()
    await userEvent.clear(name)
    await userEvent.type(name, 'city name')
    expect(screen.getByText(/letters, digits and underscores/)).toBeVisible()
    await userEvent.clear(name)
    await userEvent.type(name, 'city_name')
    expect(screen.getByRole('button', { name: 'Load' })).toBeEnabled()
    // Primitive types can be changed with the schema editor's type picker; nested ones are shown as inferred.
    await userEvent.selectOptions(screen.getByLabelText('Type of new column city'), 'uuid')
    await userEvent.selectOptions(screen.getByLabelText('Type of new column city'), 'string')
    expect(screen.queryByLabelText('Type of new column meta')).toBeNull()
    await userEvent.click(screen.getByRole('checkbox', { name: 'Add meta to table' }))

    await userEvent.click(screen.getByRole('button', { name: 'Load' }))
    await waitFor(() => expect(FakeXHR.last).not.toBeNull())
    expect(sentPlan().addColumns).toEqual([
      { file: 'city', name: 'city_name', type: 'string' },
      { file: 'meta', name: 'meta', type: tagsType },
    ])
    // Added columns are not in the mapping: it lists only existing table columns.
    expect(sentPlan().mapping.map((m: { table: string }) => m.table)).toEqual(['order_id', 'amount', 'town'])
    const result = await screen.findByRole('region', { name: 'Data loaded' })
    expect(result).toHaveTextContent(/Added columns city_name, meta to the table/)
    expect(invalidate).toHaveBeenCalledWith({ queryKey: ['cluster', 'local', 'warehouse', 'wh', 'namespace', 'sales', 'table', 'orders'] })
  })

  it('does not offer a file column the mapping already reads', async () => {
    auth.me = me({ enabled: true, maxBytes: 1 << 20, formats: ['csv'], features: ['addColumns'] })
    fetchMock.mockImplementation(async () => json(200, preview2))
    openDialog()
    await pickFile()
    expect(screen.getByRole('checkbox', { name: 'Add city to table' })).toBeVisible()
    await userEvent.selectOptions(screen.getByLabelText('File column for town'), 'city')
    expect(screen.queryByRole('checkbox', { name: 'Add city to table' })).toBeNull()
    expect(screen.getByRole('checkbox', { name: 'Add meta to table' })).toBeVisible()
  })
})

describe('Phase 2: create from a file', () => {
  const ndjsonFile = () => new File(['{"id":1,"meta":{"k":"a"}}\n{"id":2,"meta":null}\n'], 'events.ndjson', { type: 'application/x-ndjson' })
  const ndjsonPreview = {
    schema: {
      type: 'struct',
      'schema-id': 0,
      fields: [
        { id: 1, name: 'id', type: 'long', required: false },
        { id: 2, name: 'meta', type: { type: 'struct', fields: [{ id: 3, name: 'k', type: 'string', required: false }] }, required: false },
      ],
    },
    columns: ['id', 'meta'],
    rows: [
      ['1', '{"k":"a"}'],
      ['2', null],
      // A server that sent a nested value as JSON rather than as text.
      ['3', { k: 'b' }],
    ],
    rowCount: -1,
    warnings: [],
  }

  it('detects NDJSON, hides the CSV options and creates and loads in one request', async () => {
    auth.me = me({ enabled: true, maxBytes: 1 << 20, formats: ['csv', 'ndjson'], features: ALL_FEATURES })
    const urls: string[] = []
    fetchMock.mockImplementation(async (url, init) => {
      urls.push(String(url))
      if (String(url).endsWith('/load/preview')) {
        expect(JSON.parse((init!.body as FormData).get('options') as string)).toMatchObject({ format: 'ndjson', csv: {} })
        return json(200, ndjsonPreview)
      }
      return json(404, { error: { message: 'unexpected', type: 'NotFound', code: 404 } })
    })
    FakeXHR.respond = (x) => x.finish(200, { snapshotId: 8, rows: 2, dataFiles: 1, bytesRead: 50, bytesWritten: 900, warnings: [], created: true })

    const router = renderAt(`${BASE}/new-table?source=file`, <CreateTablePage />, '/c/:cluster/wh/:wh/ns/:ns/new-table')
    await userEvent.upload(await screen.findByLabelText('File to load'), ndjsonFile())
    expect(screen.getByLabelText('Format')).toHaveValue('ndjson')
    expect(screen.queryByLabelText('Delimiter')).toBeNull()
    await screen.findAllByLabelText('Column name')
    // Nested values come as JSON text.
    const sample = screen.getByRole('table', { name: 'Sample rows of the file' })
    expect(within(sample).getByText('{"k":"a"}')).toBeVisible()
    expect(within(sample).getByText('{"k":"b"}')).toBeVisible()
    expect(screen.getByLabelText('Table name')).toHaveValue('events')

    await userEvent.click(screen.getByRole('button', { name: 'Create and load' }))
    await waitFor(() => expect(router.state.location.pathname).toBe(`${BASE}/t/events`))
    // No separate CreateTable call: one multipart request, create → plan → file.
    expect(urls.filter((u) => u.endsWith('/tables'))).toEqual([])
    const x = FakeXHR.last!
    expect(x.url).toBe('/api/c/local/wh/wh/ns/sales/load/create')
    expect([...x.body!.keys()]).toEqual(['create', 'plan', 'file'])
    expect(JSON.parse(x.body!.get('create') as string)).toMatchObject({ name: 'events', schema: { type: 'struct', fields: [{ name: 'id' }, { name: 'meta' }] } })
    expect(JSON.parse(x.body!.get('plan') as string)).toMatchObject({
      format: 'ndjson',
      csv: {},
      schemaId: 0,
      mapping: [
        { table: 'id', file: 'id' },
        { table: 'meta', file: 'meta' },
      ],
    })
  })

  it('creates nothing when the one-commit load fails', async () => {
    auth.me = me({ enabled: true, maxBytes: 1 << 20, formats: ['ndjson'], features: ['createAndLoad'] })
    fetchMock.mockImplementation(async () => json(200, ndjsonPreview))
    FakeXHR.respond = (x) =>
      x.finish(422, { error: { message: '1 row error(s)', type: 'LoadRejected', code: 422, details: { errors: [{ line: 2, row: 2, column: 'id', message: 'not a long: "x"' }] } } })
    const router = renderAt(`${BASE}/new-table?source=file`, <CreateTablePage />, '/c/:cluster/wh/:wh/ns/:ns/new-table')
    await userEvent.upload(await screen.findByLabelText('File to load'), ndjsonFile())
    await screen.findAllByLabelText('Column name')
    await userEvent.click(screen.getByRole('button', { name: 'Create and load' }))

    expect(await screen.findByText(/Nothing was created/)).toBeVisible()
    expect(within(screen.getByRole('table', { name: 'Rejected rows' })).getByText('not a long: "x"')).toBeVisible()
    expect(screen.queryByText(/was created, but/)).toBeNull()
    expect(screen.queryByRole('button', { name: 'Load again…' })).toBeNull()
    expect(screen.queryByRole('link', { name: 'Open table' })).toBeNull()
    // The form is editable again, to fix and retry.
    expect(screen.getByRole('button', { name: 'Create and load' })).toBeEnabled()
    expect(screen.getByLabelText('Table name')).toBeEnabled()
    expect(router.state.location.pathname).toBe(`${BASE}/new-table`)
  })

  it('skips bad rows when creating (two steps without createAndLoad) and shows them before opening the table', async () => {
    auth.me = me({ enabled: true, maxBytes: 1 << 20, formats: ['csv'], features: ['skipBadRows'] })
    fetchMock.mockImplementation(async (url) => {
      if (String(url).endsWith('/load/preview')) return json(200, { ...inferred, schema: { ...inferred.schema, fields: inferred.schema.fields.map((f) => (f.name === 'Order ID' ? { ...f, name: 'order_id' } : f)) }, columns: ['order_id', 'amount', 'city'] })
      return json(200, { metadata: { 'current-schema-id': 0 } })
    })
    FakeXHR.respond = (x) => x.finish(200, { snapshotId: 6, rows: 1, dataFiles: 1, bytesRead: 40, bytesWritten: 900, warnings: [], skippedRows: 1, skipped: [{ line: 3, row: 2, column: 'amount', message: 'not a decimal' }] })
    const router = renderAt(`${BASE}/new-table?source=file`, <CreateTablePage />, '/c/:cluster/wh/:wh/ns/:ns/new-table')
    await userEvent.upload(await screen.findByLabelText('File to load'), csvFile())
    await screen.findAllByLabelText('Column name')
    await userEvent.click(screen.getByRole('checkbox', { name: 'Skip rows with bad values' }))
    await userEvent.click(screen.getByRole('button', { name: 'Create and load' }))

    const result = await screen.findByRole('region', { name: 'Table orders_2026 created and loaded' })
    expect(FakeXHR.last!.url).toBe('/api/c/local/wh/wh/ns/sales/t/orders_2026/data')
    expect(JSON.parse(FakeXHR.last!.body!.get('plan') as string)).toMatchObject({ skipBadRows: true, maxSkippedRows: 1000 })
    expect(within(result).getByText(/^1 row skipped/)).toBeVisible()
    expect(within(within(result).getByRole('table', { name: 'Skipped rows' })).getByText('not a decimal')).toBeVisible()
    expect(within(screen.getByRole('region', { name: 'Notifications' })).getByText(/1 row skipped/)).toBeVisible()
    await userEvent.click(within(result).getByRole('button', { name: 'Open table' }))
    await waitFor(() => expect(router.state.location.pathname).toBe(`${BASE}/t/orders_2026`))
  })
})

describe('Phase 3: Excel', () => {
  // A small workbook is sent whole; the server reads it (here: mocked).
  const xlsxFile = () => new File([new Uint8Array([0x50, 0x4b, 3, 4, ...new Array(60).fill(0)])], 'Orders Q1.xlsx', { type: 'application/vnd.openxmlformats-officedocument.spreadsheetml.sheet' })
  const sheetPreview = (sheet: string) => ({
    schema: { type: 'struct', 'schema-id': 0, fields: [{ id: 1, name: sheet === 'Orders' ? 'order_id' : 'title', type: sheet === 'Orders' ? 'long' : 'string', required: false }] },
    columns: [sheet === 'Orders' ? 'order_id' : 'title'],
    rows: [[sheet === 'Orders' ? '7' : 'Q1 summary']],
    rowCount: -1,
    warnings: [],
    sheets: ['Summary', 'Orders'],
    sheet,
  })

  it('detects Excel, shows the sheet choice instead of the CSV options, and loads the chosen sheet', async () => {
    auth.me = me({ enabled: true, maxBytes: 1 << 20, formats: ['csv', 'xlsx'], features: ALL_FEATURES })
    const sent: Record<string, unknown>[] = []
    fetchMock.mockImplementation(async (url, init) => {
      if (String(url).endsWith('/load/preview')) {
        const opts = JSON.parse((init!.body as FormData).get('options') as string) as { xlsx?: { sheet?: string } }
        sent.push(opts)
        return json(200, sheetPreview(opts.xlsx?.sheet ?? 'Summary'))
      }
      return json(404, { error: { message: 'unexpected', type: 'NotFound', code: 404 } })
    })
    FakeXHR.respond = (x) => x.finish(200, { snapshotId: 9, rows: 1, dataFiles: 1, bytesRead: 64, bytesWritten: 900, warnings: [], created: true })

    const router = renderAt(`${BASE}/new-table?source=file`, <CreateTablePage />, '/c/:cluster/wh/:wh/ns/:ns/new-table')
    await userEvent.upload(await screen.findByLabelText('File to load'), xlsxFile())
    expect(screen.getByLabelText('Format')).toHaveValue('xlsx')
    expect(screen.queryByLabelText('Delimiter')).toBeNull()
    expect(await screen.findByText('Q1 summary')).toBeVisible()
    expect(sent[0]).toMatchObject({ format: 'xlsx', csv: {}, xlsx: {}, fileSize: 64 })
    expect(sent[0].ranges).toBeUndefined()
    expect(screen.getByLabelText('Table name')).toHaveValue('orders_q1')

    await userEvent.selectOptions(screen.getByLabelText('Sheet'), 'Orders')
    expect(await screen.findByText('7')).toBeVisible()
    expect(sent[sent.length - 1]).toMatchObject({ format: 'xlsx', xlsx: { sheet: 'Orders' } })
    await userEvent.click(screen.getByLabelText('Load error cells (#N/A, #DIV/0!…) as null'))
    await waitFor(() => expect(sent[sent.length - 1]).toMatchObject({ xlsx: { sheet: 'Orders', errorsAsNull: true } }))
    await waitFor(() => expect(screen.getAllByLabelText('Column name')[0]).toHaveValue('order_id'))

    await userEvent.click(screen.getByRole('button', { name: 'Create and load' }))
    await waitFor(() => expect(router.state.location.pathname).toBe(`${BASE}/t/orders_q1`))
    expect(JSON.parse(FakeXHR.last!.body!.get('plan') as string)).toMatchObject({
      format: 'xlsx',
      csv: {},
      xlsx: { sheet: 'Orders', errorsAsNull: true },
      mapping: [{ table: 'order_id', file: 'order_id' }],
    })
  })

  it('refuses an old .xls workbook with a reason, before anything is sent', async () => {
    auth.me = me({ enabled: true, maxBytes: 1 << 20, formats: ['xlsx'], features: ALL_FEATURES })
    renderAt(`${BASE}/new-table?source=file`, <CreateTablePage />, '/c/:cluster/wh/:wh/ns/:ns/new-table')
    const xls = new File([new Uint8Array([0xd0, 0xcf, 0x11, 0xe0, ...new Array(60).fill(0)])], 'legacy.xls')
    await userEvent.upload(await screen.findByLabelText('File to load'), xls)
    expect(await screen.findByText(/old \.xls workbook/)).toBeVisible()
    expect(fetchMock).not.toHaveBeenCalled()
  })
})

// ---------------------------------------------------------------- Phase 3: variant and geometry

describe('Phase 3: variant and geometry columns', () => {
  const placesFile = () => new File(['id,doc,wkt\n1,"{""a"":1}",POINT (1 2)\n'], 'places.csv', { type: 'text/csv' })
  const placesPreview = {
    schema: {
      type: 'struct',
      'schema-id': 0,
      fields: [
        { id: 1, name: 'id', type: 'long', required: false },
        { id: 2, name: 'doc', type: 'string', required: false },
        { id: 3, name: 'wkt', type: 'string', required: false },
      ],
    },
    columns: ['id', 'doc', 'wkt'],
    rows: [['1', '{"a":1}', 'POINT (1 2)']],
    rowCount: -1,
    warnings: [],
  }
  const appendV3 = {
    ...placesPreview,
    tableSchema: {
      type: 'struct',
      'schema-id': 2,
      fields: [
        { id: 1, name: 'id', type: 'long', required: true },
        { id: 2, name: 'doc', type: 'variant', required: false },
        { id: 3, name: 'shape', type: 'geography(srid:4326, karney)', required: false },
      ],
    },
    schemaId: 2,
    formatVersion: 3,
    mapping: [
      { table: 'id', file: 'id' },
      { table: 'doc', file: 'doc' },
      { table: 'shape', file: '' },
    ],
    problems: [],
  }
  const sentPlan = () => JSON.parse(FakeXHR.last!.body!.get('plan') as string)

  function openDialog() {
    return renderAt(`${BASE}/t/places`, <LoadDataDialog cluster="local" wh="wh" ns={['sales']} table="places" onOpenChange={() => {}} />, '/c/:cluster/wh/:wh/ns/:ns/t/:table')
  }

  it('maps a text column to a geography column with its encoding, and says how values are read', async () => {
    auth.me = me({ enabled: true, maxBytes: 1 << 20, formats: ['csv'], features: ['variant', 'geo'] })
    fetchMock.mockImplementation(async () => json(200, appendV3))
    FakeXHR.respond = (x) => x.finish(200, { snapshotId: 3, rows: 1, dataFiles: 1, bytesRead: 40, bytesWritten: 900, warnings: [] })
    openDialog()
    await userEvent.upload(await screen.findByLabelText('File to load'), placesFile())
    await screen.findByLabelText('File column for shape')
    expect(screen.getByText(/Values are read as JSON/)).toBeVisible()
    // No encoding choice until a file column feeds the geometry column.
    expect(screen.queryByLabelText('Geometry encoding for shape')).toBeNull()
    await userEvent.selectOptions(screen.getByLabelText('File column for shape'), 'wkt')
    expect(screen.getByText(/CRS and edges \(srid:4326, karney\) apply/)).toBeVisible()
    await userEvent.selectOptions(screen.getByLabelText('Geometry encoding for shape'), 'wkt')
    await userEvent.click(screen.getByRole('button', { name: 'Load' }))
    await waitFor(() => expect(FakeXHR.last).not.toBeNull())
    expect(sentPlan().mapping).toEqual([
      { table: 'id', file: 'id' },
      { table: 'doc', file: 'doc' },
      { table: 'shape', file: 'wkt', encoding: 'wkt' },
    ])
  })

  it('blocks a geometry column the server cannot load', async () => {
    auth.me = me({ enabled: true, maxBytes: 1 << 20, formats: ['csv'], features: ['variant'] })
    fetchMock.mockImplementation(async () => json(200, { ...appendV3, mapping: [...appendV3.mapping.slice(0, 2), { table: 'shape', file: 'wkt' }] }))
    openDialog()
    await userEvent.upload(await screen.findByLabelText('File to load'), placesFile())
    expect(await screen.findByText('This server cannot load geography columns')).toBeVisible()
    expect(screen.getByRole('button', { name: 'Load' })).toBeDisabled()
    await userEvent.selectOptions(screen.getByLabelText('File column for shape'), '')
    expect(screen.getByRole('button', { name: 'Load' })).toBeEnabled()
  })

  it('offers shredding only while a variant column is loaded, and sends it when chosen', async () => {
    auth.me = me({ enabled: true, maxBytes: 1 << 20, formats: ['csv'], features: ['variant', 'geo', 'variantShredding'] })
    fetchMock.mockImplementation(async () => json(200, appendV3))
    FakeXHR.respond = (x) =>
      x.finish(200, {
        snapshotId: 3,
        rows: 1,
        dataFiles: 1,
        bytesRead: 40,
        bytesWritten: 900,
        warnings: [],
        variants: [{ column: 'doc', files: 1, totalFiles: 1, shreddedFiles: 1, fields: ['population', 'tags'] }],
      })
    openDialog()
    await userEvent.upload(await screen.findByLabelText('File to load'), placesFile())
    const box = await screen.findByRole('checkbox', { name: 'Shred variant columns (store common fields as typed columns)' })
    expect(box).not.toBeChecked()
    // The variant row points at the option.
    expect(screen.getByText(/Shredding can be turned on under the options below/)).toBeVisible()
    expect(screen.getByText(/so engines can filter on them without decoding every value/)).toBeVisible()
    expect(screen.getByText(/write\.parquet\.shred-variants/)).toBeVisible()
    const risk = screen.getByText(/Not every reader can read shredded files/)
    expect(risk.closest('p')).not.toHaveClass('text-warning')
    // The rule behind "common fields" is one click away.
    expect(screen.getByText('How fields are chosen')).toBeVisible()
    expect(screen.getByText(/at least 10% of those values/)).not.toBeVisible()
    // No variant column fed from the file: no option.
    await userEvent.selectOptions(screen.getByLabelText('File column for doc'), '')
    expect(screen.queryByRole('checkbox', { name: /^Shred variant columns/ })).toBeNull()
    await userEvent.selectOptions(screen.getByLabelText('File column for doc'), 'doc')
    await userEvent.click(screen.getByRole('checkbox', { name: /^Shred variant columns/ }))
    // Once ticked, the risk reads as a warning, and the row no longer
    // points at the option.
    expect(screen.getByText(/Not every reader can read shredded files/).closest('p')).toHaveClass('text-warning')
    expect(screen.queryByText(/Shredding can be turned on/)).toBeNull()
    expect(screen.getByText(/Shredding is on for this load\./)).toBeVisible()
    await userEvent.click(screen.getByRole('button', { name: 'Load' }))
    await waitFor(() => expect(FakeXHR.last).not.toBeNull())
    expect(sentPlan()).toMatchObject({ shredVariants: true })
    // The result says what was shredded.
    const result = await screen.findByRole('region', { name: 'Data loaded' })
    expect(within(result).getByText(/population, tags stored as typed columns\./)).toBeVisible()
    expect(within(screen.getByRole('region', { name: 'Notifications', hidden: true })).getByText(/doc shredded/)).toBeInTheDocument()
  })

  it('says when shredding did nothing', async () => {
    auth.me = me({ enabled: true, maxBytes: 1 << 20, formats: ['csv'], features: ['variant', 'geo', 'variantShredding'] })
    fetchMock.mockImplementation(async () => json(200, appendV3))
    FakeXHR.respond = (x) =>
      x.finish(200, { snapshotId: 3, rows: 2, dataFiles: 1, bytesRead: 40, bytesWritten: 900, warnings: [], variants: [{ column: 'doc', files: 1, totalFiles: 1, shreddedFiles: 0 }] })
    openDialog()
    await userEvent.upload(await screen.findByLabelText('File to load'), placesFile())
    await userEvent.click(await screen.findByRole('checkbox', { name: /^Shred variant columns/ }))
    await userEvent.click(screen.getByRole('button', { name: 'Load' }))
    const result = await screen.findByRole('region', { name: 'Data loaded' })
    expect(within(result).getByText(/not shredded: in each data file checked, its values mix kinds/)).toHaveClass('text-warning')
    expect(within(screen.getByRole('region', { name: 'Notifications', hidden: true })).getByText(/doc not shredded/)).toBeInTheDocument()
  })

  it('leaves out inference warnings about columns read into variant or geometry columns, and says how values are read once', async () => {
    auth.me = me({ enabled: true, maxBytes: 1 << 20, formats: ['csv'], features: ['variant', 'geo'] })
    fetchMock.mockImplementation(async () =>
      json(200, {
        ...appendV3,
        mapping: [...appendV3.mapping.slice(0, 2), { table: 'shape', file: 'wkt' }],
        warnings: [
          { column: 'doc', message: 'column `doc`: values have different JSON types (object, array); typed as string, holding objects and arrays as JSON text', inference: true },
          { column: 'doc.tags', message: 'column `doc.tags`: values have different JSON types (string, number); typed as string', inference: true },
          { column: 'wkt', message: 'column `wkt`: 2 of 3 sampled values are not dates; typed as string', inference: true },
          // Not about the inferred type: it stays, though wkt feeds a geometry column.
          { column: 'wkt', message: 'column `wkt`: 1 sampled cells hold Excel errors (such as #N/A); the load fails on them unless error cells load as null or bad rows are skipped' },
          { column: 'id', message: 'column `id`: integers above 2^53 lose precision', inference: true },
        ],
        problems: [
          { column: 'doc', message: 'column `doc` (from `doc`): text is read as JSON; values that are not valid JSON fail the load', hint: true },
          { column: 'shape', message: 'column `shape` (from `wkt`): text is read as WKT, hexadecimal WKB or GeoJSON; values that do not parse fail the load', hint: true },
        ],
      }),
    )
    openDialog()
    await userEvent.upload(await screen.findByLabelText('File to load'), placesFile())
    const warnings = await screen.findByRole('list', { name: 'Warnings' })
    const items = within(warnings).getAllByRole('listitem')
    expect(items).toHaveLength(2)
    // The column is printed once.
    expect(items[0]).toHaveTextContent(/^wkt: 1 sampled cells hold Excel errors \(such as #N\/A\); the load fails on them/)
    expect(items[1]).toHaveTextContent(/^id: integers above 2\^53 lose precision$/)
    expect(screen.queryByText(/different JSON types/)).toBeNull()
    expect(screen.queryByText(/not dates/)).toBeNull()
    // The row hint says how values are read; the server's note is not repeated.
    expect(screen.getByText(/^Text is read as WKT, hexadecimal WKB or GeoJSON; a value that does not parse fails the load\. Stored as WKB/)).toBeVisible()
    expect(screen.queryByText(/text is read as WKT, hexadecimal WKB or GeoJSON; values that do not parse/)).toBeNull()
    expect(screen.queryByText(/text is read as JSON; values that are not valid JSON/)).toBeNull()
    // Without a file column, the inference warnings come back.
    await userEvent.selectOptions(screen.getByLabelText('File column for doc'), '')
    expect(within(screen.getByRole('list', { name: 'Warnings' })).getAllByRole('listitem')).toHaveLength(4)
  })

  it('leaves shredding out on servers without the feature', async () => {
    auth.me = me({ enabled: true, maxBytes: 1 << 20, formats: ['csv'], features: ['variant', 'geo'] })
    fetchMock.mockImplementation(async () => json(200, appendV3))
    FakeXHR.respond = (x) => x.finish(200, { snapshotId: 3, rows: 1, dataFiles: 1, bytesRead: 40, bytesWritten: 900, warnings: [] })
    openDialog()
    await userEvent.upload(await screen.findByLabelText('File to load'), placesFile())
    await screen.findByLabelText('File column for shape')
    expect(screen.queryByRole('checkbox', { name: /^Shred variant columns/ })).toBeNull()
    await userEvent.click(screen.getByRole('button', { name: 'Load' }))
    await waitFor(() => expect(FakeXHR.last).not.toBeNull())
    expect(sentPlan()).not.toHaveProperty('shredVariants')
  })

  async function createFromFile(features: string[]) {
    auth.me = me({ enabled: true, maxBytes: 1 << 20, formats: ['csv'], features: ['createAndLoad', ...features] })
    fetchMock.mockImplementation(async () => json(200, placesPreview))
    FakeXHR.respond = (x) => x.finish(200, { snapshotId: 8, rows: 1, dataFiles: 1, bytesRead: 50, bytesWritten: 900, warnings: [], created: true })
    const router = renderAt(`${BASE}/new-table?source=file`, <CreateTablePage />, '/c/:cluster/wh/:wh/ns/:ns/new-table')
    await userEvent.upload(await screen.findByLabelText('File to load'), placesFile())
    await screen.findAllByLabelText('Column name')
    await userEvent.selectOptions(screen.getByLabelText('Iceberg format version'), '3')
    return router
  }

  it('creates a v3 table with variant and geometry columns read from text', async () => {
    const router = await createFromFile(['variant', 'geo'])
    await userEvent.selectOptions(screen.getByLabelText('Type of doc'), 'variant')
    await userEvent.selectOptions(screen.getByLabelText('Type of wkt'), 'geometry')
    await userEvent.type(screen.getByLabelText('Type of wkt CRS'), 'srid:3857')
    const group = screen.getByRole('group', { name: 'Variant and geometry columns' })
    expect(within(group).getByText(/read as JSON/)).toBeVisible()
    expect(within(group).getByText(/CRS \(srid:3857\) applies/)).toBeVisible()
    await userEvent.selectOptions(within(group).getByLabelText('Geometry encoding for wkt'), 'wkb')
    await userEvent.click(screen.getByRole('button', { name: 'Create and load' }))
    await waitFor(() => expect(router.state.location.pathname).toBe(`${BASE}/t/places`))
    const create = JSON.parse(FakeXHR.last!.body!.get('create') as string)
    expect(create.properties['format-version']).toBe('3')
    expect(create.schema.fields.map((f: { type: string }) => f.type)).toEqual(['long', 'variant', 'geometry(srid:3857)'])
    expect(sentPlan().mapping).toEqual([
      { table: 'id', file: 'id' },
      { table: 'doc', file: 'doc' },
      { table: 'wkt', file: 'wkt', encoding: 'wkb' },
    ])
  })

  it('offers shredding for the variant columns of a new table', async () => {
    const router = await createFromFile(['variant', 'variantShredding'])
    expect(screen.queryByRole('checkbox', { name: /^Shred variant columns/ })).toBeNull()
    await userEvent.selectOptions(screen.getByLabelText('Type of doc'), 'variant')
    const group = screen.getByRole('group', { name: 'Variant and geometry columns' })
    await userEvent.click(within(group).getByRole('checkbox', { name: /^Shred variant columns/ }))
    FakeXHR.respond = (x) =>
      x.finish(200, {
        snapshotId: 8,
        rows: 1,
        dataFiles: 1,
        bytesRead: 50,
        bytesWritten: 900,
        warnings: [],
        created: true,
        variants: [{ column: 'doc', files: 1, totalFiles: 1, shreddedFiles: 1, fields: ['a'] }],
      })
    await userEvent.click(screen.getByRole('button', { name: 'Create and load' }))
    expect(sentPlan()).toMatchObject({ shredVariants: true })
    // The page stays on the result, which says what was shredded.
    const result = await screen.findByRole('region', { name: 'Table places created and loaded' })
    expect(within(result).getByText(/a stored as typed columns\./)).toBeVisible()
    await userEvent.click(within(result).getByRole('button', { name: 'Open table' }))
    await waitFor(() => expect(router.state.location.pathname).toBe(`${BASE}/t/places`))
  })

  it('offers only the v3 types the server can load', async () => {
    await createFromFile(['geo'])
    const kinds = [...(screen.getByLabelText('Type of doc') as HTMLSelectElement).options].map((o) => o.value)
    expect(kinds).toContain('geometry')
    expect(kinds).toContain('timestamp_ns')
    expect(kinds).not.toContain('variant')
  })
})
