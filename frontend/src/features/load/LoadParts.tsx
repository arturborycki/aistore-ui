import { useId, useRef, useState, type ReactNode } from 'react'
import { CircleAlert, CircleCheck, FileUp, TriangleAlert, X } from 'lucide-react'
import { Button } from '@/components/ui/button'
import { Input, Label } from '@/components/ui/input'
import { Checkbox } from '@/components/ui/switch'
import { TagInput } from '@/components/ui/tag-input'
import { cn } from '@/lib/cn'
import { formatBytes, formatNumber } from '@/lib/format'
import { acceptFor, formatLabel, formatOfName, GEO_ENCODINGS, messageWithoutColumn, shreddingSummary, shreddingText, type CsvOptions, type GeoEncoding, type LoadCapabilities, type LoadFailure, type LoadFormat, type LoadPlan, type LoadResult, type LoadWarning, type PreviewCell, type RowError, type XlsxOptions } from '@/lib/load'
import type { UploadState } from './useLoad'

const selectCls = 'h-8 rounded-[var(--radius-control)] border border-border-control bg-bg px-2 text-[13px] disabled:opacity-60'

// ---------------------------------------------------------------- file

/**
 * Picks the file: a "Choose file" button (keyboard) or drag and drop onto the
 * zone. Shows the chosen file with its size and format; the format follows
 * the file name and can be changed.
 */
export function FilePicker({
  caps,
  file,
  format,
  onFile,
  onFormat,
  disabled,
}: {
  caps: LoadCapabilities
  file: File | null
  format: LoadFormat | null
  onFile: (f: File | null, format: LoadFormat | null) => void
  onFormat: (f: LoadFormat) => void
  disabled?: boolean
}) {
  const input = useRef<HTMLInputElement>(null)
  const [over, setOver] = useState(false)
  const formatId = useId()
  const pick = (f: File | undefined) => {
    if (!f) return
    const guess = formatOfName(f.name)
    onFile(f, guess && caps.formats.includes(guess) ? guess : (caps.formats[0] as LoadFormat | undefined) ?? null)
  }
  const tooLarge = !!file && caps.maxBytes > 0 && file.size > caps.maxBytes
  const unsupported = !!file && !!format && !caps.formats.includes(format)
  return (
    <div className="flex flex-col gap-2">
      <div
        className={cn(
          'flex flex-col items-center justify-center gap-2 rounded-[var(--radius-card)] border border-dashed border-border-control px-4 py-6 text-center transition-colors',
          over && 'border-accent bg-accent-subtle',
          disabled && 'opacity-60',
        )}
        onDragOver={(e) => {
          if (disabled) return
          e.preventDefault()
          e.dataTransfer.dropEffect = 'copy'
          setOver(true)
        }}
        onDragLeave={() => setOver(false)}
        onDrop={(e) => {
          e.preventDefault()
          setOver(false)
          if (!disabled) pick(e.dataTransfer.files?.[0])
        }}
      >
        <FileUp className="size-6 text-subtle" aria-hidden />
        <p className="text-[12.5px] text-muted">
          Drop {dropText(caps.formats)} file here, or
        </p>
        <Button size="sm" variant="outline" onClick={() => input.current?.click()} disabled={disabled}>
          Choose file…
        </Button>
        <input
          ref={input}
          type="file"
          className="sr-only"
          tabIndex={-1}
          aria-label="File to load"
          accept={acceptFor(caps)}
          disabled={disabled}
          onChange={(e) => {
            pick(e.target.files?.[0])
            e.target.value = ''
          }}
        />
        {caps.maxBytes > 0 && <p className="text-[11.5px] text-subtle">Up to {formatBytes(caps.maxBytes)}. Larger loads belong in Spark, Trino or PyIceberg.</p>}
      </div>
      {file && (
        <div className="flex flex-wrap items-center gap-3 rounded-[var(--radius-control)] bg-surface px-3 py-2 text-[12.5px]">
          <span className="min-w-0 truncate font-mono" title={file.name}>
            {file.name}
          </span>
          <span className="tabular text-muted">{formatBytes(file.size)}</span>
          <span className="flex items-center gap-1.5">
            <Label htmlFor={formatId} className="text-muted">
              Format
            </Label>
            <select id={formatId} className={cn(selectCls, 'h-7 text-[12px]')} value={format ?? ''} disabled={disabled} onChange={(e) => onFormat(e.target.value as LoadFormat)}>
              {caps.formats.map((f) => (
                <option key={f} value={f}>
                  {f === 'ndjson' ? 'NDJSON (JSON lines)' : f === 'xlsx' ? 'Excel (.xlsx)' : formatLabel(f)}
                </option>
              ))}
            </select>
          </span>
          <Button size="icon-sm" variant="ghost" className="ml-auto" aria-label="Remove file" disabled={disabled} onClick={() => onFile(null, null)}>
            <X />
          </Button>
        </div>
      )}
      {tooLarge && <Notice tone="danger">This file is larger than the server accepts ({formatBytes(caps.maxBytes)}).</Notice>}
      {unsupported && <Notice tone="danger">Loading {formatLabel(format)} files is turned off on this server.</Notice>}
    </div>
  )
}

/** "a CSV (or .csv.gz), Parquet or NDJSON (.ndjson, .jsonl)" */
function dropText(formats: string[]): string {
  const names = formats.map((f) => (f === 'csv' ? 'CSV (or .csv.gz)' : f === 'ndjson' ? 'NDJSON (.ndjson, .jsonl, or gzipped)' : f === 'xlsx' ? 'Excel (.xlsx)' : formatLabel(f)))
  const list = names.length > 1 ? `${names.slice(0, -1).join(', ')} or ${names[names.length - 1]}` : (names[0] ?? '')
  return `a ${list}`
}

// ---------------------------------------------------------------- CSV options

const DELIMITERS: { value: string; label: string }[] = [
  { value: ',', label: 'Comma ( , )' },
  { value: ';', label: 'Semicolon ( ; )' },
  { value: '\t', label: 'Tab' },
  { value: '|', label: 'Pipe ( | )' },
]

/** The user's CSV settings as the form edits them. */
export interface CsvForm {
  delimiter: string
  quote: string
  header: boolean
  emptyIsNull: boolean
  nullMarkers: string[]
  trimSpace: boolean
  dateFormat: string
  timestampFormat: string
}

export const DEFAULT_CSV: CsvForm = { delimiter: ',', quote: '"', header: true, emptyIsNull: true, nullMarkers: ['\\N'], trimSpace: false, dateFormat: '', timestampFormat: '' }

/** The CSV form for the delimiter a file name suggests (.tsv: tab). */
export function csvFormFor(name: string | undefined): CsvForm {
  return /\.tsv(\.gz)?$/i.test(name ?? '') ? { ...DEFAULT_CSV, delimiter: '\t' } : DEFAULT_CSV
}

/** The options sent to the server; defaults are left out. */
export function toCsvOptions(f: CsvForm): CsvOptions {
  const o: CsvOptions = {}
  if (f.delimiter !== ',') o.delimiter = f.delimiter
  if (f.quote && f.quote !== '"') o.quote = f.quote
  if (!f.header) o.header = false
  const markers = [...(f.emptyIsNull ? [''] : []), ...f.nullMarkers]
  if (markers.length !== 2 || markers[0] !== '' || markers[1] !== '\\N') o.nullMarkers = markers
  if (f.trimSpace) o.trimSpace = true
  if (f.dateFormat.trim()) o.dateFormat = f.dateFormat.trim()
  if (f.timestampFormat.trim()) o.timestampFormat = f.timestampFormat.trim()
  return o
}

export function CsvOptionsPanel({ value, onChange, disabled }: { value: CsvForm; onChange: (v: CsvForm) => void; disabled?: boolean }) {
  const id = useId()
  const set = <K extends keyof CsvForm>(k: K, v: CsvForm[K]) => onChange({ ...value, [k]: v })
  return (
    <fieldset className="grid gap-3 sm:grid-cols-2 xl:grid-cols-4" disabled={disabled}>
      <legend className="sr-only">CSV options</legend>
      <div className="flex flex-col gap-1.5">
        <Label htmlFor={`${id}-d`}>Delimiter</Label>
        <select id={`${id}-d`} className={selectCls} value={value.delimiter} onChange={(e) => set('delimiter', e.target.value)}>
          {DELIMITERS.map((d) => (
            <option key={d.label} value={d.value}>
              {d.label}
            </option>
          ))}
        </select>
      </div>
      <div className="flex flex-col gap-1.5">
        <Label htmlFor={`${id}-q`}>Quote character</Label>
        <Input id={`${id}-q`} value={value.quote} maxLength={1} onChange={(e) => set('quote', e.target.value)} className="w-20 font-mono" spellCheck={false} />
      </div>
      <div className="flex flex-col gap-1.5">
        <Label htmlFor={`${id}-df`}>Date format</Label>
        <Input id={`${id}-df`} value={value.dateFormat} onChange={(e) => set('dateFormat', e.target.value)} placeholder="ISO 8601 (2006-01-02)" className="font-mono text-[12px]" spellCheck={false} aria-describedby={`${id}-fmt`} />
      </div>
      <div className="flex flex-col gap-1.5">
        <Label htmlFor={`${id}-tf`}>Timestamp format</Label>
        <Input id={`${id}-tf`} value={value.timestampFormat} onChange={(e) => set('timestampFormat', e.target.value)} placeholder="ISO 8601" className="font-mono text-[12px]" spellCheck={false} aria-describedby={`${id}-fmt`} />
      </div>
      <div className="flex flex-col gap-1.5 sm:col-span-2">
        <span className="text-[12px] font-medium" id={`${id}-nl`}>
          Null markers
        </span>
        <TagInput value={value.nullMarkers} onChange={(v) => set('nullMarkers', v)} label="Add a null marker" placeholder="e.g. NULL" disabled={disabled} />
      </div>
      <div className="flex flex-col justify-end gap-2 sm:col-span-2">
        <CheckRow id={`${id}-h`} checked={value.header} onChange={(v) => set('header', v)} label="First row is a header" />
        <CheckRow id={`${id}-e`} checked={value.emptyIsNull} onChange={(v) => set('emptyIsNull', v)} label="Empty fields are null" />
        <CheckRow id={`${id}-t`} checked={value.trimSpace} onChange={(v) => set('trimSpace', v)} label="Trim spaces around values" />
      </div>
      <p id={`${id}-fmt`} className="text-[11.5px] text-subtle sm:col-span-2 xl:col-span-4">
        Formats use Go layouts, e.g. <span className="font-mono">02/01/2006</span> or <span className="font-mono">2006-01-02 15:04:05</span>. UTF-8 only. Changing an option infers the types again; your names and type changes are kept.
      </p>
    </fieldset>
  )
}

// ---------------------------------------------------------------- Excel options

/** The user's Excel settings as the form edits them ("" = the first sheet). */
export interface XlsxForm {
  sheet: string
  header: boolean
  errorsAsNull: boolean
}

export const DEFAULT_XLSX: XlsxForm = { sheet: '', header: true, errorsAsNull: false }

/** The options sent to the server; defaults are left out. */
export function toXlsxOptions(f: XlsxForm): XlsxOptions {
  const o: XlsxOptions = {}
  if (f.sheet) o.sheet = f.sheet
  if (!f.header) o.header = false
  if (f.errorsAsNull) o.errorsAsNull = true
  return o
}

/**
 * Excel settings: the sheet (when the workbook has more than one, from the
 * preview), the header row, and what error cells become.
 */
export function XlsxOptionsPanel({ value, onChange, sheets, disabled }: { value: XlsxForm; onChange: (v: XlsxForm) => void; sheets?: string[] | null; disabled?: boolean }) {
  const id = useId()
  const set = <K extends keyof XlsxForm>(k: K, v: XlsxForm[K]) => onChange({ ...value, [k]: v })
  return (
    <fieldset className="grid gap-3 sm:grid-cols-2" disabled={disabled}>
      <legend className="sr-only">Excel options</legend>
      {sheets && sheets.length > 1 && (
        <div className="flex flex-col gap-1.5">
          <Label htmlFor={`${id}-s`}>Sheet</Label>
          <select id={`${id}-s`} className={selectCls} value={value.sheet || sheets[0]} onChange={(e) => set('sheet', e.target.value === sheets[0] ? '' : e.target.value)}>
            {sheets.map((s) => (
              <option key={s} value={s}>
                {s}
              </option>
            ))}
          </select>
        </div>
      )}
      <div className="flex flex-col justify-end gap-2">
        <CheckRow id={`${id}-h`} checked={value.header} onChange={(v) => set('header', v)} label="First row with values is a header" />
        <CheckRow id={`${id}-e`} checked={value.errorsAsNull} onChange={(v) => set('errorsAsNull', v)} label="Load error cells (#N/A, #DIV/0!…) as null" />
      </div>
      <p className="text-[11.5px] text-subtle sm:col-span-2">
        Cells are read as Excel saved them: cells formatted as dates become dates, formulas their last calculated result. Empty rows are skipped; a merged range keeps its value in its first cell.
      </p>
    </fieldset>
  )
}

function CheckRow({ id, checked, onChange, label }: { id: string; checked: boolean; onChange: (v: boolean) => void; label: string }) {
  return (
    <span className="flex items-center gap-2">
      <Checkbox id={id} checked={checked} onCheckedChange={onChange} />
      <label htmlFor={id} className="text-[12.5px]">
        {label}
      </label>
    </span>
  )
}

// ---------------------------------------------------------------- skip bad rows

/** The "skip rows with bad values" option as the form edits it. */
export interface SkipForm {
  skip: boolean
  /** most rows to skip, as typed */
  max: string
}

export const DEFAULT_SKIP: SkipForm = { skip: false, max: '1000' }

/** Why the option cannot be sent as it is, or null. */
export function skipProblem(f: SkipForm): string | null {
  if (!f.skip) return null
  const t = f.max.trim()
  const n = Number(t)
  return /^\d+$/.test(t) && Number.isSafeInteger(n) && n >= 1 ? null : 'Enter how many rows may be skipped: a whole number, 1 or more'
}

/** The plan fields of the option (none while it is off). */
export function skipPlan(f: SkipForm): Pick<LoadPlan, 'skipBadRows' | 'maxSkippedRows'> {
  return f.skip ? { skipBadRows: true, maxSkippedRows: Number(f.max.trim()) } : {}
}

/**
 * "Skip rows with bad values (up to N)" (feature "skipBadRows"). Off by
 * default: a bad value fails the whole load (DATA_LOADING §12.4).
 */
export function SkipBadRowsOption({ value, onChange, disabled }: { value: SkipForm; onChange: (v: SkipForm) => void; disabled?: boolean }) {
  const id = useId()
  const problem = skipProblem(value)
  return (
    <div className="flex flex-col gap-1">
      <div className="flex flex-wrap items-center gap-2 text-[12.5px]">
        <Checkbox id={`${id}-c`} checked={value.skip} disabled={disabled} onCheckedChange={(v) => onChange({ ...value, skip: v })} />
        <label htmlFor={`${id}-c`}>Skip rows with bad values</label>
        <span className="flex items-center gap-1.5 text-muted">
          (up to
          <Input
            type="number"
            inputMode="numeric"
            min={1}
            step={1}
            aria-label="Most rows to skip"
            aria-invalid={!!problem}
            aria-describedby={`${id}-h`}
            value={value.max}
            disabled={disabled || !value.skip}
            onChange={(e) => onChange({ ...value, max: e.target.value })}
            className="h-7 w-24 font-mono text-[12px]"
          />
          rows)
        </span>
      </div>
      <p id={`${id}-h`} className={cn('text-[11.5px]', problem ? 'text-danger' : 'text-subtle')}>
        {problem ?? 'Rows with a value that does not convert are left out and listed after the load; one more than this fails it. A damaged file still fails.'}
      </p>
    </div>
  )
}

/**
 * "Shred variant columns" (feature "variantShredding", Plan.shredVariants).
 * Off by default: AIStor's own engine and older readers may not read
 * shredded files (DATA_LOADING §16). Shown only when the load writes a
 * variant column.
 */
export function ShredVariantsOption({ value, onChange, disabled }: { value: boolean; onChange: (v: boolean) => void; disabled?: boolean }) {
  const id = useId()
  return (
    <div className="flex flex-col gap-1.5">
      <div className="flex items-center gap-2 text-[12.5px]">
        <Checkbox id={`${id}-c`} checked={value} disabled={disabled} onCheckedChange={onChange} aria-describedby={`${id}-h ${id}-r`} />
        <label htmlFor={`${id}-c`}>
          Shred variant columns <span className="text-muted">(store common fields as typed columns)</span>
        </label>
      </div>
      <p id={`${id}-h`} className="text-[11.5px] text-subtle">
        Stores common fields of the values (such as <span className="font-mono">attributes.population</span>) as typed Parquet columns too, so engines can filter on them without decoding every value. Worth it for
        large loads that you query by those fields. Applies to this load only; the table&apos;s <span className="font-mono">write.parquet.shred-variants</span> property is not used or changed. Values that hold
        an empty array (<span className="font-mono">[]</span>) cannot be shredded yet: such a load is refused and nothing is written.
      </p>
      <p id={`${id}-r`} className={cn('flex items-start gap-1.5 text-[11.5px]', value ? 'rounded-[var(--radius-control)] bg-warning-subtle px-2 py-1.5 text-warning' : 'text-subtle')}>
        {value && <TriangleAlert className="mt-0.5 size-3.5 shrink-0" aria-hidden />}
        <span>
          Not every reader can read shredded files: AIStor&apos;s own preview and older engine versions may fail or show wrong values. Check the engines that read this table first. Leave it off if unsure; unshredded
          files work with every v3 reader.
        </span>
      </p>
      <details className="text-[11.5px] text-subtle">
        <summary className="cursor-pointer select-none">How fields are chosen</summary>
        <p className="mt-1">
          Each data file is looked at on its own, from its first 1,000 rows. An object field found in at least 10% of those values, always with one type, gets a typed column; nested objects and arrays are handled
          the same way, up to 300 fields per object. A file whose values mix kinds (such as objects and arrays) is not shredded, and values that do not fit stay in the variant&apos;s own column, so every value reads
          back the same. After the load, the result lists the fields stored as typed columns.
        </p>
      </details>
    </div>
  )
}

// ---------------------------------------------------------------- geometry encoding

/** How a file column's text holds geometries (ColumnMapping.encoding). */
export function GeoEncodingSelect({ label, value, onChange, disabled }: { label: string; value: GeoEncoding; onChange: (v: GeoEncoding) => void; disabled?: boolean }) {
  return (
    <select
      aria-label={label}
      title="How the file writes geometries: Detect reads GeoJSON objects, hexadecimal WKB (or PostGIS EWKB) and WKT"
      value={value}
      disabled={disabled}
      onChange={(e) => onChange(e.target.value as GeoEncoding)}
      className="h-7 rounded-[var(--radius-control)] border border-border-control bg-bg px-1.5 text-[12px] disabled:opacity-60"
    >
      {GEO_ENCODINGS.map((o) => (
        <option key={o.value} value={o.value}>
          {o.label}
        </option>
      ))}
    </select>
  )
}

// ---------------------------------------------------------------- notes

export function Notice({ tone, children, className }: { tone: 'warning' | 'danger' | 'info'; children: ReactNode; className?: string }) {
  const Icon = tone === 'info' ? CircleAlert : TriangleAlert
  return (
    <div
      role={tone === 'danger' ? 'alert' : undefined}
      className={cn(
        'flex items-start gap-2 rounded-[var(--radius-control)] px-3 py-2 text-[12.5px]',
        tone === 'danger' && 'bg-danger-subtle text-danger',
        tone === 'warning' && 'bg-warning-subtle text-warning',
        tone === 'info' && 'bg-info-subtle text-info',
        className,
      )}
    >
      <Icon className="mt-0.5 size-4 shrink-0" aria-hidden />
      <div className="min-w-0 break-words">{children}</div>
    </div>
  )
}

/** Warnings (non-fatal) or problems (blocking ones in red). */
export function WarningList({ items, label }: { items: LoadWarning[] | null | undefined; label: string }) {
  if (!items?.length) return null
  return (
    <div className="flex flex-col gap-1">
      <h3 className="text-[11px] font-medium uppercase tracking-wide text-subtle">{label}</h3>
      <ul className="flex flex-col gap-1 text-[12.5px]" aria-label={label}>
        {items.map((w, i) => (
          <li key={i} className={cn('flex items-start gap-2', w.blocking ? 'text-danger' : w.hint ? 'text-muted' : 'text-warning')}>
            {w.hint ? <CircleAlert className="mt-0.5 size-3.5 shrink-0" aria-hidden /> : <TriangleAlert className="mt-0.5 size-3.5 shrink-0" aria-hidden />}
            <span className="min-w-0 break-words">
              {w.blocking && <span className="sr-only">Blocking: </span>}
              {w.column && <span className="font-mono">{w.column}: </span>}
              {messageWithoutColumn(w)}
            </span>
          </li>
        ))}
      </ul>
    </div>
  )
}

/** A preview cell as text: strings as written, other values (nested NDJSON values) as JSON. */
export function cellText(v: PreviewCell | undefined): string | null {
  if (v == null) return null
  return typeof v === 'string' ? v : JSON.stringify(v)
}

/** The sample rows the preview returned (CSV: as written; NDJSON: nested values as JSON text; nulls marked). */
export function SampleRows({ columns, rows, caption }: { columns: string[]; rows: PreviewCell[][]; caption: string }) {
  if (!rows.length) return null
  return (
    <div className="max-h-80 overflow-auto rounded-[var(--radius-card)] border border-border">
      <table className="w-full border-collapse text-[12px]">
        <caption className="sr-only">{caption}</caption>
        <thead className="sticky top-0 bg-bg-subtle">
          <tr className="border-b border-border text-left">
            {columns.map((c, i) => (
              <th key={i} scope="col" className="h-8 whitespace-nowrap px-2.5 font-mono font-medium text-muted">
                {c}
              </th>
            ))}
          </tr>
        </thead>
        <tbody>
          {rows.map((r, i) => (
            <tr key={i} className="border-b border-border last:border-0">
              {columns.map((_, j) => {
                const v = cellText(r[j])
                return (
                  <td key={j} className="max-w-64 truncate whitespace-nowrap px-2.5 py-1.5 font-mono" title={v ?? 'null'}>
                    {v == null ? <span className="text-subtle italic">null</span> : v}
                  </td>
                )
              })}
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  )
}

// ---------------------------------------------------------------- progress and result

/**
 * Bytes sent, then "Writing metadata and committing…". The bar is a
 * progressbar; the phase text is a polite live region (announced when the
 * phase changes, not on every percent).
 */
export function LoadProgress({ state, onCancel }: { state: UploadState; onCancel: () => void }) {
  const pct = state.total > 0 ? Math.min(100, Math.round((state.sent / state.total) * 100)) : 0
  const committing = state.phase === 'committing'
  return (
    <div className="flex flex-col gap-2 rounded-[var(--radius-card)] border border-border p-4">
      <div className="flex items-center justify-between gap-3 text-[12.5px]">
        <span role="status" aria-live="polite" className="font-medium">
          {committing ? 'Writing metadata and committing…' : 'Uploading and converting…'}
        </span>
        <span className="tabular text-muted">
          {formatBytes(state.sent)} of {formatBytes(state.total)}
        </span>
      </div>
      <div
        role="progressbar"
        aria-label="Bytes sent"
        aria-valuemin={0}
        aria-valuemax={100}
        aria-valuenow={committing ? 100 : pct}
        aria-valuetext={committing ? 'All bytes sent; committing' : `${pct}% sent`}
        className="h-2 overflow-hidden rounded-full bg-surface"
      >
        <div className={cn('h-full rounded-full bg-accent transition-[width] duration-150', committing && 'animate-pulse')} style={{ width: `${committing ? 100 : pct}%` }} />
      </div>
      <div className="flex items-center justify-between gap-3">
        <p className="text-[11.5px] text-subtle">Nothing is visible in the table until the commit. Cancelling leaves the table unchanged.</p>
        <Button size="sm" variant="outline" onClick={onCancel} disabled={committing}>
          Cancel load
        </Button>
      </div>
    </div>
  )
}

export function LoadFailurePanel({ failure, actions }: { failure: LoadFailure; actions?: ReactNode }) {
  return (
    <div role="alert" className="flex flex-col gap-3 rounded-[var(--radius-card)] border border-danger/40 bg-danger-subtle/40 p-4">
      <div className="flex items-start gap-2 text-danger">
        <CircleAlert className="mt-0.5 size-4 shrink-0" aria-hidden />
        <div className="min-w-0">
          <p className="text-[13px] font-semibold">{failure.title}</p>
          <p className="mt-0.5 break-words text-[12.5px]">{failure.message}</p>
        </div>
      </div>
      {failure.rowErrors.length > 0 && <RowErrorTable errors={failure.rowErrors} caption="Rejected rows" />}
      {actions && <div className="flex flex-wrap items-center justify-end gap-2">{actions}</div>}
    </div>
  )
}

/** Rows with their line, row, column and problem: rejected rows, or rows left out by "skip bad rows". */
export function RowErrorTable({ errors, caption }: { errors: RowError[]; caption: string }) {
  return (
    <div className="max-h-64 overflow-auto rounded-[var(--radius-control)] border border-border bg-bg">
      <table className="w-full border-collapse text-[12px]">
        <caption className="sr-only">{caption}</caption>
        <thead className="sticky top-0 bg-bg-subtle">
          <tr className="border-b border-border text-left text-muted">
            <th scope="col" className="h-7 px-2.5 font-medium">Line</th>
            <th scope="col" className="px-2.5 font-medium">Row</th>
            <th scope="col" className="px-2.5 font-medium">Column</th>
            <th scope="col" className="px-2.5 font-medium">Problem</th>
          </tr>
        </thead>
        <tbody>
          {errors.map((e, i) => (
            <tr key={i} className="border-b border-border last:border-0 align-top">
              <td className="px-2.5 py-1.5 tabular">{e.line ?? '—'}</td>
              <td className="px-2.5 py-1.5 tabular">{e.row ?? '—'}</td>
              <td className="px-2.5 py-1.5 font-mono">{e.column ?? '—'}</td>
              <td className="px-2.5 py-1.5 break-words">{e.message}</td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  )
}

const count = (n: number, one: string, many = `${one}s`) => `${formatNumber(n)} ${n === 1 ? one : many}`

/** One line for a toast: rows, files and snapshot, then what the Phase 2 options did. */
export function resultSummary(r: LoadResult): string {
  const parts = [count(r.rows, 'row'), count(r.dataFiles, 'data file'), `snapshot ${String(r.snapshotId)}`]
  if (r.replaced) parts.push(`${count(r.removedRows ?? 0, 'row')} removed`)
  if (r.skippedRows) parts.push(`${count(r.skippedRows, 'row')} skipped`)
  if (r.addedColumns?.length) parts.push(`${r.addedColumns.length === 1 ? 'column' : 'columns'} ${r.addedColumns.join(', ')} added`)
  for (const v of r.variants ?? []) parts.push(shreddingSummary(v))
  return parts.join(' · ')
}

/** Whether a result has more to show than its toast: skipped rows, a replace, added columns, shredding. */
export function resultHasReport(r: LoadResult): boolean {
  return !!r.skippedRows || !!r.replaced || !!r.addedColumns?.length || !!r.variants?.length
}

/**
 * A successful load and what the Phase 2 options did: the rows a replace
 * removed, the columns added, how variant columns were shredded, and the
 * rows skipped with a sample of why.
 */
export function LoadResultPanel({ result, title, actions }: { result: LoadResult; title: string; actions?: ReactNode }) {
  const skipped = result.skippedRows ?? 0
  const sample = result.skipped ?? []
  const added = result.addedColumns ?? []
  return (
    <section aria-label={title} className="flex flex-col gap-3 rounded-[var(--radius-card)] border border-success/40 bg-success-subtle/40 p-4">
      <div role="status" className="flex items-start gap-2">
        <CircleCheck className="mt-0.5 size-4 shrink-0 text-success" aria-hidden />
        <div className="min-w-0 text-[12.5px]">
          <p className="text-[13px] font-semibold">{title}</p>
          <p className="mt-0.5 tabular text-muted">{resultSummary(result)}</p>
        </div>
      </div>
      <ul className="flex flex-col gap-1 text-[12.5px]">
        {result.replaced && (
          <li>
            Replaced the table contents in one snapshot: removed {count(result.removedRows ?? 0, 'row')} ({count(result.removedFiles ?? 0, 'data file')}) and added {count(result.rows, 'row')}. Older snapshots keep the removed rows until
            they are expired.
          </li>
        )}
        {added.length > 0 && (
          <li>
            Added {added.length === 1 ? 'column' : 'columns'}{' '}
            {added.map((c, i) => (
              <span key={c}>
                {i > 0 && ', '}
                <span className="font-mono">{c}</span>
              </span>
            ))}{' '}
            to the table.
          </li>
        )}
        {(result.variants ?? []).map((v) => (
          <li key={v.column} className={cn(v.files > 0 && v.shreddedFiles === 0 && 'text-warning')}>
            Shredding of <span className="font-mono">{v.column}</span>: {shreddingText(v)}
          </li>
        ))}
        {skipped > 0 && (
          <li className="font-medium text-warning">
            {count(skipped, 'row')} skipped
            {sample.length > 0 && sample.length < skipped && <span className="font-normal text-muted"> (the first {formatNumber(sample.length)} are listed)</span>}
          </li>
        )}
      </ul>
      {skipped > 0 && sample.length > 0 && <RowErrorTable errors={sample} caption="Skipped rows" />}
      {actions && <div className="flex flex-wrap items-center justify-end gap-2">{actions}</div>}
    </section>
  )
}
