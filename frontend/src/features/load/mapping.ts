/**
 * State logic of the two load flows, kept free of React so it can be tested:
 * the schema of a new table prefilled from the inferred file schema (and the
 * mapping back to file columns after the user renamed or removed some), and
 * the mapping step of an append, and the new columns an append may add.
 */
import type { IcebergType, NestedField, Schema } from '@/lib/iceberg'
import { v3LoadKind, type AddColumn, type ColumnMapping, type ExtraColumn, type GeoEncoding, type LoadFormat, type LoadWarning } from '@/lib/load'
import { baseType, minFormatVersion, newUid, typeText, validPrimitive, type EField, type EType } from '@/lib/schemaModel'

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

/** The plan mapping for a new table: every column reads its file column, columns the user added are null. Geometry columns carry their encoding (by field uid). */
export function createMapping(fields: EField[], origin: Map<string, string>, encodings: Record<string, GeoEncoding> = {}): ColumnMapping[] {
  return fields.map((f) => withEncoding({ table: f.name.trim(), file: origin.get(f.uid) ?? '' }, f.type.kind === 'primitive' ? f.type.name : undefined, encodings[f.uid]))
}

/** Adds a geometry encoding to a mapping entry that reads a file column into a geometry or geography column. */
function withEncoding(m: ColumnMapping, type: IcebergType | undefined, enc: GeoEncoding | undefined): ColumnMapping {
  const k = v3LoadKind(type)
  return enc && m.file && (k === 'geometry' || k === 'geography') ? { ...m, encoding: enc } : m
}

// ---------------------------------------------------------------- v3 types (variant, geometry, geography)

/** Whether the encoding choice applies: text formats, or a Parquet string column (WKB bytes need none). */
export function needsEncoding(format: LoadFormat, fileType: IcebergType | undefined): boolean {
  return format !== 'parquet' || fileType === 'string'
}

/** How values of a file column become values of a variant, geometry or geography column (null for other types). */
export function v3Hint(type: IcebergType | undefined, format: LoadFormat, fileType?: IcebergType): string | null {
  const k = v3LoadKind(type)
  if (!k) return null
  if (k === 'variant') {
    if (format === 'ndjson') return 'Each JSON value is stored as a variant value.'
    if (format === 'parquet') return fileType === 'variant' ? 'Variant values are copied.' : 'Text is read as JSON: objects, arrays, numbers, true/false and "quoted" text. Text that is not valid JSON fails the load.'
    return 'Values are read as JSON: objects, arrays, numbers, true/false and "quoted" text. Other text fails the row.'
  }
  const params = typeof type === 'string' ? /\((.*)\)/.exec(type)?.[1] : undefined
  const crs = params ? (k === 'geography' ? `The column's CRS and edges (${params}) apply` : `The column's CRS (${params}) applies`) : `The column's default CRS (OGC:CRS84) applies`
  if (format === 'parquet' && fileType !== 'string') {
    const copy = fileType === 'binary' ? 'Bytes are read as WKB; a value that is not WKB fails the load.' : 'WKB values are checked and copied.'
    return `${copy} ${crs}; values are not reprojected.`
  }
  // How values are read (the server's hint notes say the same).
  let read = 'Text is read as WKT, hexadecimal WKB or GeoJSON; a value that does not parse fails the load.'
  if (format === 'ndjson') {
    read =
      typeof fileType === 'object' && fileType?.type === 'struct'
        ? 'Objects are read as GeoJSON geometries. A row whose object is not a geometry fails the load.'
        : 'Text is read as WKT or hexadecimal WKB; a value that does not parse fails the load.'
  }
  return `${read} Stored as WKB. ${crs}; values are not reprojected.`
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

/** Table column → geometry encoding. */
export type EncodingChoice = Record<string, GeoEncoding>

export function toPlanMapping(tableFields: NestedField[], choice: MappingChoice, encodings: EncodingChoice = {}): ColumnMapping[] {
  return tableFields.map((f) => withEncoding({ table: f.name, file: choice[f.name] ?? '' }, f.type, encodings[f.name]))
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
  /** why the server cannot load a column of this type (variant, geometry, geography), or null */
  typeProblem?: (t: IcebergType) => string | null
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
    const unsupported = file ? args.typeProblem?.(f.type) : null
    if (unsupported) notes.push({ column: f.name, message: unsupported, blocking: true })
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

// ---------------------------------------------------------------- add new columns (Phase 2, "addColumns")

/** The user's choice for one file column the table does not have. */
export interface AddColumnChoice {
  add: boolean
  name: string
  /** the chosen primitive type; null for a nested type, which is added as inferred */
  type: string | null
}

/** File column → choice. */
export type AddColumnChoices = Record<string, AddColumnChoice>

/** Not added, named like the file column, typed as inferred. */
export function initialAddChoice(extra: ExtraColumn): AddColumnChoice {
  return { add: false, name: extra.file, type: typeof extra.type === 'string' ? extra.type : null }
}

/** The choice for each extra column; columns the user has not touched get the defaults. */
export function addChoicesFor(extras: ExtraColumn[], edited: AddColumnChoices): AddColumnChoices {
  const out: AddColumnChoices = {}
  for (const x of extras) out[x.file] = edited[x.file] ?? initialAddChoice(x)
  return out
}

/** A plain identifier, which every engine accepts without quoting. */
export const COLUMN_NAME_RE = /^[A-Za-z_][A-Za-z0-9_]*$/

/**
 * Problems of the columns to add, by file column: a name that is empty, not
 * an identifier, already a table column (case-insensitively, as engines
 * resolve names) or given twice, and a type the table's format version does
 * not have. Unchecked columns are not checked.
 */
export function addColumnProblems(args: { extras: ExtraColumn[]; choices: AddColumnChoices; tableFields: NestedField[]; formatVersion: number }): Map<string, string> {
  const { extras, choices, tableFields, formatVersion } = args
  const out = new Map<string, string>()
  const existing = new Set(tableFields.map((f) => f.name.toLowerCase()))
  const names = new Map<string, number>()
  const checked = extras.filter((x) => choices[x.file]?.add)
  for (const x of checked) {
    const k = choices[x.file].name.trim().toLowerCase()
    names.set(k, (names.get(k) ?? 0) + 1)
  }
  for (const x of checked) {
    const c = choices[x.file]
    const name = c.name.trim()
    let problem: string | null = null
    if (!name) problem = 'Enter a column name'
    else if (!COLUMN_NAME_RE.test(name)) problem = 'Use letters, digits and underscores, not starting with a digit'
    else if (existing.has(name.toLowerCase())) problem = `The table already has a column named ${name}`
    else if ((names.get(name.toLowerCase()) ?? 0) > 1) problem = `Two new columns are named ${name}`
    else if (c.type != null) problem = addTypeProblem(c.type, formatVersion)
    if (problem) out.set(x.file, problem)
  }
  return out
}

function addTypeProblem(t: string, formatVersion: number): string | null {
  const e = validPrimitive(t)
  if (e) return e
  if (minFormatVersion(t) > formatVersion) return `${baseType(t)} needs Iceberg format v3 (this table is v${formatVersion})`
  if (baseType(t) === 'unknown') return 'Choose a type: a column of type unknown cannot hold data'
  return null
}

/** The plan's addColumns: the checked columns, nested types as inferred. */
export function toAddColumns(extras: ExtraColumn[], choices: AddColumnChoices): AddColumn[] {
  return extras
    .filter((x) => choices[x.file]?.add)
    .map((x) => {
      const c = choices[x.file]
      return { file: x.file, name: c.name.trim(), type: c.type ?? x.type }
    })
}
