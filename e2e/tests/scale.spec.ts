import { expect, test, type Locator, type Page } from '@playwright/test'
import { login, watchConsole } from './helpers'

// A large namespace, seeded through the test server's control API and removed
// afterwards: 2 000 tables, 500 views, a table with 5 000 data files and one
// with 1 500 extra columns.
const CONTROL = process.env.E2E_TESTSERVER_CONTROL ?? 'http://127.0.0.1:9001'
const NS = '/c/local/wh/scale/ns/bulk'
const FILES = 5000

test.describe.configure({ mode: 'serial' })
test.setTimeout(90_000)

test.beforeAll(async ({ request }) => {
  const r = await request.post(`${CONTROL}/scale?wh=scale&ns=bulk&tables=2000&views=500&files=${FILES}&columns=1500`)
  expect(r.status()).toBe(204)
})

test.afterAll(async ({ request }) => {
  await request.delete(`${CONTROL}/scale?wh=scale`)
})

/** Rows of a windowed table that are in the DOM (without the spacer rows). */
const domRows = (table: Locator) => table.locator('tbody tr:not([data-spacer])')

/** Scrolls a windowed table's scroll box to its end. */
async function scrollToEnd(table: Locator) {
  await table.evaluate((t) => {
    const box = t.closest<HTMLElement>('[data-virtual]') ?? t.parentElement!
    box.scrollTop = box.scrollHeight
  })
}

/** Counts catalog list requests whose URL matches `re`. */
function countRequests(page: Page, re: RegExp) {
  const seen: string[] = []
  page.on('request', (r) => {
    if (re.test(r.url())) seen.push(r.url())
  })
  return seen
}

test('explorer tree: a namespace with 2 000 tables is read one page at a time', async ({ page }) => {
  const check = watchConsole(page)
  await login(page, 'alice', 'alice-password')
  const tableLists = countRequests(page, /\/wh\/scale\/ns\/bulk\/tables\?pageSize=/)
  await page.goto(NS)
  const tree = page.getByRole('tree', { name: 'Catalog explorer' })
  await tree.getByRole('button', { name: 'Expand bulk' }).click()
  await expect(tree.getByRole('treeitem', { name: 't00000' })).toBeVisible()
  // One request for the first 200 tables, not the whole namespace.
  expect(tableLists).toHaveLength(1)
  expect(tableLists[0]).toContain('pageSize=200')
  // Expanding a table reads its current schema only, not its snapshot history.
  const loads = countRequests(page, /\/ns\/bulk\/t\/t00000\?/)
  await tree.getByRole('button', { name: 'Expand t00000' }).click()
  await expect(tree.getByRole('treeitem', { name: /^order_id/ })).toBeVisible()
  expect(loads).toEqual([expect.stringContaining('snapshots=refs')])
  await tree.getByRole('button', { name: 'Collapse t00000' }).click()
  await expect(tree.getByRole('treeitem', { name: 't00198' })).toBeVisible()
  await expect(tree.getByRole('treeitem', { name: 't00199' })).toHaveCount(0)
  const more = tree.getByRole('treeitem', { name: /^Show more/ })
  // Keyboard: Enter on "Show more" reads the next page and moves to its first entry.
  await more.focus()
  await page.keyboard.press('Enter')
  await expect(tree.getByRole('treeitem', { name: 't00199' })).toBeFocused()
  expect(tableLists).toHaveLength(2)
  // Paging reaches the last table, then the views.
  while ((await tree.getByRole('treeitem', { name: 'wide_columns' }).count()) === 0) {
    await more.click()
    await expect(more.or(tree.getByRole('treeitem', { name: 'wide_columns' })).first()).toBeVisible()
  }
  await expect(tree.getByRole('treeitem', { name: 't01999' })).toBeAttached()
  expect(tableLists).toHaveLength(11)
  while ((await tree.getByRole('treeitem', { name: 'v00499' }).count()) === 0) {
    await more.click()
    await expect(more.or(tree.getByRole('treeitem', { name: 'v00499' })).first()).toBeVisible()
  }
  await expect(tree.getByRole('treeitem', { name: 'v00499' })).toBeAttached()
  await expect(more).toHaveCount(0)
  check()
})

test('views tab: 500 views load page by page into a windowed table', async ({ page }) => {
  const check = watchConsole(page)
  await login(page, 'alice', 'alice-password')
  const viewLists = countRequests(page, /\/api\/.*\/wh\/scale\/ns\/bulk\/views\?/)
  await page.goto(`${NS}?tab=views`)
  const main = page.getByRole('main')
  await expect(main.getByRole('link', { name: 'v00000' })).toBeVisible()
  await expect(main.getByText('200 views loaded')).toBeVisible()
  const load = main.getByRole('button', { name: 'Load more views' })
  await load.click()
  await expect(main.getByText('400 views loaded')).toBeVisible()
  await load.click()
  await expect(load).toHaveCount(0)
  const table = main.getByRole('table')
  await expect(table).toHaveAttribute('aria-rowcount', '501')
  // The tree read the first page too; this tab read three pages of 200.
  expect(viewLists.filter((u) => u.includes('pageSize=200')).length).toBeGreaterThanOrEqual(3)
  expect(await domRows(table).count()).toBeLessThan(100)
  // Sticky header, and scrolling reaches the last view.
  await scrollToEnd(table)
  await expect(main.getByRole('link', { name: 'v00499' })).toBeVisible()
  await expect(table.getByRole('columnheader', { name: 'Name' })).toBeVisible()
  // The filter finds any view.
  await main.getByRole('textbox', { name: 'Filter views' }).fill('v0042')
  await expect(domRows(table)).toHaveCount(10)
  check()
})

test('files tab: 5 000 data files and their partitions render as windows and reach the last row', async ({ page }) => {
  const check = watchConsole(page)
  await login(page, 'alice', 'alice-password')
  await page.goto(`${NS}/t/bulk_files?tab=files`)
  const main = page.getByRole('main')
  const parts = main.getByRole('table', { name: 'Partitions' })
  await expect(parts).toBeVisible()
  const partRows = Number(await parts.getAttribute('aria-rowcount'))
  expect(partRows).toBeGreaterThan(1500)
  expect(await domRows(parts).count()).toBeLessThan(100)
  await scrollToEnd(parts)
  await expect(parts.locator(`tr[aria-rowindex="${partRows}"]`)).toBeVisible()

  await main.getByRole('group', { name: 'Files view' }).getByRole('button', { name: /^Files/ }).click()
  const files = main.getByRole('table', { name: 'Files' })
  await expect(files).toHaveAttribute('aria-rowcount', '1001')
  expect(await domRows(files).count()).toBeLessThan(100)
  await expect(main.getByText(/Showing the first 1,000 files of/)).toBeVisible()
  await main.getByRole('button', { name: /^Show all [\d,]+ files$/ }).click()
  await expect(main.getByText(/Showing the first 1,000 files/)).toHaveCount(0)
  const total = Number(await files.getAttribute('aria-rowcount')) - 1
  expect(total).toBeGreaterThan(FILES)
  expect(await domRows(files).count()).toBeLessThan(100)
  await expect(files.locator('tr[aria-rowindex="2"]')).toBeVisible()
  await scrollToEnd(files)
  await expect(files.locator(`tr[aria-rowindex="${total + 1}"]`)).toBeVisible()
  await expect(files.locator('tr[aria-rowindex="2"]')).toHaveCount(0)
  await expect(files.getByRole('columnheader', { name: 'File' })).toBeVisible()
  // The filter covers every listed file.
  await main.getByRole('textbox', { name: 'Filter files' }).fill('snap-0/04999')
  await expect(files.getByText('data/snap-0/04999.parquet').first()).toBeVisible()
  check()
})

test('schema tab: 1 500 extra columns render as a window, reach the last column and filter', async ({ page }) => {
  const check = watchConsole(page)
  await login(page, 'alice', 'alice-password')
  await page.goto(`${NS}/t/wide_columns?tab=schema`)
  const main = page.getByRole('main')
  const grid = main.getByRole('treegrid', { name: 'Schema' })
  await expect(grid).toBeVisible()
  const rows = Number(await grid.getAttribute('aria-rowcount'))
  expect(rows).toBeGreaterThan(1500)
  expect(await domRows(grid).count()).toBeLessThan(100)
  await scrollToEnd(grid)
  await expect(grid.getByRole('button', { name: 'Details of c01499' })).toBeVisible()
  await main.getByRole('textbox', { name: 'Filter columns' }).fill('c0077')
  await expect(domRows(grid)).toHaveCount(10)
  await grid.getByRole('button', { name: 'Details of c00777' }).click()
  await expect(page).toHaveURL(/col=/)
  check()
})
