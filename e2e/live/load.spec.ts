/**
 * Data loading against a real AIStor, driven through the UI (docs/DATA_LOADING.md).
 * Only touches tables named `uitest_<run>_load`, `_places` and `_xlsx` in LIVE_NS (default
 * edw1.scratch). The UI must run with load.enabled: true.
 *
 * Signs in with LIVE_LOAD_ACCESS_KEY / LIVE_LOAD_SECRET_KEY when set (a user
 * with only the load policy of DATA_LOADING.md §8, which cannot drop tables),
 * else with LIVE_ACCESS_KEY / LIVE_SECRET_KEY. Drop the table afterwards with
 * live/cleanup.sh as a user who may (`make e2e-live-load` does both).
 */
import { fileURLToPath } from 'node:url'
import { expect, test, type Page } from '@playwright/test'

const C = process.env.LIVE_CLUSTER ?? 'lab'
const WH = process.env.LIVE_WAREHOUSE ?? 'edw1'
const NS = process.env.LIVE_NS ?? 'scratch'
const RUN = process.env.LIVE_RUN ?? String(Math.floor(Date.now() / 1000))
const TABLE = `uitest_${RUN}_load`
const NSURL = `/c/${C}/wh/${WH}/ns/${NS}`
const KEY = process.env.LIVE_LOAD_ACCESS_KEY ?? process.env.LIVE_ACCESS_KEY!
const SECRET = process.env.LIVE_LOAD_SECRET_KEY ?? process.env.LIVE_SECRET_KEY!
const SHOTS = process.env.E2E_SCREENSHOTS
const fixture = (name: string) => fileURLToPath(new URL(`../fixtures/${name}`, import.meta.url))

if (!TABLE.startsWith('uitest_')) throw new Error('only uitest_* tables')

test.describe.configure({ mode: 'serial' })
test.setTimeout(180_000)

async function login(page: Page) {
  await page.goto('/login')
  const tab = page.getByRole('tab', { name: 'Access key' })
  if (await tab.count()) await tab.click()
  await page.getByLabel('Access key').fill(KEY)
  await page.getByLabel('Secret key').fill(SECRET)
  await page.getByRole('button', { name: 'Sign in' }).click()
  await expect(page.getByRole('heading', { name: /Welcome/ })).toBeVisible({ timeout: 30_000 })
}

async function toast(page: Page, text: string | RegExp) {
  await expect(page.locator('[role=status], [role=alert]').filter({ hasText: text }).first()).toBeVisible({ timeout: 60_000 })
}

async function shot(page: Page, name: string) {
  if (SHOTS) await page.screenshot({ path: `${SHOTS}/live-${name}.png`, fullPage: true })
}

async function recordCount(page: Page, table = TABLE) {
  await page.goto(`${NSURL}/t/${table}`)
  return page.getByText('Records', { exact: true }).first().locator('xpath=..').locator('.tabular')
}

test('create a v3 table partitioned by month from a CSV file', async ({ page }) => {
  await login(page)
  await page.goto(NSURL)
  await page.getByRole('link', { name: 'New table' }).click()
  await page.getByRole('radio', { name: 'From a file' }).click()
  await page.getByLabel('File to load').setInputFiles(fixture('orders.csv'))
  await expect(page.getByLabel('Type of ordered_at')).toHaveValue('timestamptz')
  await page.getByLabel('Table name').fill(TABLE)
  await page.getByLabel('Iceberg format version').selectOption('3')
  await page.getByRole('button', { name: 'Add partition field' }).click()
  await page.getByLabel('Source column').selectOption({ label: 'ordered_at (timestamptz)' })
  await page.getByLabel('Transform').selectOption('month')
  await shot(page, 'load-create')
  await page.getByRole('button', { name: 'Create and load' }).click()

  await expect(page).toHaveURL(new RegExp(`/t/${TABLE}\\?tab=preview$`), { timeout: 60_000 })
  await toast(page, /3 rows · \d+ data files? · snapshot \d+/)
  // Real AIStor reads the data files back.
  await expect(page.getByText('Oslo').first()).toBeVisible({ timeout: 30_000 })
  await shot(page, 'load-created')
  await expect(await recordCount(page)).toHaveText('3')
  await page.getByRole('tab', { name: /^Partitioning/ }).click()
  await expect(page.getByText('month(ordered_at)')).toBeVisible()
})

test('append a file whose header differs (case, extra column)', async ({ page }) => {
  await login(page)
  await page.goto(`${NSURL}/t/${TABLE}`)
  await page.getByRole('button', { name: 'Table actions' }).click()
  await page.getByRole('menuitem', { name: 'Load data…' }).click()
  const dialog = page.getByRole('dialog', { name: 'Load data' })
  await dialog.getByLabel('File to load').setInputFiles(fixture('orders-more.csv'))
  await expect(dialog.getByLabel('File column for order_id')).toHaveValue('ORDER_ID')
  await expect(dialog.getByText(/Ignored file columns/)).toContainText('channel')
  await dialog.getByRole('button', { name: 'Load', exact: true }).click()
  await toast(page, /2 rows/)
  await expect(await recordCount(page)).toHaveText('5')
  await page.getByRole('tab', { name: /^Preview/ }).click()
  await expect(page.getByText('Trondheim').first()).toBeVisible({ timeout: 30_000 })
})

test('a file with a bad value is rejected with its line and column; the table is unchanged', async ({ page }) => {
  await login(page)
  await page.goto(`${NSURL}/t/${TABLE}`)
  await page.getByRole('button', { name: 'Table actions' }).click()
  await page.getByRole('menuitem', { name: 'Load data…' }).click()
  const dialog = page.getByRole('dialog', { name: 'Load data' })
  await dialog.getByLabel('File to load').setInputFiles(fixture('orders-bad.csv'))
  await dialog.getByRole('button', { name: 'Load', exact: true }).click()
  const rejected = dialog.getByRole('table', { name: 'Rejected rows' })
  await expect(rejected).toBeVisible({ timeout: 60_000 })
  await expect(rejected.getByRole('cell', { name: '3', exact: true }).first()).toBeVisible()
  await expect(rejected.getByRole('cell', { name: 'amount' })).toBeVisible()
  await shot(page, 'load-rejected')
  await dialog.getByRole('button', { name: 'Close' }).last().click()
  await expect(await recordCount(page)).toHaveText('5')
})

const PLACES = `uitest_${RUN}_places`
const XLSX = `uitest_${RUN}_xlsx`

test('create a v3 table with variant and geometry columns from a CSV file', async ({ page }) => {
  await login(page)
  await page.goto(`${NSURL}/new-table?source=file`)
  await page.getByLabel('File to load').setInputFiles(fixture('places.csv'))
  await expect(page.getByLabel('Column name')).toHaveCount(4)
  await page.getByLabel('Iceberg format version').selectOption('3')
  await page.getByLabel('Type of attributes', { exact: true }).selectOption('variant')
  await page.getByLabel('Type of location', { exact: true }).selectOption('geometry')
  await page.getByLabel('Type of location CRS').fill('srid:4326')
  await page.getByRole('group', { name: 'Variant and geometry columns' }).getByLabel('Geometry encoding for location').selectOption('wkt')
  await page.getByLabel('Table name').fill(PLACES)
  await shot(page, 'load-create-geo')
  await page.getByRole('button', { name: 'Create and load' }).click()

  await expect(page).toHaveURL(new RegExp(`/t/${PLACES}\\?tab=preview$`), { timeout: 60_000 })
  await toast(page, /3 rows · 1 data file · snapshot \d+/)
  // AIStor's preview stops the AIStor server on geometry columns: the UI server reads the rows itself.
  await expect(page.getByRole('status').filter({ hasText: /Read by this UI.s server, not by AIStor: AIStor.s preview cannot read geometry columns \(column "location"\)\. Geometry and geography are shown as WKT/ })).toBeVisible({ timeout: 60_000 })
  await expect(page.getByRole('cell', { name: 'POINT (10.75 59.91)', exact: true })).toBeVisible()
  await expect(page.getByRole('cell', { name: 'LINESTRING (5 61, 7.5 61.2)', exact: true })).toBeVisible()
  await expect(page.getByRole('button', { name: '{"population":709000,"tags":["capital","port"]}' })).toBeVisible()
  await shot(page, 'load-created-geo')
  await page.goto(`${NSURL}/t/${PLACES}?tab=schema`)
  await expect(page.getByRole('treegrid', { name: 'Schema' }).getByText('geometry(srid:4326)')).toBeVisible()
})

test('append NDJSON with GeoJSON geometries to the variant/geometry table', async ({ page }) => {
  await login(page)
  await page.goto(`${NSURL}/t/${PLACES}`)
  await page.getByRole('button', { name: 'Table actions' }).click()
  await page.getByRole('menuitem', { name: 'Load data…' }).click()
  const dialog = page.getByRole('dialog', { name: 'Load data' })
  await dialog.getByLabel('File to load').setInputFiles(fixture('places-more.ndjson'))
  await expect(dialog.getByLabel('File column for location')).toHaveValue('location')
  await dialog.getByRole('button', { name: 'Load', exact: true }).click()
  await toast(page, /2 rows/)
  await expect(await recordCount(page, PLACES)).toHaveText('5')
})

test('create a table from the second sheet of an Excel workbook', async ({ page }) => {
  await login(page)
  await page.goto(`${NSURL}/new-table?source=file`)
  await page.getByLabel('File to load').setInputFiles(fixture('orders.xlsx'))
  await expect(page.getByLabel('Format', { exact: true })).toHaveValue('xlsx')
  await page.getByLabel('Sheet', { exact: true }).selectOption('Orders')
  await expect(page.getByLabel('Column name')).toHaveCount(5)
  await page.getByRole('checkbox', { name: /Load error cells/ }).click()
  await page.getByLabel('Table name').fill(XLSX)
  await page.getByRole('button', { name: 'Create and load' }).click()
  await expect(page).toHaveURL(new RegExp(`/t/${XLSX}\\?tab=preview$`), { timeout: 60_000 })
  await toast(page, /3 rows · 1 data file · snapshot \d+/)
  await expect(page.getByText('Tromsø').first()).toBeVisible({ timeout: 30_000 })
})
