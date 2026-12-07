import { fileURLToPath } from 'node:url'
import { expect, test, type Page } from '@playwright/test'
import { login, shot, watchConsole } from './helpers'

// Loading data (docs/DATA_LOADING.md §3, §10): create a table from a CSV
// file, append a second file with a different header, and check that a file
// with a bad value is rejected without changing the table.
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

async function dropTable(page: Page) {
  await login(page, 'alice', 'alice-password')
  await page.goto(`${MARKETING}/t/${TABLE}`)
  const actions = page.getByRole('button', { name: 'Table actions' })
  const exists = await actions.waitFor({ state: 'visible', timeout: 10_000 }).then(() => true, () => false)
  if (!exists) return
  await actions.click()
  await page.getByRole('menuitem', { name: /Drop table/ }).click()
  await page.getByLabel(/Type/).fill(TABLE)
  await page.getByRole('button', { name: 'Drop table' }).click()
  await expect(page.getByText('Table dropped')).toBeVisible()
}

async function recordCount(page: Page) {
  await page.goto(`${MARKETING}/t/${TABLE}`)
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
