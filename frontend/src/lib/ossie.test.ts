import { describe, expect, it } from 'vitest'
import {
  allExpressions,
  completions,
  otherDialects,
  sqlOf,
  withOtherDialects,
  layoutDiagram,
  metricProblems,
  metricsUsing,
  problemTarget,
  refs,
  removeField,
  renameDataset,
  renameField,
  replaceRefs,
  suggestRelationships,
  withSql,
  withTime,
  withMetadata,
  isTime,
  type FieldMetadata,
  type MetricMetadata,
  type OssieModel,
} from './ossie'

describe('withMetadata', () => {
  it('drops unset keys and empty objects', () => {
    expect(withMetadata(undefined, { hidden: true })).toEqual({ hidden: true })
    expect(withMetadata<FieldMetadata>({ hidden: true }, { hidden: false })).toBeUndefined()
    expect(withMetadata<FieldMetadata>({ group_labels: ['A'] }, { default_aggregation: 'sum' })).toEqual({ group_labels: ['A'], default_aggregation: 'sum' })
    expect(withMetadata<MetricMetadata>({ group_labels: ['A'], desired_direction: 'neutral' }, { group_labels: [] })).toEqual({ desired_direction: 'neutral' })
    expect(withMetadata<FieldMetadata>({ default_time_granularity: 'day' }, { default_time_granularity: undefined })).toBeUndefined()
  })
})

const f = (name: string, datatype?: string) => ({ name, expression: { sql: name }, datatype }) as never

const model = (): OssieModel => ({
  version: '0.2.0.dev0',
  name: 'retail',
  datasets: [
    { name: 'orders', source: 'shop.sales.orders', primary_key: ['order_id'], fields: [f('order_id', 'Integer'), f('customer_id', 'Integer'), f('amount', 'Decimal')] },
    { name: 'customers', source: 'shop.crm.customers', primary_key: ['customer_id'], fields: [f('customer_id', 'Integer'), f('name', 'String')] },
    { name: 'regions', source: 'shop.crm.regions', primary_key: ['id'], fields: [f('id', 'Integer')] },
  ],
  relationships: [{ name: 'oc', from: 'orders', to: 'customers', from_columns: ['customer_id'], to_columns: ['customer_id'] }],
  metrics: [{ name: 'revenue', expression: { nonportable_dialects: [{ dialect: 'ANSI_SQL', expression: "SUM(orders.amount) + 0 -- orders.x\n + COUNT(DISTINCT customers.customer_id) + 'orders.amount'" }] } }],
})

describe('ossie references', () => {
  it('finds qualified references outside strings and comments', () => {
    const got = refs(model().metrics![0].expression.nonportable_dialects![0].expression).filter((r) => !r.call && r.parts.length > 1).map((r) => r.parts.join('.'))
    expect(got).toEqual(['orders.amount', 'customers.customer_id'])
  })

  it('rewrites references with quoting where needed', () => {
    expect(replaceRefs('SUM(orders.amount)', (p) => (p[1] === 'amount' ? ['orders', 'net amount'] : null))).toBe('SUM(orders."net amount")')
  })

  it('checks metric references and parentheses', () => {
    const m = model()
    expect(metricProblems(m, 'SUM(orders.amount)')).toEqual([])
    expect(metricProblems(m, 'SUM(orders.amt) + ghost.x + amount')).toEqual(['orders has no field amt', 'Unknown dataset ghost', 'Qualify amount as orders.amount'])
    expect(metricProblems(m, 'SUM(orders.amount')).toContain('Missing )')
    // Dataset-scoped metrics are references too (the server checks the AGG form).
    const withScoped: OssieModel = { ...m, datasets: m.datasets.map((d) => (d.name === 'orders' ? { ...d, metrics: [{ name: 'total', expression: { sql: 'SUM(amount)' } }] } : d)) }
    expect(metricProblems(withScoped, 'AGG(orders.total)')).toEqual([])
  })

  it('completes datasets, then their fields', () => {
    const m = model()
    expect(completions(m, 'SUM(ord', 7).items.map((i) => i.label)).toEqual(['orders'])
    expect(completions(m, 'SUM(orders.am', 13)).toEqual({ from: 11, items: [{ label: 'amount', detail: 'Decimal' }] })
  })
})

describe('cascading edits', () => {
  it('renames a dataset everywhere', () => {
    const m = renameDataset(model(), 'orders', 'sales')
    expect(m.relationships![0].from).toBe('sales')
    expect(m.metrics![0].expression.nonportable_dialects![0].expression).toContain('SUM(sales.amount)')
    expect(m.metrics![0].expression.nonportable_dialects![0].expression).toContain("'orders.amount'") // string literal untouched
  })

  it('renames a field in keys, joins and metrics', () => {
    const m = renameField(model(), 'customers', 'customer_id', 'cust_id')
    expect(m.datasets[1].primary_key).toEqual(['cust_id'])
    expect(m.relationships![0].to_columns).toEqual(['cust_id'])
    expect(m.relationships![0].from_columns).toEqual(['customer_id'])
    expect(m.metrics![0].expression.nonportable_dialects![0].expression).toContain('customers.cust_id')
    expect(metricsUsing(m, 'customers', 'cust_id')).toEqual(['revenue'])
  })

  it('removes a field with the joins and keys that use it', () => {
    const m = removeField(model(), 'orders', 'customer_id')
    expect(m.relationships).toEqual([])
    expect(m.datasets[0].fields!.map((x) => x.name)).toEqual(['order_id', 'amount'])
  })

  it('edits sql, or the ANSI_SQL dialect of older models, keeping the others', () => {
    const legacy = { nonportable_dialects: [{ dialect: 'DAX', expression: 'd' }, { dialect: 'ANSI_SQL', expression: 'a' }] }
    expect(sqlOf(legacy)).toBe('a')
    expect(withSql(legacy, 'b').nonportable_dialects).toEqual([{ dialect: 'DAX', expression: 'd' }, { dialect: 'ANSI_SQL', expression: 'b' }])
    expect(otherDialects(legacy)).toEqual([{ dialect: 'DAX', expression: 'd' }])
    expect(withOtherDialects(legacy, []).nonportable_dialects).toEqual([{ dialect: 'ANSI_SQL', expression: 'a' }])
    const portable = { sql: 's', nonportable_dialects: [{ dialect: 'ANSI_SQL', expression: 'a' }] }
    expect(sqlOf(portable)).toBe('s')
    expect(withSql(portable, 't')).toEqual({ sql: 't', nonportable_dialects: [{ dialect: 'ANSI_SQL', expression: 'a' }] })
    expect(otherDialects(portable)).toHaveLength(1)
    expect(withOtherDialects(portable, [])).toEqual({ sql: 's' })
    expect(allExpressions(portable)).toEqual(['s', 'a'])
    // A struct leaf has no portable sql, only DuckDB's; the editor edits that.
    const leaf = { nonportable_dialects: [{ dialect: 'DUCKDB', expression: 'shipping.city' }] }
    expect(sqlOf(leaf)).toBe('shipping.city')
    expect(withSql(leaf, 'shipping.town')).toEqual({ nonportable_dialects: [{ dialect: 'DUCKDB', expression: 'shipping.town' }] })
  })

  it('keeps other dialects when editing SQL and applies is_time defaults', () => {
    const e = withSql({ nonportable_dialects: [{ dialect: 'DAX', expression: 'x' }] }, 'a')
    expect(e).toEqual({ sql: 'a', nonportable_dialects: [{ dialect: 'DAX', expression: 'x' }] })
    const ts = { name: 'ts', expression: e, datatype: 'DateTime' as const }
    expect(isTime(ts)).toBe(true)
    expect(withTime(ts, true).dimension).toBeUndefined()
    expect(withTime(ts, false).dimension).toEqual({ is_time: false })
  })

  it('maps problem paths to editor tabs', () => {
    expect(problemTarget('metrics[3].expression')).toEqual({ tab: 'metrics', index: 3 })
    expect(problemTarget('ai_context')).toEqual({ tab: 'overview' })
  })
})

describe('relationships', () => {
  it('suggests joins to single-column keys, including id → <name>_id', () => {
    const m = model()
    m.datasets[0].fields!.push(f('region_id', 'Integer'))
    const s = suggestRelationships(m)
    expect(s.map((x) => `${x.from}.${x.from_columns[0]}→${x.to}.${x.to_columns[0]}`)).toEqual(['orders.region_id→regions.id'])
  })

  it('lays out one-sides left of many-sides', () => {
    const { nodes } = layoutDiagram(model())
    const x = (n: string) => nodes.find((b) => b.name === n)!.x
    expect(x('customers')).toBeLessThan(x('orders'))
  })
})
