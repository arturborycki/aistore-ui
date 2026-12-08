import { expect, test } from '@playwright/test'
import { login, shot, watchConsole } from './helpers'

const API = '/api/c/local/wh/ml-features/ns/embeddings'

test('table statistics: blobs, Puffin footer, encryption keys and remove statistics', async ({ page }) => {
  const check = watchConsole(page)
  await login(page, 'alice', 'alice-password')

  // The test server seeds statistics files and encryption keys on some v3 tables.
  const list = await (await page.request.get(`${API}/tables`)).json()
  let table = ''
  for (const { name } of list.identifiers as { name: string }[]) {
    const md = (await (await page.request.get(`${API}/t/${name}`)).json()).metadata
    if (md.statistics?.length && md['encryption-keys']?.length) {
      table = name
      break
    }
  }
  expect(table, 'a seeded table with statistics and encryption keys').not.toBe('')

  await page.goto(`/c/local/wh/ml-features/ns/embeddings/t/${table}?tab=metadata`)
  await expect(page.getByText('Statistics files')).toBeVisible()
  const current = page.getByRole('listitem', { name: /^Statistics of snapshot/ }).filter({ hasText: 'current' })
  await expect(current.getByText('Theta sketch').first()).toBeVisible()
  await expect(current.getByText('+ partition statistics')).toBeVisible()
  await expect(page.getByText('Partition statistics', { exact: true })).toBeVisible()

  // The footer is read from storage with the user's credentials.
  await current.getByRole('button', { name: 'Read footer' }).click()
  await expect(current.getByText('Trino version 476')).toBeVisible()
  await expect(current.getByText(/Footer payload/)).toBeVisible()

  // v3 encryption keys are listed read-only, without key material.
  await expect(page.getByText('Encryption keys', { exact: true })).toBeVisible()
  await expect(page.getByText(/\d+-byte key metadata/).first()).toBeVisible()
  await shot(page, '40-table-statistics')

  await current.getByRole('button', { name: /Remove/ }).click()
  const dialog = page.getByRole('dialog', { name: 'Remove statistics' })
  await expect(dialog.getByText(/Query engines stop using these statistics/)).toBeVisible()
  await dialog.getByRole('button', { name: 'Remove statistics' }).click()
  await expect(page.getByText('Committed').first()).toBeVisible()
  await expect(current).toHaveCount(0)
  await expect(page.getByText('Partition statistics', { exact: true })).toHaveCount(0)
  // Statistics of the earlier snapshot remain.
  await expect(page.getByRole('listitem', { name: /^Statistics of snapshot/ })).toHaveCount(1)
  check()
})
