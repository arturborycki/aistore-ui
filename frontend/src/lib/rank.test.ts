import { describe, expect, it } from 'vitest'
import { rankMatches } from './rank'

const entries = ['orders', 'orders_archive', 'customer_orders', 'customers', 'line_items'].map((name) => ({ name, path: `table wh.sales.${name}` }))
const key = (e: { name: string; path: string }) => e

describe('rankMatches', () => {
  it('keeps the first items in order for an empty query', () => {
    expect(rankMatches(entries, '  ', key, 2).map((e) => e.name)).toEqual(['orders', 'orders_archive'])
  })

  it('ranks exact, prefix, substring, path and fuzzy matches and caps the result', () => {
    expect(rankMatches(entries, 'orders', key, 10).map((e) => e.name)).toEqual(['orders', 'orders_archive', 'customer_orders'])
    expect(rankMatches(entries, 'sales', key, 10)).toHaveLength(5) // path match
    expect(rankMatches(entries, 'lnitm', key, 10).map((e) => e.name)).toEqual(['line_items']) // fuzzy
    expect(rankMatches(entries, 'table orders', key, 10).map((e) => e.name)).toContain('orders') // spaces ignored when fuzzy
    expect(rankMatches(entries, 'zzz', key, 10)).toEqual([])
  })

  it('handles large inputs', () => {
    const many = Array.from({ length: 60_000 }, (_, i) => ({ name: `t${i}`, path: `table wh.ns.t${i}` }))
    const top = rankMatches(many, 't1', key, 200)
    expect(top).toHaveLength(200)
    expect(top[0].name).toBe('t1')
  })
})
