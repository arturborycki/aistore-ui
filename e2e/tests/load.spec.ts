import AxeBuilder from '@axe-core/playwright'
import { readFileSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { expect, test, type Page } from '@playwright/test'
import { login, shot, watchConsole } from './helpers'

// Loading data (docs/DATA_LOADING.md §3, §10): create a table from a CSV
// file, append a second file with a different header, and check that a file
// with a bad value is rejected without changing the table.
//
// Phase 2 (DATA_LOADING §11): NDJSON, create and load in one commit, skip
// bad rows, add a new file column, replace the contents.
//
// Phase 3: existing Parquet files added to a table, and an Excel workbook
// (its second sheet).
//
// Needs load.enabled: true (deploy/dev/config.local.yaml).

const MARKETING = '/c/local/wh/analytics/ns/marketing'
const TABLE = 'e2e_load_orders'
// Set while the table may exist, so the afterAll fallback only drops what is left.
let tableLeft = false
const fixture = (name: string) => fileURLToPath(new URL(`../fixtures/${name}`, import.meta.url))

async function toast(page: Page, text: string | RegExp) {
  await expect(page.locator('[role=status], [role=alert]').filter({ hasText: text }).first()).toBeVisible()
}

async function dropTable(page: Page, table = TABLE, signedIn = false) {
  if (!signedIn) await login(page, 'alice', 'alice-password')
  await page.goto(`${MARKETING}/t/${table}`)
  const actions = page.getByRole('button', { name: 'Table actions' })
  const exists = await actions.waitFor({ state: 'visible', timeout: 10_000 }).then(() => true, () => false)
  if (!exists) return
  await actions.click()
  await page.getByRole('menuitem', { name: /Drop table/ }).click()
  await page.getByLabel(/Type/).fill(table)
  await page.getByRole('button', { name: 'Drop table' }).click()
  await expect(page.getByText('Table dropped')).toBeVisible()
}

async function recordCount(page: Page, table = TABLE) {
  await page.goto(`${MARKETING}/t/${table}`)
  // The "Records" stat card (from the snapshot summary) comes before the overview's key/value list.
  return page.getByText('Records', { exact: true }).first().locator('xpath=..').locator('.tabular')
}

test.describe.configure({ mode: 'serial' })

test.describe('load data', () => {
  test('create a table from a CSV file', async ({ page }) => {
    const check = watchConsole(page)
    await login(page, 'alice', 'alice-password')
    await page.goto(MARKETING)
    await page.getByRole('link', { name: 'New table' }).click()
    await page.getByRole('radio', { name: 'From a file' }).click()
    await page.getByLabel('File to load').setInputFiles(fixture('orders.csv'))

    // The schema is inferred from the sample; the name follows the file.
    await expect(page.getByLabel('Table name')).toHaveValue('orders')
    await expect(page.getByLabel('Column name')).toHaveCount(4)
    await expect(page.getByRole('table', { name: 'Sample rows of the file' }).getByText('Bergen')).toBeVisible()
    await expect(page.getByLabel('Type of order_id')).toHaveValue('long')
    await expect(page.getByLabel('Type of ordered_at')).toHaveValue('timestamptz')

    await page.getByLabel('Table name').fill(TABLE)
    tableLeft = true
    await shot(page, '40-create-from-file')
    await page.getByRole('button', { name: 'Create and load' }).click()

    await expect(page).toHaveURL(new RegExp(`/t/${TABLE}\\?tab=preview$`))
    await toast(page, /3 rows · 1 data file · snapshot \d+/)
    await expect(page.getByRole('tab', { name: /^Preview/ })).toHaveAttribute('aria-selected', 'true')
    // The test server's Preview does not read data files back; the snapshot summary counts the rows.
    await expect(await recordCount(page)).toHaveText('3')
    check()
  })

  test('append a file with different column names', async ({ page }) => {
    const check = watchConsole(page)
    await login(page, 'alice', 'alice-password')
    await page.goto(`${MARKETING}/t/${TABLE}`)
    await page.getByRole('button', { name: 'Table actions' }).click()
    await page.getByRole('menuitem', { name: 'Load data…' }).click()
    const dialog = page.getByRole('dialog', { name: 'Load data' })
    await dialog.getByLabel('File to load').setInputFiles(fixture('orders-more.csv'))

    // ORDER_ID matches order_id case-insensitively; channel is not in the table.
    await expect(dialog.getByLabel('File column for order_id')).toHaveValue('ORDER_ID')
    await expect(dialog.getByText(/Ignored file columns/)).toContainText('channel')
    await shot(page, '41-append-mapping')
    await dialog.getByRole('button', { name: 'Load', exact: true }).click()
    await toast(page, /2 rows/)
    await expect(dialog).toBeHidden()
    await expect(await recordCount(page)).toHaveText('5')
    check()
  })

  test('a file with a bad value is rejected and the table is unchanged', async ({ page }) => {
    const check = watchConsole(page)
    await login(page, 'alice', 'alice-password')
    await page.goto(`${MARKETING}/t/${TABLE}`)
    await page.getByRole('button', { name: 'Table actions' }).click()
    await page.getByRole('menuitem', { name: 'Load data…' }).click()
    const dialog = page.getByRole('dialog', { name: 'Load data' })
    await dialog.getByLabel('File to load').setInputFiles(fixture('orders-bad.csv'))
    await expect(dialog.getByLabel('File column for amount')).toHaveValue('amount')
    await dialog.getByRole('button', { name: 'Load', exact: true }).click()

    const rejected = dialog.getByRole('table', { name: 'Rejected rows' })
    await expect(rejected).toBeVisible()
    await expect(rejected.getByRole('cell', { name: '3', exact: true }).first()).toBeVisible() // line 3 of the file
    await expect(rejected.getByRole('cell', { name: 'amount' })).toBeVisible()
    await shot(page, '42-load-rejected')
    await dialog.getByRole('button', { name: 'Close' }).last().click() // the footer button, not the × in the header
    await expect(await recordCount(page)).toHaveText('5')
    check()
  })

  test('clean up', async ({ page }) => {
    await dropTable(page)
    tableLeft = false
  })

  // Drop the table even when a test above failed (Playwright may only run
  // this when the worker stops), so later specs see the namespace as seeded.
  test.afterAll(async ({ browser }) => {
    if (!tableLeft) return
    const page = await browser.newPage()
    try {
      await dropTable(page)
    } finally {
      await page.close()
    }
  })
})

// ---------------------------------------------------------------- Phase 2
//
// Needs the dev server's features.load to list "ndjson" and the Phase 2
// features (deploy/dev/config.local.yaml turns loading on).

const EVENTS = 'e2e_load_events'
const ORDERS2 = 'e2e_load2_orders'
let phase2Left: string[] = []

async function openLoadDialog(page: Page, table: string) {
  await page.goto(`${MARKETING}/t/${table}`)
  await page.getByRole('button', { name: 'Table actions' }).click()
  await page.getByRole('menuitem', { name: 'Load data…' }).click()
  return page.getByRole('dialog', { name: 'Load data' })
}

test.describe('load data, Phase 2', () => {
  test('create a table from an NDJSON file in one commit', async ({ page }) => {
    const check = watchConsole(page)
    await login(page, 'alice', 'alice-password')
    await page.goto(`${MARKETING}/new-table?source=file`)
    await page.getByLabel('File to load').setInputFiles(fixture('events.ndjson'))

    // .ndjson is detected; CSV options are not shown; nested values are JSON text.
    await expect(page.getByLabel('Format', { exact: true })).toHaveValue('ndjson')
    await expect(page.getByLabel('Delimiter')).toHaveCount(0)
    await expect(page.getByLabel('Column name')).toHaveCount(7) // 5 top-level + user.id, user.country
    await expect(page.getByLabel('Type of event_id', { exact: true })).toHaveValue('long')
    await expect(page.getByLabel('Type of user', { exact: true })).toHaveValue('struct')
    await expect(page.getByLabel('Type of tags', { exact: true })).toHaveValue('list')
    await expect(page.getByRole('table', { name: 'Sample rows of the file' }).getByText(/"country":\s*"NO"/).first()).toBeVisible()

    await page.getByLabel('Table name').fill(EVENTS)
    phase2Left.push(EVENTS)
    await shot(page, '43-create-from-ndjson')
    await page.getByRole('button', { name: 'Create and load' }).click()
    await expect(page).toHaveURL(new RegExp(`/t/${EVENTS}\\?tab=preview$`))
    await toast(page, /3 rows · 1 data file · snapshot \d+/)
    // One commit: the table's first snapshot already holds the rows.
    await expect(await recordCount(page, EVENTS)).toHaveText('3')
    check()
  })

  test('skip rows with bad values and list them', async ({ page }) => {
    const check = watchConsole(page)
    await login(page, 'alice', 'alice-password')
    // A table to append to (3 rows).
    await page.goto(`${MARKETING}/new-table?source=file`)
    await page.getByLabel('File to load').setInputFiles(fixture('orders.csv'))
    await expect(page.getByLabel('Column name')).toHaveCount(4)
    await page.getByLabel('Table name').fill(ORDERS2)
    phase2Left.push(ORDERS2)
    await page.getByRole('button', { name: 'Create and load' }).click()
    await expect(page).toHaveURL(new RegExp(`/t/${ORDERS2}\\?tab=preview$`))

    // Lines 3 (amount) and 5 (ordered_at) are bad: skipped, the other two load.
    const dialog = await openLoadDialog(page, ORDERS2)
    await dialog.getByLabel('File to load').setInputFiles(fixture('orders-some-bad.csv'))
    await expect(dialog.getByLabel('File column for amount')).toHaveValue('amount')
    await dialog.getByRole('checkbox', { name: 'Skip rows with bad values' }).click()
    await expect(dialog.getByLabel('Most rows to skip')).toHaveValue('1000')
    await dialog.getByRole('button', { name: 'Load', exact: true }).click()

    const result = dialog.getByRole('region', { name: 'Data loaded' })
    await expect(result.getByText(/^2 rows skipped/)).toBeVisible()
    const skipped = result.getByRole('table', { name: 'Skipped rows' })
    await expect(skipped.getByRole('cell', { name: 'amount' })).toBeVisible()
    await expect(skipped.getByRole('cell', { name: 'ordered_at' })).toBeVisible()
    await toast(page, /2 rows skipped/)
    await shot(page, '44-load-skipped-rows')
    await dialog.getByRole('button', { name: 'Done' }).click()
    await expect(await recordCount(page, ORDERS2)).toHaveText('5')
    check()
  })

  test('add a new file column to the table in the same commit', async ({ page }) => {
    const check = watchConsole(page)
    await login(page, 'alice', 'alice-password')
    const dialog = await openLoadDialog(page, ORDERS2)
    await dialog.getByLabel('File to load').setInputFiles(fixture('orders-channel.csv'))

    const add = dialog.getByRole('checkbox', { name: 'Add channel to table' })
    await expect(add).toBeVisible()
    await expect(dialog.getByLabel('Type of new column channel')).toHaveValue('string')
    await add.click()
    // A name the table already has is refused.
    await dialog.getByLabel('Name of new column channel').fill('City')
    await expect(dialog.getByText('The table already has a column named City')).toBeVisible()
    await expect(dialog.getByRole('button', { name: 'Load', exact: true })).toBeDisabled()
    await dialog.getByLabel('Name of new column channel').fill('channel')
    await shot(page, '45-load-add-column')
    await dialog.getByRole('button', { name: 'Load', exact: true }).click()

    await expect(dialog.getByRole('region', { name: 'Data loaded' })).toContainText('Added column channel to the table')
    await dialog.getByRole('button', { name: 'Done' }).click()
    await page.goto(`${MARKETING}/t/${ORDERS2}?tab=schema`)
    await expect(page.getByRole('treegrid', { name: 'Schema' }).getByText('channel', { exact: true })).toBeVisible()
    await expect(await recordCount(page, ORDERS2)).toHaveText('7')
    check()
  })

  test('replace the contents after typing the table name', async ({ page }) => {
    const check = watchConsole(page)
    await login(page, 'alice', 'alice-password')
    const dialog = await openLoadDialog(page, ORDERS2)
    await dialog.getByLabel('File to load').setInputFiles(fixture('orders-replace.csv'))
    await expect(dialog.getByLabel('File column for amount')).toHaveValue('amount')

    await dialog.getByRole('radio', { name: /Replace all rows/ }).check()
    await expect(dialog.getByText(/Older snapshots keep the removed rows/)).toBeVisible()
    const replace = dialog.getByRole('button', { name: 'Replace contents' })
    await expect(replace).toBeDisabled()
    await dialog.getByLabel(`Type ${ORDERS2} to confirm`).fill(ORDERS2)
    await expect(replace).toBeEnabled()
    await shot(page, '46-load-replace')
    await replace.click()

    const result = dialog.getByRole('region', { name: 'Table contents replaced' })
    await expect(result).toContainText(/removed 7 rows .* and added 2 rows/)
    await dialog.getByRole('button', { name: 'Done' }).click()
    await expect(await recordCount(page, ORDERS2)).toHaveText('2')
    check()
  })

  test('clean up', async ({ page }) => {
    await login(page, 'alice', 'alice-password')
    for (const t of phase2Left) await dropTable(page, t, true)
    phase2Left = []
  })

  test.afterAll(async ({ browser }) => {
    if (!phase2Left.length) return
    const page = await browser.newPage()
    try {
      await login(page, 'alice', 'alice-password')
      for (const t of phase2Left) await dropTable(page, t, true)
    } finally {
      await page.close()
    }
  })
})

// ---------------------------------------------------------------- Phase 3
//
// Add existing Parquet files (DATA_LOADING §3.3, feature "importParquet"):
// the files are put into a bucket of the test server through its control
// API, then checked and copied into a table created from orders.csv.

const CONTROL = process.env.E2E_TESTSERVER_CONTROL ?? 'http://127.0.0.1:9001'
const IMPORTED = 'e2e_import_orders'
let importLeft = false

async function axe(page: Page, name: string) {
  const r = await new AxeBuilder({ page }).withTags(['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa']).analyze()
  expect(r.violations.map((v) => `${name}: ${v.id} (${v.nodes.length})`)).toEqual([])
}

test.describe('add Parquet files, Phase 3', () => {
  test('check and add existing Parquet files', async ({ page, request }) => {
    const check = watchConsole(page)
    for (const name of ['orders-november.parquet', 'orders-millis.parquet']) {
      const put = await request.put(`${CONTROL}/objects/e2e-landing/orders/2026-11/${name}`, { data: readFileSync(fixture(name)) })
      expect(put.status()).toBe(204)
    }
    await login(page, 'alice', 'alice-password')
    await page.goto(`${MARKETING}/new-table?source=file`)
    await page.getByLabel('File to load').setInputFiles(fixture('orders.csv'))
    await expect(page.getByLabel('Column name')).toHaveCount(4)
    await page.getByLabel('Table name').fill(IMPORTED)
    importLeft = true
    await page.getByRole('button', { name: 'Create and load' }).click()
    await expect(page).toHaveURL(new RegExp(`/t/${IMPORTED}\\?tab=preview$`))

    await page.getByRole('button', { name: 'Table actions' }).click()
    await page.getByRole('menuitem', { name: 'Add Parquet files…' }).click()
    const dialog = page.getByRole('dialog', { name: 'Add Parquet files' })
    await dialog.getByLabel('Bucket and folder').fill('s3://e2e-landing/orders/')
    await dialog.getByRole('button', { name: 'Open' }).click()
    await dialog.getByRole('button', { name: '2026-11/' }).click()
    await dialog.getByRole('checkbox', { name: 'Select all files shown' }).click()
    await expect(dialog.getByText(/^2 files selected/)).toBeVisible()
    await axe(page, 'import/browse')
    await dialog.getByRole('button', { name: 'Check files' }).click()

    // The millisecond timestamps cannot be read as timestamptz without a rewrite.
    await expect(dialog.getByText(/1 of 2 files can be added/)).toBeVisible()
    await expect(dialog.getByRole('list', { name: /Problems of .*orders-millis\.parquet/ })).toContainText('TIMESTAMP(MILLIS, UTC)')
    await expect(dialog.getByText(/sets the table property/)).toBeVisible()
    await axe(page, 'import/check')
    await shot(page, '47-import-parquet-check')
    await dialog.getByRole('button', { name: /Leave out the file that cannot be added/ }).click()
    await dialog.getByRole('button', { name: 'Add 1 file' }).click()

    const result = dialog.getByRole('region', { name: 'Parquet files added' })
    await expect(result).toContainText(/1 file · 4 rows · snapshot \d+/)
    await expect(result).toContainText('schema.name-mapping.default')
    await toast(page, /1 file · 4 rows/)
    await dialog.getByRole('button', { name: 'Done' }).click()
    await expect(await recordCount(page, IMPORTED)).toHaveText('7')
    check()
  })

  test('clean up', async ({ page }) => {
    await dropTable(page, IMPORTED)
    importLeft = false
  })

  test.afterAll(async ({ browser }) => {
    if (!importLeft) return
    const page = await browser.newPage()
    try {
      await dropTable(page, IMPORTED)
    } finally {
      await page.close()
    }
  })
})

const XLSX_TABLE = 'e2e_load_xlsx'

test.describe('load data, Phase 3', () => {
  let left = false

  test('create a table from the second sheet of an Excel workbook', async ({ page }) => {
    const check = watchConsole(page)
    await login(page, 'alice', 'alice-password')
    await page.goto(`${MARKETING}/new-table?source=file`)
    await page.getByLabel('File to load').setInputFiles(fixture('orders.xlsx'))

    // .xlsx is detected; Excel options instead of CSV options; the first sheet is a note.
    await expect(page.getByLabel('Format', { exact: true })).toHaveValue('xlsx')
    await expect(page.getByLabel('Delimiter')).toHaveCount(0)
    const sheet = page.getByLabel('Sheet', { exact: true })
    await expect(sheet).toHaveValue('Notes')
    await sheet.selectOption('Orders')

    await expect(page.getByLabel('Column name')).toHaveCount(5)
    await expect(page.getByLabel('Type of order_id', { exact: true })).toHaveValue('long')
    await expect(page.getByLabel('Type of ordered_at', { exact: true })).toHaveValue('timestamp')
    await expect(page.getByLabel('Type of shipped', { exact: true })).toHaveValue('boolean')
    await expect(page.getByRole('table', { name: 'Sample rows of the file' }).getByText('Tromsø')).toBeVisible()
    await expect(page.getByText(/sampled cells hold Excel errors \(such as #N\/A\)/)).toBeVisible()
    await page.getByRole('checkbox', { name: /Load error cells/ }).click()
    await expect(page.getByText(/they load as null/)).toBeVisible()

    await page.getByLabel('Table name').fill(XLSX_TABLE)
    left = true
    await shot(page, '47-create-from-xlsx')
    await page.getByRole('button', { name: 'Create and load' }).click()
    await expect(page).toHaveURL(new RegExp(`/t/${XLSX_TABLE}\\?tab=preview$`))
    await toast(page, /3 rows · 1 data file · snapshot \d+/)
    await expect(await recordCount(page, XLSX_TABLE)).toHaveText('3')
    check()
  })

  test('clean up', async ({ page }) => {
    await dropTable(page, XLSX_TABLE)
    left = false
  })

  test.afterAll(async ({ browser }) => {
    if (!left) return
    const page = await browser.newPage()
    try {
      await dropTable(page, XLSX_TABLE)
    } finally {
      await page.close()
    }
  })
})

// Variant and geometry columns (features "variant" and "geo"): a v3 table
// created from a CSV file whose JSON and WKT columns the user retypes, then
// an NDJSON append with GeoJSON objects, and a file with bad JSON and WKT.

const PLACES = 'e2e_load_places'

test.describe('load data, Phase 3: variant and geometry', () => {
  let left = false

  test('create a v3 table with variant and geometry columns from a CSV file', async ({ page }) => {
    const check = watchConsole(page)
    await login(page, 'alice', 'alice-password')
    await page.goto(`${MARKETING}/new-table?source=file`)
    await page.getByLabel('File to load').setInputFiles(fixture('places.csv'))
    await expect(page.getByLabel('Column name')).toHaveCount(4)
    // Inference never picks these types: the JSON and WKT columns are text.
    await expect(page.getByLabel('Type of attributes', { exact: true })).toHaveValue('string')
    await expect(page.getByLabel('Type of location', { exact: true })).toHaveValue('string')

    await page.getByLabel('Iceberg format version').selectOption('3')
    await page.getByLabel('Type of attributes', { exact: true }).selectOption('variant')
    await page.getByLabel('Type of location', { exact: true }).selectOption('geometry')
    await page.getByLabel('Type of location CRS').fill('srid:4326')
    const v3 = page.getByRole('group', { name: 'Variant and geometry columns' })
    await expect(v3.getByText(/read as JSON/)).toBeVisible()
    await expect(v3.getByText(/CRS \(srid:4326\) applies/)).toBeVisible()
    await v3.getByLabel('Geometry encoding for location').selectOption('wkt')

    await page.getByLabel('Table name').fill(PLACES)
    left = true
    await shot(page, '48-create-variant-geometry')
    await page.getByRole('button', { name: 'Create and load' }).click()
    await expect(page).toHaveURL(new RegExp(`/t/${PLACES}\\?tab=preview$`))
    await toast(page, /3 rows · 1 data file · snapshot \d+/)
    // AIStor's preview stops the AIStor server on geometry columns: the UI server reads the rows itself.
    await expect(page.getByRole('status').filter({ hasText: /Read by this UI.s server, not by AIStor: AIStor.s preview cannot read geometry columns \(column "location"\)\. Geometry and geography are shown as WKT/ })).toBeVisible({ timeout: 60_000 })
    await expect(page.getByRole('cell', { name: 'POINT (10.75 59.91)', exact: true })).toBeVisible()
    await expect(page.getByRole('cell', { name: 'LINESTRING (5 61, 7.5 61.2)', exact: true })).toBeVisible()
    await expect(page.getByRole('button', { name: '{"population":709000,"tags":["capital","port"]}' })).toBeVisible()
    await expect(await recordCount(page, PLACES)).toHaveText('3')

    await page.goto(`${MARKETING}/t/${PLACES}?tab=schema`)
    const schema = page.getByRole('treegrid', { name: 'Schema' })
    await expect(schema.getByText('variant', { exact: true })).toBeVisible()
    await expect(schema.getByText('geometry(srid:4326)')).toBeVisible()
    check()
  })

  test('append NDJSON with GeoJSON geometries and nested values', async ({ page }) => {
    const check = watchConsole(page)
    await login(page, 'alice', 'alice-password')
    const dialog = await openLoadDialog(page, PLACES)
    await dialog.getByLabel('File to load').setInputFiles(fixture('places-more.ndjson'))
    await expect(dialog.getByLabel('File column for location')).toHaveValue('location')
    await expect(dialog.getByText('Each JSON value is stored as a variant value.')).toBeVisible()
    // Detect reads GeoJSON objects (and WKT or hex WKB strings).
    await expect(dialog.getByLabel('Geometry encoding for location')).toHaveValue('')
    await shot(page, '49-append-geojson')
    await dialog.getByRole('button', { name: 'Load', exact: true }).click()
    await toast(page, /2 rows/)
    await expect(dialog).toBeHidden()
    await expect(await recordCount(page, PLACES)).toHaveText('5')
    check()
  })

  test('bad JSON and WKT are rejected with line and column', async ({ page }) => {
    const check = watchConsole(page)
    await login(page, 'alice', 'alice-password')
    const dialog = await openLoadDialog(page, PLACES)
    await dialog.getByLabel('File to load').setInputFiles(fixture('places-bad.csv'))
    await expect(dialog.getByLabel('File column for location')).toHaveValue('location')
    await dialog.getByRole('button', { name: 'Load', exact: true }).click()
    const rejected = dialog.getByRole('table', { name: 'Rejected rows' })
    await expect(rejected.getByRole('cell', { name: 'attributes' })).toBeVisible()
    await expect(rejected.getByRole('cell', { name: 'location' })).toBeVisible()
    await expect(rejected.getByText(/is not valid JSON/)).toBeVisible()
    await expect(rejected.getByText(/is not valid WKT/)).toBeVisible()
    await dialog.getByRole('button', { name: 'Close' }).last().click()
    await expect(await recordCount(page, PLACES)).toHaveText('5')
    check()
  })

  test('clean up', async ({ page }) => {
    await dropTable(page, PLACES)
    left = false
  })

  test.afterAll(async ({ browser }) => {
    if (!left) return
    const page = await browser.newPage()
    try {
      await dropTable(page, PLACES)
    } finally {
      await page.close()
    }
  })
})
