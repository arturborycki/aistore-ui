import { describe, expect, it } from 'vitest'
import type { Schema } from '@/lib/iceberg'
import { typeText } from '@/lib/schemaModel'
import { addChoicesFor, addColumnProblems, createMapping, initialMapping, mappingView, mergeInferred, schemaFromInferred, toAddColumns, toPlanMapping } from './mapping'

const schema = (fields: [string, string, boolean?][], id = 0): Schema => ({
  type: 'struct',
  'schema-id': id,
  fields: fields.map(([name, type, required], i) => ({ id: i + 1, name, type, required: !!required })),
})

describe('schema of a new table from a file', () => {
  it('prefills editable columns without field ids', () => {
    const s = schemaFromInferred({
      type: 'struct',
      'schema-id': 0,
      fields: [
        { id: 1, name: 'id', type: 'long', required: false },
        { id: 2, name: 'tags', type: { type: 'list', 'element-id': 3, element: 'string', 'element-required': false }, required: false },
      ],
    })
    expect(s.fields.map((f) => [f.name, typeText(f.type), f.id])).toEqual([
      ['id', 'long', undefined],
      ['tags', 'list<string>', undefined],
    ])
    expect(s.fields[1].type).toEqual({ kind: 'list', element: { kind: 'primitive', name: 'string' }, elementRequired: false })
    expect([...s.origin.values()]).toEqual(['id', 'tags'])
  })

  it('maps renamed columns back to their file column and added ones to null', () => {
    const s = schemaFromInferred(schema([['Order ID', 'long'], ['amount', 'double']]))
    const fields = [{ ...s.fields[0], name: 'order_id' }, s.fields[1], { uid: 'new', name: 'note', type: { kind: 'primitive' as const, name: 'string' }, required: false }]
    expect(createMapping(fields, s.origin)).toEqual([
      { table: 'order_id', file: 'Order ID' },
      { table: 'amount', file: 'amount' },
      { table: 'note', file: '' },
    ])
    // A removed column is simply not mapped (its file values are ignored).
    expect(createMapping([fields[1]], s.origin)).toEqual([{ table: 'amount', file: 'amount' }])
  })

  it('keeps the user edits when the file is inferred again', () => {
    const first = schemaFromInferred(schema([['id', 'long'], ['day', 'string'], ['amount', 'string'], ['junk', 'string']]))
    const [id, day, amount] = first.fields
    const edited = {
      ...first,
      fields: [
        { ...id, name: 'order_id', required: true }, // renamed, required
        day, // untouched
        { ...amount, type: { kind: 'primitive' as const, name: 'decimal(10, 2)' } }, // retyped by the user
        // junk removed
        { uid: 'added', name: 'note', type: { kind: 'primitive' as const, name: 'string' }, required: false },
      ],
    }
    // A new date format: day becomes a date, amount would become double.
    const next = mergeInferred(edited, schema([['id', 'long'], ['day', 'date'], ['amount', 'double'], ['junk', 'string'], ['extra', 'int']]))
    expect(next.fields.map((f) => [f.name, typeText(f.type), f.required])).toEqual([
      ['order_id', 'long', true],
      ['day', 'date', false],
      ['amount', 'decimal(10, 2)', false],
      ['extra', 'int', false],
      ['note', 'string', false],
    ])
    expect(createMapping(next.fields, next.origin)).toEqual([
      { table: 'order_id', file: 'id' },
      { table: 'day', file: 'day' },
      { table: 'amount', file: 'amount' },
      { table: 'extra', file: 'extra' },
      { table: 'note', file: '' },
    ])
  })

  it('starts over when no file column is shared (another file or delimiter)', () => {
    const first = schemaFromInferred(schema([['a;b', 'string']]))
    const next = mergeInferred({ ...first, fields: [{ ...first.fields[0], name: 'x' }] }, schema([['a', 'long'], ['b', 'long']]))
    expect(next.fields.map((f) => f.name)).toEqual(['a', 'b'])
  })
})

describe('append mapping', () => {
  const table = schema([['id', 'long', true], ['name', 'string'], ['amount', 'decimal(10, 2)'], ['ts', 'timestamp']], 3)

  it('starts from the server proposal, else a case-insensitive match', () => {
    expect(initialMapping(table.fields, ['ID', 'Name', 'other'])).toEqual({ id: 'ID', name: 'Name', amount: '', ts: '' })
    expect(initialMapping(table.fields, ['ID', 'Name', 'other'], [{ table: 'id', file: 'ID' }, { table: 'name', file: '' }, { table: 'ts', file: 'gone' }])).toEqual({ id: 'ID', name: '', amount: '', ts: '' })
  })

  it('lists ignored file columns and builds the plan in table order', () => {
    const choice = { id: 'ID', name: 'Name', amount: '', ts: '' }
    const v = mappingView({ tableSchema: table, columns: ['ID', 'Name', 'other'], choice, format: 'csv' })
    expect(v.ignored).toEqual(['other'])
    expect(v.blocking).toBe(false)
    expect(toPlanMapping(table.fields, choice)).toEqual([
      { table: 'id', file: 'ID' },
      { table: 'name', file: 'Name' },
      { table: 'amount', file: '' },
      { table: 'ts', file: '' },
    ])
  })

  it('blocks a required column without a file column', () => {
    const v = mappingView({ tableSchema: table, columns: ['Name'], choice: { id: '', name: 'Name', amount: '', ts: '' }, format: 'csv' })
    expect(v.blocking).toBe(true)
    expect(v.rows[0].notes[0]).toMatchObject({ blocking: true, message: expect.stringMatching(/required/) })
  })

  it('drops server problems of a column the user changed, and keeps the rest', () => {
    const problems = [
      { column: 'amount', message: 'string → decimal: values are parsed', blocking: false },
      { column: 'ts', message: 'cannot convert boolean to timestamp', blocking: true },
      { message: 'file has 1 column more', blocking: false },
    ]
    const proposed = [
      { table: 'id', file: 'id' },
      { table: 'name', file: 'name' },
      { table: 'amount', file: 'amount' },
      { table: 'ts', file: 'flag' },
    ]
    const columns = ['id', 'name', 'amount', 'flag', 'when']
    const asProposed = mappingView({ tableSchema: table, columns, choice: initialMapping(table.fields, columns, proposed), proposed, problems, format: 'csv' })
    expect(asProposed.blocking).toBe(true)
    expect(asProposed.rows[2].notes.map((n) => n.message)).toEqual(['string → decimal: values are parsed'])
    expect(asProposed.general.map((n) => n.message)).toEqual(['file has 1 column more'])

    const changed = mappingView({ tableSchema: table, columns, choice: { id: 'id', name: 'name', amount: 'amount', ts: 'when' }, proposed, problems, format: 'csv' })
    expect(changed.rows[3]).toMatchObject({ changed: true, notes: [] })
    expect(changed.blocking).toBe(false)
    expect(changed.ignored).toEqual(['flag'])
  })

  it('points out a Parquet type that is not a widening when the user changes a match', () => {
    const file = schema([['id', 'int'], ['n', 'long'], ['d', 'date']])
    const tbl = schema([['id', 'long'], ['amount', 'int'], ['ts', 'timestamp']])
    const v = mappingView({ tableSchema: tbl, fileSchema: file, columns: ['id', 'n', 'd'], choice: { id: 'id', amount: 'n', ts: 'd' }, format: 'parquet' })
    expect(v.rows[0].notes).toEqual([]) // unchanged (name match), int → long anyway
    expect(v.rows[1].notes[0].message).toMatch(/long → int/)
    expect(v.rows[1].notes[0].blocking).toBeFalsy()
    expect(v.rows[2].notes).toEqual([]) // date → timestamp is safe
  })
})

describe('new columns of an append', () => {
  const tags = { type: 'list' as const, 'element-id': 1, element: 'string', 'element-required': false }
  const extras = [
    { file: 'channel', type: 'string' },
    { file: 'Discount Pct', type: 'double' },
    { file: 'tags', type: tags },
  ]
  const tableFields = schema([['order_id', 'long'], ['amount', 'double']]).fields

  it('starts unchecked, named after the file column, typed as inferred', () => {
    const c = addChoicesFor(extras, {})
    expect(c.channel).toEqual({ add: false, name: 'channel', type: 'string' })
    expect(c.tags).toEqual({ add: false, name: 'tags', type: null })
    expect(toAddColumns(extras, c)).toEqual([])
    expect(addColumnProblems({ extras, choices: c, tableFields, formatVersion: 2 }).size).toBe(0)
    // Edits are kept, other columns keep their defaults.
    expect(addChoicesFor(extras, { channel: { add: true, name: 'ch', type: 'string' } }).channel.name).toBe('ch')
  })

  it('checks the names and types of the checked columns only', () => {
    const problems = (edits: Parameters<typeof addChoicesFor>[1], fv = 2) => addColumnProblems({ extras, choices: addChoicesFor(extras, edits), tableFields, formatVersion: fv })
    // Unchecked: the file name with a space is not checked.
    expect(problems({}).has('Discount Pct')).toBe(false)
    expect(problems({ 'Discount Pct': { add: true, name: 'Discount Pct', type: 'double' } }).get('Discount Pct')).toMatch(/letters, digits and underscores/)
    expect(problems({ channel: { add: true, name: '  ', type: 'string' } }).get('channel')).toMatch(/Enter a column name/)
    expect(problems({ channel: { add: true, name: '1st', type: 'string' } }).get('channel')).toMatch(/not starting with a digit/)
    // An existing table column, case-insensitively.
    expect(problems({ channel: { add: true, name: 'AMOUNT', type: 'string' } }).get('channel')).toMatch(/already has a column named AMOUNT/)
    // Two new columns with the same name.
    const twice = problems({ channel: { add: true, name: 'extra', type: 'string' }, tags: { add: true, name: 'Extra', type: null } })
    expect(twice.get('channel')).toMatch(/Two new columns/)
    expect(twice.get('tags')).toMatch(/Two new columns/)
    // Types: v3 only types on a v2 table, and unknown.
    expect(problems({ channel: { add: true, name: 'channel', type: 'timestamp_ns' } }).get('channel')).toMatch(/needs Iceberg format v3/)
    expect(problems({ channel: { add: true, name: 'channel', type: 'timestamp_ns' } }, 3).has('channel')).toBe(false)
    expect(problems({ channel: { add: true, name: 'channel', type: 'unknown' } }, 3).get('channel')).toMatch(/Choose a type/)
    expect(problems({ channel: { add: true, name: 'sales_channel', type: 'string' } }).size).toBe(0)
  })

  it('sends the checked columns, with nested types as inferred', () => {
    const c = addChoicesFor(extras, {
      channel: { add: true, name: ' sales_channel ', type: 'string' },
      'Discount Pct': { add: false, name: 'discount', type: 'double' },
      tags: { add: true, name: 'tags', type: null },
    })
    expect(toAddColumns(extras, c)).toEqual([
      { file: 'channel', name: 'sales_channel', type: 'string' },
      { file: 'tags', name: 'tags', type: tags },
    ])
  })
})
