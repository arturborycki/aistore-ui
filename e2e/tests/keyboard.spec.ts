import { expect, test } from '@playwright/test'
import { login, watchConsole } from './helpers'

const NS = '/c/local/wh/analytics/ns/sales%1Forders'

test('explorer tree: one tab stop and arrow-key navigation (ARIA tree)', async ({ page }) => {
  const check = watchConsole(page)
  await login(page, 'alice', 'alice-password')
  const tree = page.getByRole('tree', { name: 'Catalog explorer' })
  const item = (name: string) => tree.getByRole('treeitem', { name, exact: true })
  await expect(item('analytics')).toBeVisible()
  await expect(tree.locator('[role="treeitem"][tabindex="0"]')).toHaveCount(1)

  await page.getByRole('textbox', { name: 'Filter warehouses' }).focus()
  await page.keyboard.press('Tab')
  await expect(item('analytics')).toBeFocused()
  await expect(item('analytics')).toHaveAttribute('aria-level', '1')

  // Right expands, Right again enters the first child (a namespace, level 2).
  await expect(item('analytics')).toHaveAttribute('aria-expanded', 'false')
  await page.keyboard.press('ArrowRight')
  await expect(item('analytics')).toHaveAttribute('aria-expanded', 'true')
  // Children sit in a group the item owns (aria-owns).
  const groupId = await item('analytics').getAttribute('aria-owns')
  expect(groupId).toBeTruthy()
  const children = tree.locator(`[role="group"][id="${groupId}"]`).getByRole('treeitem')
  await expect(children.first()).toBeVisible()
  await page.keyboard.press('ArrowRight')
  await expect(children.first()).toBeFocused()
  await expect(children.first()).toHaveAttribute('aria-level', '2')

  // Down moves through visible items; Left goes to the parent, then collapses it.
  await page.keyboard.press('ArrowDown')
  await expect(children.nth(1)).toBeFocused()
  await page.keyboard.press('ArrowLeft')
  await expect(item('analytics')).toBeFocused()
  await page.keyboard.press('ArrowLeft')
  await expect(item('analytics')).toHaveAttribute('aria-expanded', 'false')
  await expect(children).toHaveCount(0)

  // End / Home, still a single tab stop.
  await page.keyboard.press('End')
  await expect(tree.getByRole('treeitem').last()).toBeFocused()
  await expect(tree.locator('[role="treeitem"][tabindex="0"]')).toHaveCount(1)
  await page.keyboard.press('Home')
  await expect(item('analytics')).toBeFocused()

  // Enter opens the item.
  await page.keyboard.press('Enter')
  await expect(page).toHaveURL(/\/c\/local\/wh\/analytics$/)
  await expect(page.getByRole('heading', { level: 1, name: 'analytics' })).toBeVisible()
  check()
})

test('table names in lists are links (keyboard and new tab)', async ({ page, context }) => {
  const check = watchConsole(page)
  await login(page, 'alice', 'alice-password')
  await page.goto(NS)
  const link = page.locator('tbody').getByRole('link', { name: 'customers', exact: true })
  await expect(link).toHaveAttribute('href', `${NS}/t/customers`)

  // A modifier click opens a new tab and leaves this page alone.
  const [popup] = await Promise.all([context.waitForEvent('page'), link.click({ modifiers: ['ControlOrMeta'] })])
  await popup.waitForLoadState()
  expect(popup.url()).toContain(`${NS}/t/customers`)
  await popup.close()
  await expect(page).toHaveURL(new RegExp(`${NS}$`))

  // Keyboard: the link is focusable and Enter opens the table.
  await link.focus()
  await page.keyboard.press('Enter')
  await expect(page).toHaveURL(new RegExp(`${NS}/t/customers$`))
  await expect(page.getByRole('heading', { level: 1, name: 'customers' })).toBeVisible()
  check()
})

test('closing a dialog opened from a menu returns focus to the menu button', async ({ page }) => {
  const check = watchConsole(page)
  await login(page, 'alice', 'alice-password')
  await page.goto(`${NS}/t/customers`)
  const actions = page.getByRole('button', { name: 'Table actions' })
  await actions.click()
  await page.getByRole('menuitem', { name: 'Rename or move…' }).click()
  await expect(page.getByRole('dialog', { name: 'Rename or move table' })).toBeVisible()
  await page.keyboard.press('Escape')
  await expect(page.getByRole('dialog')).toHaveCount(0)
  await expect(actions).toBeFocused()
  check()
})
