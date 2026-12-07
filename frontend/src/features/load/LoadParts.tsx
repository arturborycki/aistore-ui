import { useId, useRef, useState, type ReactNode } from 'react'
import { CircleAlert, FileUp, TriangleAlert, X } from 'lucide-react'
import { Button } from '@/components/ui/button'
import { Input, Label } from '@/components/ui/input'
import { Checkbox } from '@/components/ui/switch'
import { TagInput } from '@/components/ui/tag-input'
import { cn } from '@/lib/cn'
import { formatBytes, formatNumber } from '@/lib/format'
import { acceptFor, formatOfName, type CsvOptions, type LoadCapabilities, type LoadFailure, type LoadFormat, type LoadResult, type LoadWarning } from '@/lib/load'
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
          Drop a {caps.formats.map((f) => (f === 'csv' ? 'CSV (or .csv.gz)' : 'Parquet')).join(' or ')} file here, or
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
                  {f === 'csv' ? 'CSV' : 'Parquet'}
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
      {unsupported && <Notice tone="danger">Loading {format} files is turned off on this server.</Notice>}
    </div>
  )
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
          <li key={i} className={cn('flex items-start gap-2', w.blocking ? 'text-danger' : 'text-warning')}>
            <TriangleAlert className="mt-0.5 size-3.5 shrink-0" aria-hidden />
            <span className="min-w-0 break-words">
              {w.blocking && <span className="sr-only">Blocking: </span>}
              {w.column && <span className="font-mono">{w.column}: </span>}
              {w.message}
            </span>
          </li>
        ))}
      </ul>
    </div>
  )
}

/** The sample rows the preview returned (CSV: as written; nulls marked). */
export function SampleRows({ columns, rows, caption }: { columns: string[]; rows: (string | null)[][]; caption: string }) {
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
                const v = r[j]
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
      {failure.rowErrors.length > 0 && (
        <div className="max-h-64 overflow-auto rounded-[var(--radius-control)] border border-border bg-bg">
          <table className="w-full border-collapse text-[12px]">
            <caption className="sr-only">Rejected rows</caption>
            <thead className="sticky top-0 bg-bg-subtle">
              <tr className="border-b border-border text-left text-muted">
                <th scope="col" className="h-7 px-2.5 font-medium">Line</th>
                <th scope="col" className="px-2.5 font-medium">Row</th>
                <th scope="col" className="px-2.5 font-medium">Column</th>
                <th scope="col" className="px-2.5 font-medium">Problem</th>
              </tr>
            </thead>
            <tbody>
              {failure.rowErrors.map((e, i) => (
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
      )}
      {actions && <div className="flex flex-wrap items-center justify-end gap-2">{actions}</div>}
    </div>
  )
}

export function resultSummary(r: LoadResult): string {
  return `${formatNumber(r.rows)} rows · ${formatNumber(r.dataFiles)} data file${r.dataFiles === 1 ? '' : 's'} · snapshot ${String(r.snapshotId)}`
}
