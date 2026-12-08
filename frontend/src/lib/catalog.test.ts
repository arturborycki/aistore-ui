import { describe, expect, it } from 'vitest'
import { collectNamespaces, collectPages, type TokenPage } from './catalog'
import type { Namespace } from './namespace'

/** A namespace tree `width` wide and `depth` deep, listed with a delay; tracks concurrency. */
function fakeCatalog(width: number, depth: number, fail?: (parent: Namespace) => boolean) {
  const stats = { active: 0, peak: 0, calls: 0 }
  const list = async (parent: Namespace): Promise<Namespace[]> => {
    stats.calls++
    stats.active++
    stats.peak = Math.max(stats.peak, stats.active)
    await new Promise((r) => setTimeout(r, 1))
    stats.active--
    if (fail?.(parent)) throw new Error(`denied ${parent.join('.')}`)
    if (parent.length >= depth) return []
    return Array.from({ length: width }, (_, i) => [...parent, `n${i}`])
  }
  return { list, stats }
}

describe('collectNamespaces', () => {
  it('walks every level in parallel, within the concurrency limit, sorted', async () => {
    const { list, stats } = fakeCatalog(3, 3)
    const walk = await collectNamespaces(list, { concurrency: 4 })
    expect(walk.truncated).toBe(false)
    expect(walk.namespaces).toHaveLength(3 + 9 + 27)
    expect(walk.namespaces[0]).toEqual(['n0'])
    expect(walk.namespaces[1]).toEqual(['n0', 'n0'])
    expect(stats.peak).toBeGreaterThan(1)
    expect(stats.peak).toBeLessThanOrEqual(4)
  })

  it('stops at the limit and reports truncation', async () => {
    const { list } = fakeCatalog(10, 4)
    const walk = await collectNamespaces(list, { limit: 25 })
    expect(walk).toMatchObject({ truncated: true, limit: 25 })
    expect(walk.namespaces).toHaveLength(25)
  })

  it('skips sub-namespaces it cannot list but fails when the top level fails', async () => {
    const partial = fakeCatalog(2, 2, (p) => p.join('.') === 'n1')
    const walk = await collectNamespaces(partial.list)
    expect(walk.namespaces.map((n) => n.join('.'))).toEqual(['n0', 'n0.n0', 'n0.n1', 'n1'])
    await expect(collectNamespaces(fakeCatalog(2, 2, (p) => p.length === 0).list)).rejects.toThrow('denied')
  })
})

describe('collectPages', () => {
  /** `n` items served `size` per page with offset tokens. */
  const pages = (n: number, size: number) => {
    const calls: (string | undefined)[] = []
    const page = async (token?: string): Promise<TokenPage<number>> => {
      calls.push(token)
      const start = Number(token ?? 0)
      const end = Math.min(n, start + size)
      return { items: Array.from({ length: end - start }, (_, i) => start + i), next: end < n ? String(end) : undefined }
    }
    return { page, calls }
  }

  it('follows page tokens to the end of a listing', async () => {
    const { page, calls } = pages(2500, 1000)
    const r = await collectPages(page)
    expect(r.truncated).toBe(false)
    expect(r.items).toHaveLength(2500)
    expect(r.items.at(-1)).toBe(2499)
    expect(calls).toEqual([undefined, '1000', '2000'])
  })

  it('stops at the cap and says the listing was cut', async () => {
    const { page, calls } = pages(50_000, 1000)
    const r = await collectPages(page, 2500)
    expect(r).toMatchObject({ truncated: true })
    expect(r.items).toHaveLength(2500)
    expect(calls).toHaveLength(3)
  })
})
