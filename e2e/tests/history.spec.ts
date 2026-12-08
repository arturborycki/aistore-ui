import { expect, test, type Page } from '@playwright/test'
import { login, shot, watchConsole } from './helpers'

// Branch operations, metadata cleanup and view revert, on the seeded
// sales.returns namespace (no other spec changes it).
const RETURNS = '/c/local/wh/analytics/ns/sales%1Freturns'

async function toast(page: Page, text: string | RegExp) {
  await expect(page.locator('[role=status], [role=alert]').filter({ hasText: text }).first()).toBeVisible()
}

async function tableNames(page: Page) {
  await page.goto(RETURNS)
  const cells = page.locator('tbody tr td:first-child a.font-mono')
  await cells.first().waitFor()
  return (await cells.allInnerTexts()).map((s) => s.trim())
}

test.describe.configure({ mode: 'serial' })

test('branches: fast-forward, move, roll back and set as current; the snapshot log records main', async ({ page }) => {
  const check = watchConsole(page)
  await login(page, 'alice', 'alice-password')
  const [table] = await tableNames(page)
  await page.goto(`${RETURNS}/t/${table}?tab=snapshots`)
  const history = page.getByRole('list', { name: 'Snapshot history' }).locator(':scope > li')
  await expect(history.nth(3)).toBeVisible()
  const snapshots = await history.count()
  // History is ordered by commit time; rows are found by snapshot id or by the refs on them.
  const header = (l: typeof history) => l.locator('button[aria-expanded]')
  const row = (sid: string) => history.filter({ has: page.locator('button[aria-expanded]', { hasText: sid }) })
  const headOf = async (ref: string) => (await header(history.filter({ has: page.locator('button[aria-expanded]').getByText(ref, { exact: true }) })).innerText()).match(/\d{17,}/)![0]
  // Seeded lineage: … → eom-2026-08 → audit → main.
  const main = await headOf('main')
  const audit = await headOf('audit')
  const eom = await headOf('eom-2026-08')

  // Fast-forward audit to main: main descends from audit; the tag is behind.
  await page.getByRole('button', { name: 'Actions for audit' }).click()
  await page.getByRole('menuitem', { name: 'Fast-forward audit…' }).click()
  const ff = page.getByRole('dialog', { name: 'Fast-forward audit' })
  await expect(ff.getByRole('radio', { name: /main/ })).toBeChecked()
  await expect(ff.getByRole('radio', { name: /eom-2026-08/ })).toBeDisabled()
  await expect(ff.getByText(/eom-2026-08 is behind audit/)).toBeVisible()
  await shot(page, '30-fast-forward')
  await ff.getByRole('button', { name: 'Fast-forward to main' }).click()
  await toast(page, /Fast-forward audit to main/)
  await expect(header(row(main)).getByText('audit', { exact: true })).toBeVisible()

  // Move audit back to the tagged snapshot: an ancestor of its head, so a rollback of audit.
  await header(row(eom)).click()
  await page.getByRole('button', { name: 'Move a branch here' }).click()
  const mv = page.getByRole('dialog', { name: 'Move a branch' })
  await expect(mv.getByRole('radio', { name: /audit/ })).toBeChecked()
  await expect(mv.getByText(/Rolls audit back/)).toBeVisible()
  await mv.getByRole('button', { name: 'Move audit' }).click()
  await toast(page, /Move branch audit to snapshot/)
  await expect(header(row(eom)).getByText('audit', { exact: true })).toBeVisible()

  // main cannot be fast-forwarded to audit now: audit is behind it.
  await page.getByRole('button', { name: 'Actions for main' }).click()
  await page.getByRole('menuitem', { name: 'Fast-forward main…' }).click()
  const ffMain = page.getByRole('dialog', { name: 'Fast-forward main' })
  await expect(ffMain.getByRole('radio', { name: /audit/ })).toBeDisabled()
  await expect(ffMain.getByText(/audit is behind main/)).toBeVisible()
  await expect(ffMain.getByText(/No branch or tag is ahead of main/)).toBeVisible()
  await expect(ffMain.getByRole('button', { name: 'Fast-forward', exact: true })).toBeDisabled()
  await ffMain.getByRole('button', { name: 'Cancel' }).click()

  // Roll main back to its parent, where audit was (an ancestor).
  await header(row(audit)).click()
  await page.getByRole('button', { name: 'Roll back to this snapshot' }).click()
  const rb = page.getByRole('dialog', { name: 'Roll back to snapshot' })
  await expect(rb.getByText(/The newer snapshot leaves main/)).toBeVisible()
  await rb.getByRole('button', { name: 'Roll back main' }).click()
  await toast(page, /Roll back main to snapshot/)
  await expect(header(row(audit)).getByText('main', { exact: true })).toBeVisible()

  // The former head is no longer an ancestor of main: "set as current", with a warning.
  await header(row(main)).click()
  await expect(page.getByRole('button', { name: 'Roll back to this snapshot' })).toHaveCount(0)
  await page.getByRole('button', { name: 'Set as current snapshot' }).click()
  const sc = page.getByRole('dialog', { name: 'Set current snapshot' })
  await expect(sc.getByRole('note')).toContainText('not a rollback')
  await shot(page, '31-set-current')
  await sc.getByRole('button', { name: 'Set as current' }).click()
  await toast(page, /Set current snapshot of main/)
  await expect(header(row(main)).getByText('main', { exact: true })).toBeVisible()

  // Both changes of main's current snapshot are in the snapshot log.
  await page.getByRole('tab', { name: /^Metadata/ }).click()
  const log = page.getByRole('list', { name: 'Snapshot log' }).locator(':scope > li')
  await expect(log).toHaveCount(snapshots + 2)
  await expect(log.first()).toContainText('current')
  check()
})

test('metadata cleanup removes an unused partition spec after reading the manifests', async ({ page }) => {
  const check = watchConsole(page)
  await login(page, 'alice', 'alice-password')
  const names = await tableNames(page)
  let found = false
  for (const t of names) {
    await page.goto(`${RETURNS}/t/${t}?tab=maintenance`)
    const cleanup = page.getByRole('region', { name: 'Metadata cleanup' })
    await expect(cleanup.getByText(/None: all \d+ schemas? (is|are) in use\./)).toBeVisible()
    const checkButton = cleanup.getByRole('button', { name: 'Check manifests' })
    if ((await checkButton.count()) === 0) continue
    found = true
    await checkButton.click()
    await expect(cleanup.getByText(/Checked the manifest lists of \d+ snapshots\./)).toBeVisible()
    await expect(cleanup.getByRole('listitem').filter({ hasText: 'spec 0' })).toContainText('unused')
    await expect(cleanup.getByRole('listitem').filter({ hasText: 'spec 1' })).toContainText('default')
    await shot(page, '32-metadata-cleanup')
    await cleanup.getByRole('button', { name: 'Remove 1 spec…' }).click()
    await page.getByRole('dialog', { name: 'Remove 1 unused partition spec' }).getByRole('button', { name: 'Remove specs' }).click()
    await toast(page, /Remove unused partition spec 0/)
    await expect(cleanup.getByText('None: the table has only its default spec.')).toBeVisible()
    break
  }
  expect(found).toBe(true)
  check()
})

test('metadata cleanup removes a schema left unused by schema evolution', async ({ page }) => {
  const check = watchConsole(page)
  await login(page, 'alice', 'alice-password')
  await page.goto(RETURNS)
  await page.getByRole('link', { name: 'New table' }).click()
  await page.getByLabel('Table name').fill('e2e_cleanup')
  await page.getByRole('button', { name: 'Create table' }).click()
  await expect(page).toHaveURL(/\/t\/e2e_cleanup$/)

  await page.getByRole('tab', { name: /^Schema/ }).click()
  await page.getByRole('button', { name: 'Evolve schema' }).click()
  const evolve = page.getByRole('dialog', { name: 'Evolve schema' })
  await evolve.getByRole('button', { name: 'Add column', exact: true }).click()
  await evolve.getByLabel('Column name').last().fill('note')
  await evolve.getByRole('button', { name: 'Apply schema change' }).click()
  await toast(page, 'Committed')

  await page.getByRole('tab', { name: /^Maintenance/ }).click()
  const cleanup = page.getByRole('region', { name: 'Metadata cleanup' })
  await expect(cleanup.getByRole('list', { name: 'Unused schemas' })).toContainText('schema 0')
  await cleanup.getByRole('button', { name: 'Remove 1 schema…' }).click()
  await page.getByRole('dialog', { name: 'Remove 1 unused schema' }).getByRole('button', { name: 'Remove schemas' }).click()
  await toast(page, /Remove unused schema 0/)
  await expect(cleanup.getByText('None: all 1 schema is in use.')).toBeVisible()
  check()
})

test('revert a view to an earlier version after previewing the change', async ({ page }) => {
  const check = watchConsole(page)
  await login(page, 'alice', 'alice-password')
  await page.goto(`${RETURNS}/v/revenue_by_customer?tab=versions`)
  await expect(page.getByRole('button', { name: /^v2/ })).toContainText('current')
  // The current version offers no revert.
  await expect(page.getByRole('button', { name: /^Make v\d current/ })).toHaveCount(0)
  await page.getByRole('button', { name: /^v1/ }).click()
  await page.getByRole('button', { name: 'Make v1 current…' }).click()
  const d = page.getByRole('dialog', { name: 'Make version 1 current' })
  await expect(d.getByText('SQL (trino): removed')).toBeVisible()
  await expect(d.getByLabel('Changes to the spark SQL')).toContainText("WHERE order_status <> 'cancelled'")
  await expect(d.getByText(/becomes schema 0/)).toBeVisible()
  await shot(page, '33-view-revert')
  await d.getByRole('button', { name: 'Make v1 current' }).click()
  await toast(page, 'View reverted')
  await expect(page.getByRole('button', { name: /^v1/ })).toContainText('current')
  await expect(page.getByText('v1', { exact: true }).first()).toBeVisible()
  check()
})
