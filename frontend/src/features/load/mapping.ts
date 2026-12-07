/**
 * State logic of the two load flows, kept free of React so it can be tested:
 * the schema of a new table prefilled from the inferred file schema (and the
 * mapping back to file columns after the user renamed or removed some), and
 * the mapping step of an append.
 */
import type { IcebergType, NestedField, Schema } from '@/lib/iceberg'
import type { ColumnMapping, LoadFormat, LoadWarning } from '@/lib/load'
import { newUid, typeText, type EField, type EType } from '@/lib/schemaModel'

// ---------------------------------------------------------------- create from a file

/** An Iceberg type as an editable type without field ids (the new table assigns them). */
function freshType(t: IcebergType): EType {
  if (typeof t === 'string') return { kind: 'primitive', name: t }
  switch (t.type) {
    case 'struct':
      return { kind: 'struct', fields: t.fields.map(freshField) }
    case 'list':
      return { kind: 'list', element: freshType(t.element), elementRequired: t['element-required'] }
    case 'map':
      return { kind: 'map', key: freshType(t.key), value: freshType(t.value), valueRequired: t['value-required'] }
  }
}

function freshField(f: NestedField): EField {
  const out: EField = { uid: newUid(), name: f.name, type: freshType(f.type), required: f.required }
  if (f.doc) out.doc = f.doc
  return out
}

/** The schema of a new table being made from a file. */
export interface FileSchemaState {
  fields: EField[]
  /** top-level field uid → the file column it reads */
  origin: Map<string, string>
  /** file column → the type text inferred for it last time */
  inferred: Map<string, string>
}

/** The editable schema for a freshly inferred file schema. */
export function schemaFromInferred(schema: Schema): FileSchemaState {
  const fields: EField[] = []
  const origin = new Map<string, string>()
  const inferred = new Map<string, string>()
  for (const f of schema.fields) {
    const e = freshField(f)
    fields.push(e)
    origin.set(e.uid, f.name)
    inferred.set(f.name, typeText(e.type))
  }
  return { fields, origin, inferred }
}

/**
 * Applies a new inference (e.g. after a CSV option changed) to the schema the
 * user is editing. For each file column that was there before, the user's
 * name, required flag and description stay; the type follows the new
 * inference unless the user had changed it. Columns the user removed stay
 * removed, columns the user added stay at the end, and new file columns are
 * added. When no file column is shared with the previous inference (another
 * file or delimiter), the schema starts over.
 */
export function mergeInferred(prev: FileSchemaState | null, schema: Schema): FileSchemaState {
  const next = schemaFromInferred(schema)
  if (!prev) return next
  const shared = schema.fields.some((f) => prev.inferred.has(f.name))
  if (!shared) return next

  const byColumn = new Map<string, EField>()
  for (const f of prev.fields) {
    const col = prev.origin.get(f.uid)
    if (col != null) byColumn.set(col, f)
  }
  const fields: EField[] = []
  const origin = new Map<string, string>()
  for (const nf of next.fields) {
    const col = next.origin.get(nf.uid)!
    const old = byColumn.get(col)
    if (prev.inferred.has(col) && !old) continue // removed by the user
    if (!old) {
      fields.push(nf)
      origin.set(nf.uid, col)
      continue
    }
    const userTyped = typeText(old.type) !== prev.inferred.get(col)
    const kept: EField = { ...old, type: userTyped ? old.type : nf.type }
    fields.push(kept)
    origin.set(kept.uid, col)
  }
  for (const f of prev.fields) if (!prev.origin.has(f.uid)) fields.push(f)
  return { fields, origin, inferred: next.inferred }
}

/** The plan mapping for a new table: every column reads its file column, columns the user added are null. */
export function createMapping(fields: EField[], origin: Map<string, string>): ColumnMapping[] {
  return fields.map((f) => ({ table: f.name.trim(), file: origin.get(f.uid) ?? '' }))
}

// ---------------------------------------------------------------- append

/** Table column → file column ("" = none, null). */
export type MappingChoice = Record<string, string>

/** The starting mapping: the server's proposal, or a case-insensitive match by name. */
export function initialMapping(tableFields: NestedField[], fileColumns: string[], proposed?: ColumnMapping[] | null): MappingChoice {
  const out: MappingChoice = {}
  const files = new Set(fileColumns)
  const byLower = new Map<string, string>()
  for (const c of fileColumns) if (!byLower.has(c.toLowerCase())) byLower.set(c.toLowerCase(), c)
  for (const f of tableFields) {
    const p = proposed?.find((m) => m.table === f.name)
    out[f.name] = p ? (p.file && files.has(p.file) ? p.file : '') : (byLower.get(f.name.toLowerCase()) ?? '')
  }
  return out
}

export function toPlanMapping(tableFields: NestedField[], choice: MappingChoice): ColumnMapping[] {
  return tableFields.map((f) => ({ table: f.name, file: choice[f.name] ?? '' }))
}

/** Widenings the load performs without loss (§3.2). */
function safeConversion(from: string, to: string): boolean {
  if (from === to) return true
  if (from === 'int' && to === 'long') return true
  if (from === 'float' && to === 'double') return true
  if (from === 'date' && (to === 'timestamp' || to === 'timestamptz' || to === 'timestamp_ns' || to === 'timestamptz_ns')) return true
  const a = /^decimal\((\d+),\s*(\d+)\)$/.exec(from)
  const b = /^decimal\((\d+),\s*(\d+)\)$/.exec(to)
  if (a && b) return a[2] === b[2] && Number(b[1]) >= Number(a[1])
  return false
}

const typeLabel = (t: IcebergType | undefined) => (t == null ? '' : typeof t === 'string' ? t : t.type)

export interface MappingRow {
  column: string
  type: IcebergType
  required: boolean
  /** the chosen file column, "" for none */
  file: string
  fileType?: IcebergType
  /** differs from the server's proposal */
  changed: boolean
  notes: LoadWarning[]
}

export interface MappingView {
  rows: MappingRow[]
  /** file columns no table column reads */
  ignored: string[]
  /** problems not tied to one table column */
  general: LoadWarning[]
  blocking: boolean
}

/**
 * The mapping step: each table column with its file column and the problems
 * that apply. The server checked the proposed mapping (problems); a column
 * the user changed is checked here instead, since the preview does not take
 * a mapping: a required column without a file column blocks the load, and
 * for Parquet a type that is not a safe widening is pointed out (the server
 * checks it when the load runs). CSV values are parsed into the table's
 * types, so bad values surface as row errors.
 */
export function mappingView(args: {
  tableSchema: Schema
  fileSchema?: Schema
  columns: string[]
  choice: MappingChoice
  proposed?: ColumnMapping[] | null
  problems?: LoadWarning[] | null
  format: LoadFormat
}): MappingView {
  const { tableSchema, fileSchema, columns, choice, proposed, format } = args
  const fileTypes = new Map((fileSchema?.fields ?? []).map((f) => [f.name, f.type]))
  const proposal = initialMapping(tableSchema.fields, columns, proposed)
  const tableNames = new Set(tableSchema.fields.map((f) => f.name))
  const problems = args.problems ?? []

  const rows: MappingRow[] = tableSchema.fields.map((f) => {
    const file = choice[f.name] ?? ''
    const changed = file !== proposal[f.name]
    const notes: LoadWarning[] = changed ? [] : problems.filter((p) => p.column === f.name)
    if (f.required && !file && !notes.some((n) => n.blocking)) {
      notes.push({ column: f.name, message: `${f.name} is required, so it needs a file column`, blocking: true })
    }
    const fileType = file ? fileTypes.get(file) : undefined
    if (changed && file && format === 'parquet' && fileType != null) {
      const from = typeLabel(fileType)
      const to = typeLabel(f.type)
      if (typeof fileType !== 'string' || typeof f.type !== 'string' ? from !== to : !safeConversion(fileType, f.type)) {
        notes.push({ column: f.name, message: `${from} → ${to} is not a widening; the load fails if a value does not convert` })
      }
    }
    return { column: f.name, type: f.type, required: f.required, file, fileType, changed, notes }
  })
  const used = new Set(Object.values(choice).filter(Boolean))
  const ignored = columns.filter((c) => !used.has(c))
  const general = problems.filter((p) => !p.column || !tableNames.has(p.column))
  const blocking = general.some((p) => p.blocking) || rows.some((r) => r.notes.some((n) => n.blocking))
  return { rows, ignored, general, blocking }
}
