import { useEffect, useId, useMemo, useState } from 'react'
import { useQueryClient } from '@tanstack/react-query'
import { ArrowRight, TriangleAlert } from 'lucide-react'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { TypeToConfirmField } from '@/components/ui/confirm-dialog'
import { Dialog, DialogBody, DialogContent, DialogFooter } from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { Skeleton } from '@/components/ui/skeleton'
import { Checkbox } from '@/components/ui/switch'
import { useToast } from '@/components/ui/toast'
import { TypeChip } from '@/components/ui/type-chip'
import { UnsavedChangesDialog, useUnsavedChanges } from '@/components/ui/unsaved-changes'
import { cn } from '@/lib/cn'
import { formatNumber } from '@/lib/format'
import { typeLabel } from '@/lib/iceberg'
import { canLoad, describeLoadError, formatOfName, hasFeature, loadsVariant, loadTypeProblem, messageWithoutColumn, newLoadId, withoutV3Sources, unloadableKinds, v3LoadKind, type ExtraColumn, type LoadFormat, type LoadPlan, type LoadResult } from '@/lib/load'
import { namespaceLabel, type Namespace } from '@/lib/namespace'
import { qk } from '@/lib/queryKeys'
import { invalidateCluster } from '@/features/warehouses/WarehouseDialogs'
import { TypePicker } from '@/features/tables/SchemaEditor'
import {
  CsvOptionsPanel,
  csvFormFor,
  DEFAULT_XLSX,
  DEFAULT_SKIP,
  FilePicker,
  GeoEncodingSelect,
  LoadFailurePanel,
  LoadProgress,
  LoadResultPanel,
  Notice,
  resultHasReport,
  resultSummary,
  SampleRows,
  ShredVariantsOption,
  SkipBadRowsOption,
  skipPlan,
  skipProblem,
  toCsvOptions,
  toXlsxOptions,
  XlsxOptionsPanel,
  WarningList,
  type CsvForm,
  type XlsxForm,
  type SkipForm,
} from './LoadParts'
import {
  addChoicesFor,
  addColumnProblems,
  initialMapping,
  mappingView,
  needsEncoding,
  toAddColumns,
  toPlanMapping,
  v3Hint,
  type AddColumnChoice,
  type AddColumnChoices,
  type EncodingChoice,
  type MappingChoice,
} from './mapping'
import { useLoadCapabilities, useLoadPreview, useLoadUpload } from './useLoad'

const selectCls = 'h-7 w-full min-w-40 rounded-[var(--radius-control)] border border-border-control bg-bg px-1.5 font-mono text-[12px]'

type Mode = 'append' | 'replace'

/**
 * Append a file to an existing table (DATA_LOADING §3.2): pick the file,
 * check the mapping of table columns to file columns the server proposes,
 * change matches, then stream the file. Render it only while open, so each
 * opening starts afresh.
 *
 * Phase 2 options appear only when the server lists them in
 * capabilities.features: skip rows with bad values, replace all rows (behind
 * the type-the-name confirmation of a drop), and add the file's new columns
 * to the table in the same commit. A load that used them ends on a result
 * panel instead of closing, so the skipped rows stay readable.
 */
export function LoadDataDialog({
  cluster,
  wh,
  ns,
  table,
  onOpenChange,
  initialFile = null,
  initialCsv,
  initialXlsx,
  guard = true,
  onRunningChange,
  onLoaded,
}: {
  cluster: string
  wh: string
  ns: Namespace
  table: string
  onOpenChange: (open: boolean) => void
  initialFile?: File | null
  initialCsv?: CsvForm
  initialXlsx?: XlsxForm
  /** guard navigation while a load runs (off when the page guards it) */
  guard?: boolean
  onRunningChange?: (running: boolean) => void
  onLoaded?: (r: LoadResult) => void
}) {
  const caps = useLoadCapabilities()
  const canSkip = hasFeature(caps, 'skipBadRows')
  const canReplace = hasFeature(caps, 'replace')
  const canAdd = hasFeature(caps, 'addColumns')
  const canShred = hasFeature(caps, 'variantShredding')
  const qc = useQueryClient()
  const toast = useToast()
  const [file, setFile] = useState<File | null>(initialFile)
  const [format, setFormat] = useState<LoadFormat | null>(() => (initialFile ? (formatOfName(initialFile.name) ?? 'csv') : null))
  const [csv, setCsv] = useState<CsvForm>(initialCsv ?? csvFormFor(initialFile?.name))
  const [xlsx, setXlsx] = useState<XlsxForm>(initialXlsx ?? DEFAULT_XLSX)
  const [overrides, setOverrides] = useState<MappingChoice>({})
  const [encodings, setEncodings] = useState<EncodingChoice>({})
  const [notice, setNotice] = useState<string | null>(null)
  const [skip, setSkip] = useState<SkipForm>(DEFAULT_SKIP)
  const [shred, setShred] = useState(false)
  const [mode, setMode] = useState<Mode>('append')
  const [confirm, setConfirm] = useState('')
  const [addEdits, setAddEdits] = useState<AddColumnChoices>({})
  const [done, setDone] = useState<LoadResult | null>(null)
  const upload = useLoadUpload()
  const preview = useLoadPreview({ cluster, wh, ns, file, format, csv: toCsvOptions(csv), xlsx: toXlsxOptions(xlsx), table })
  const leave = useUnsavedChanges(guard && upload.running)

  useEffect(() => onRunningChange?.(upload.running), [upload.running, onRunningChange])

  const data = preview.data
  const tableSchema = data?.tableSchema
  const formatVersion = data?.formatVersion ?? 2
  const columns = useMemo(() => data?.columns ?? [], [data])
  const choice = useMemo(() => {
    if (!tableSchema) return {}
    const base = initialMapping(tableSchema.fields, columns, data?.mapping)
    for (const [k, v] of Object.entries(overrides)) if (k in base && (v === '' || columns.includes(v))) base[k] = v
    return base
  }, [tableSchema, columns, data?.mapping, overrides])
  const view = useMemo(
    () =>
      tableSchema && format
        ? mappingView({ tableSchema, fileSchema: data?.schema, columns, choice, proposed: data?.mapping, problems: data?.problems, format, typeProblem: (t) => loadTypeProblem(caps, t, formatVersion) })
        : null,
    [tableSchema, data, columns, choice, format, caps, formatVersion],
  )

  // New columns: file columns the table does not have and no table column reads.
  const extraColumns = data?.extraColumns
  const extras = useMemo<ExtraColumn[]>(() => {
    if (!canAdd || !extraColumns) return []
    const used = new Set(Object.values(choice).filter(Boolean))
    return extraColumns.filter((x) => !used.has(x.file))
  }, [canAdd, extraColumns, choice])
  const addChoices = useMemo(() => addChoicesFor(extras, addEdits), [extras, addEdits])
  const addProblems = useMemo(() => addColumnProblems({ extras, choices: addChoices, tableFields: tableSchema?.fields ?? [], formatVersion }), [extras, addChoices, tableSchema, formatVersion])
  const adding = toAddColumns(extras, addChoices)

  // Shredding applies only when the load writes a variant column (v3).
  const showShred = canShred && formatVersion >= 3 && !!tableSchema && loadsVariant(tableSchema.fields, toPlanMapping(tableSchema.fields, choice, encodings), adding)
  const replacing = canReplace && mode === 'replace'
  const confirmed = !replacing || confirm === table
  const tooLarge = !!file && caps.maxBytes > 0 && file.size > caps.maxBytes
  const failed = upload.phase === 'failed'
  const failure = failed ? describeLoadError(upload.error, caps.maxBytes) : null
  const optionsOk = (!canSkip || !skipProblem(skip)) && addProblems.size === 0
  const ready = !!file && !!format && canLoad(caps, format) && !tooLarge && !!view && !view.blocking && !preview.isFetching && !preview.isError && optionsOk && confirmed

  const close = () => {
    if (done) onLoaded?.(done)
    onOpenChange(false)
  }

  const start = async () => {
    if (!ready || !file || !format || !tableSchema) return
    setNotice(null)
    const plan: LoadPlan = {
      format,
      csv: format === 'csv' ? toCsvOptions(csv) : {},
      ...(format === 'xlsx' ? { xlsx: toXlsxOptions(xlsx) } : {}),
      schemaId: data?.schemaId ?? tableSchema['schema-id'],
      mapping: toPlanMapping(tableSchema.fields, choice, encodings),
      loadId: newLoadId(),
      fileSize: file.size,
      fileSchema: data?.schema,
      ...(canSkip ? skipPlan(skip) : {}),
      ...(replacing ? { mode: 'replace' as const, confirmTable: confirm } : {}),
      ...(adding.length ? { addColumns: adding } : {}),
      ...(showShred && shred ? { shredVariants: true } : {}),
    }
    const r = await upload.start({ cluster, wh, ns, table, file, plan })
    if (r.result) {
      invalidateCluster(qc, cluster)
      // New columns change the table schema: refetch it wherever it is shown.
      if (r.result.addedColumns?.length) void qc.invalidateQueries({ queryKey: qk.table(cluster, wh, ns, table) })
      toast.success(r.result.replaced ? 'Table contents replaced' : 'Data loaded', `${namespaceLabel(ns)}.${table}: ${resultSummary(r.result)}`)
      if (resultHasReport(r.result)) {
        setDone(r.result)
        return
      }
      onLoaded?.(r.result)
      onOpenChange(false)
    } else if (describeLoadError(r.error).schemaChanged) {
      // The table changed since the preview: check the mapping again.
      setNotice('The table schema changed since the preview, so the mapping was checked again. Review it, then load.')
      setOverrides({})
      setAddEdits({})
      upload.reset()
      void preview.refetch()
    }
  }

  const busy = upload.running
  const ignored = view ? view.ignored.filter((c) => !addChoices[c]?.add) : []
  return (
    <Dialog open onOpenChange={(o) => !busy && (o ? onOpenChange(o) : close())}>
      <DialogContent
        wide
        className="max-w-4xl"
        dismissible={!busy}
        title="Load data"
        description={
          <span>
            {replacing ? 'Replace the rows of' : 'Append the rows of a file to'} <span className="font-mono">{namespaceLabel(ns)}.{table}</span>
            {replacing && ' with the rows of a file'}
          </span>
        }
      >
        <DialogBody className="max-h-[70vh]">
          {done ? (
            <LoadResultPanel result={done} title={done.replaced ? 'Table contents replaced' : 'Data loaded'} />
          ) : busy ? (
            <LoadProgress state={upload} onCancel={upload.cancel} />
          ) : (
            <>
              <FilePicker
                caps={caps}
                file={file}
                format={format}
                onFile={(f, fmt) => {
                  setFile(f)
                  setFormat(fmt)
                  setOverrides({})
                  setEncodings({})
                  setAddEdits({})
                  setNotice(null)
                  if (f) setCsv(csvFormFor(f.name))
                  setXlsx(DEFAULT_XLSX)
                  upload.reset()
                }}
                onFormat={(f) => setFormat(f)}
              />
              {file && format === 'csv' && (
                <details className="rounded-[var(--radius-card)] border border-border" open>
                  <summary className="cursor-pointer px-3 py-2 text-[12.5px] font-medium">CSV options</summary>
                  <div className="border-t border-border p-3">
                    <CsvOptionsPanel value={csv} onChange={setCsv} />
                  </div>
                </details>
              )}
              {file && format === 'xlsx' && (
                <details className="rounded-[var(--radius-card)] border border-border" open>
                  <summary className="cursor-pointer px-3 py-2 text-[12.5px] font-medium">Excel options</summary>
                  <div className="border-t border-border p-3">
                    <XlsxOptionsPanel
                      value={xlsx}
                      onChange={(v) => {
                        if (v.sheet !== xlsx.sheet || v.header !== xlsx.header) {
                          // Other columns: the mapping starts again from the name match.
                          setOverrides({})
                          setAddEdits({})
                        }
                        setXlsx(v)
                      }}
                      sheets={data?.sheets}
                    />
                  </div>
                </details>
              )}
              {notice && <Notice tone="info">{notice}</Notice>}
              {file && format && (preview.isError ? (
                <Notice tone="danger">
                  <span className="font-medium">{describeLoadError(preview.error, caps.maxBytes).title}: </span>
                  {describeLoadError(preview.error, caps.maxBytes).message}
                </Notice>
              ) : !data ? (
                <div className="flex flex-col gap-2" role="status" aria-label="Reading the file">
                  <Skeleton className="h-8" />
                  <Skeleton className="h-40" />
                </div>
              ) : (
                <div className={cn('flex flex-col gap-4 transition-opacity', preview.isFetching && 'opacity-60')} aria-busy={preview.isFetching}>
                  <p className="text-[12.5px] text-muted">
                    {columns.length} file column{columns.length === 1 ? '' : 's'}
                    {data.rowCount >= 0 && <> · {formatNumber(data.rowCount)} rows</>}
                  </p>
                  <WarningList items={withoutV3Sources(data.warnings, view ? view.rows.filter((r) => r.file && v3LoadKind(r.type)).map((r) => r.file) : [])} label="Warnings" />
                  {view && tableSchema && (
                    <MappingTable
                      view={view}
                      columns={columns}
                      format={format}
                      shredHint={canShred && formatVersion >= 3 ? (shred ? 'on' : 'off') : null}
                      fileTypes={new Map((data.schema?.fields ?? []).map((f) => [f.name, typeLabel(f.type)]))}
                      encodings={encodings}
                      onChange={(col, file) => setOverrides((o) => ({ ...o, [col]: file }))}
                      onEncoding={(col, enc) => setEncodings((e) => ({ ...e, [col]: enc }))}
                    />
                  )}
                  {view && <WarningList items={view.general} label="Problems" />}
                  {extras.length > 0 && (
                    <NewColumnsTable
                      extras={extras}
                      choices={addChoices}
                      problems={addProblems}
                      formatVersion={formatVersion}
                      exclude={unloadableKinds(caps)}
                      onChange={(file, c) => setAddEdits((e) => ({ ...e, [file]: c }))}
                    />
                  )}
                  {ignored.length > 0 && (
                    <p className="text-[12.5px] text-muted">
                      Ignored file columns (not in the table):{' '}
                      {ignored.map((c, i) => (
                        <span key={c}>
                          {i > 0 && ', '}
                          <span className="font-mono text-fg">{c}</span>
                        </span>
                      ))}
                      .{' '}
                      {canAdd
                        ? extras.length > 0 && 'Check “Add to table” above to keep a new column.'
                        : 'Adding columns to the table during a load comes later; evolve the schema first to keep them.'}
                    </p>
                  )}
                  {data.rows.length > 0 && (
                    <details className="rounded-[var(--radius-card)] border border-border">
                      <summary className="cursor-pointer px-3 py-2 text-[12.5px] font-medium">Sample rows ({data.rows.length})</summary>
                      <div className="border-t border-border p-2">
                        <SampleRows columns={columns} rows={data.rows} caption="Sample rows of the file" />
                      </div>
                    </details>
                  )}
                </div>
              ))}
              {file && (canSkip || canReplace || showShred) && (
                <div className="flex flex-col gap-3 rounded-[var(--radius-card)] border border-border p-3">
                  {canReplace && <ModeChoice mode={mode} onChange={setMode} />}
                  {replacing && (
                    <>
                      <div className="flex gap-3 rounded-[var(--radius-control)] bg-danger-subtle px-3 py-2.5 text-[12.5px] text-danger" role="note">
                        <TriangleAlert className="mt-0.5 size-4 shrink-0" aria-hidden />
                        <div className="min-w-0">
                          Every current row of <strong className="font-mono">{namespaceLabel(ns)}.{table}</strong> is removed and the rows of this file are added, in one snapshot: readers see either the old or the new
                          contents. Older snapshots keep the removed rows (for time travel and rollback) until they are expired.
                        </div>
                      </div>
                      <TypeToConfirmField confirmText={table} value={confirm} onChange={setConfirm} />
                    </>
                  )}
                  {canSkip && <SkipBadRowsOption value={skip} onChange={setSkip} />}
                  {showShred && <ShredVariantsOption value={shred} onChange={setShred} />}
                </div>
              )}
              {failure && !failure.schemaChanged && <LoadFailurePanel failure={failure} actions={<Button size="sm" onClick={upload.reset}>Load again</Button>} />}
            </>
          )}
        </DialogBody>
        <DialogFooter>
          {done ? (
            <Button variant="primary" onClick={close}>
              Done
            </Button>
          ) : (
            <>
              {view?.blocking && !busy && <span className="mr-auto text-[12px] text-danger">Fix the blocking problems to load.</span>}
              <Button variant="ghost" onClick={close} disabled={busy}>
                Close
              </Button>
              <Button variant={replacing ? 'danger' : 'primary'} onClick={start} disabled={!ready || busy || failed} loading={busy}>
                {replacing ? 'Replace contents' : 'Load'}
              </Button>
            </>
          )}
        </DialogFooter>
      </DialogContent>
      {guard && <UnsavedChangesDialog blocker={leave.blocker} description="A load is running. Leaving the page cancels it; nothing is committed." />}
    </Dialog>
  )
}

/** "Append rows" or "Replace all rows" (feature "replace"). */
function ModeChoice({ mode, onChange }: { mode: Mode; onChange: (m: Mode) => void }) {
  const id = useId()
  const option = (value: Mode, title: string, text: string) => (
    <label
      className={cn(
        'flex flex-1 cursor-pointer items-start gap-2.5 rounded-[var(--radius-control)] border p-2.5',
        mode === value ? (value === 'replace' ? 'border-danger bg-danger-subtle/50' : 'border-accent bg-accent-subtle/40') : 'border-border',
      )}
    >
      <input type="radio" name={`${id}-mode`} checked={mode === value} onChange={() => onChange(value)} className="mt-0.5 accent-[var(--accent)]" />
      <span className="text-[12.5px]">
        <span className="block font-medium text-fg">{title}</span>
        <span className="text-muted">{text}</span>
      </span>
    </label>
  )
  return (
    <fieldset className="flex flex-col gap-1.5">
      <legend className="mb-1.5 text-[12px] font-medium">Load mode</legend>
      <div className="flex flex-col gap-2 sm:flex-row">
        {option('append', 'Append rows', 'Add the rows of the file to the table.')}
        {option('replace', 'Replace all rows', 'Remove every current row and add the rows of the file.')}
      </div>
    </fieldset>
  )
}

/**
 * The file columns the table does not have (feature "addColumns"): each can
 * be added as a new optional column, renamed, and (for primitive types)
 * retyped; nested types are added as inferred.
 */
function NewColumnsTable({
  extras,
  choices,
  problems,
  formatVersion,
  exclude,
  onChange,
}: {
  extras: ExtraColumn[]
  choices: AddColumnChoices
  problems: Map<string, string>
  formatVersion: number
  exclude: string[]
  onChange: (file: string, c: AddColumnChoice) => void
}) {
  const id = useId()
  return (
    <div className="flex flex-col gap-1.5">
      <h3 className="text-[11px] font-medium uppercase tracking-wide text-subtle" id={`${id}-h`}>
        New columns in the file
      </h3>
      <p className="text-[12px] text-muted">The table does not have these columns. Checked ones are added to the table as optional columns in the same commit as the rows; rows already in the table read them as null.</p>
      <div className="overflow-x-auto rounded-[var(--radius-card)] border border-border">
        <table className="w-full border-collapse text-[12.5px]" aria-labelledby={`${id}-h`}>
          <thead className="bg-bg-subtle">
            <tr className="border-b border-border text-left text-[11.5px] font-medium text-muted">
              <th scope="col" className="h-8 w-28 px-3">Add to table</th>
              <th scope="col" className="px-3">File column</th>
              <th scope="col" className="px-3">Column name</th>
              <th scope="col" className="px-3">Type</th>
            </tr>
          </thead>
          <tbody>
            {extras.map((x) => {
              const c = choices[x.file]
              const problem = problems.get(x.file)
              const errId = `${id}-${x.file}-err`
              return (
                <tr key={x.file} className="border-b border-border align-top last:border-0">
                  <td className="px-3 py-2">
                    <Checkbox label={`Add ${x.file} to table`} checked={c.add} onCheckedChange={(v) => onChange(x.file, { ...c, add: v })} className="mt-1.5" />
                  </td>
                  <td className="px-3 py-2.5 font-mono">{x.file}</td>
                  <td className="px-3 py-2">
                    <Input
                      aria-label={`Name of new column ${x.file}`}
                      aria-invalid={!!problem}
                      aria-describedby={problem ? errId : undefined}
                      value={c.name}
                      disabled={!c.add}
                      spellCheck={false}
                      onChange={(e) => onChange(x.file, { ...c, name: e.target.value })}
                      className="h-7 min-w-36 font-mono text-[12px]"
                    />
                    {problem && (
                      <p id={errId} className="mt-1 text-[12px] text-danger">
                        {problem}
                      </p>
                    )}
                  </td>
                  <td className="px-3 py-2">
                    {c.type != null ? (
                      <TypePicker
                        label={`Type of new column ${x.file}`}
                        value={{ kind: 'primitive', name: c.type }}
                        formatVersion={formatVersion}
                        exclude={exclude}
                        nested={false}
                        onChange={(t) => t.kind === 'primitive' && onChange(x.file, { ...c, type: t.name })}
                      />
                    ) : (
                      <span className="flex flex-wrap items-center gap-1.5">
                        <TypeChip type={x.type} />
                        <span className="text-[11.5px] text-subtle">as inferred</span>
                      </span>
                    )}
                  </td>
                </tr>
              )
            })}
          </tbody>
        </table>
      </div>
    </div>
  )
}

function MappingTable({
  view,
  columns,
  format,
  shredHint,
  fileTypes,
  encodings,
  onChange,
  onEncoding,
}: {
  view: NonNullable<ReturnType<typeof mappingView>>
  columns: string[]
  format: LoadFormat
  /** variant rows point at the shredding option: null when it is not offered, else whether it is ticked */
  shredHint: 'on' | 'off' | null
  fileTypes: Map<string, string>
  encodings: EncodingChoice
  onChange: (tableColumn: string, fileColumn: string) => void
  onEncoding: (tableColumn: string, enc: EncodingChoice[string]) => void
}) {
  return (
    <div className="overflow-x-auto rounded-[var(--radius-card)] border border-border">
      <table className="w-full border-collapse text-[12.5px]">
        <caption className="sr-only">Mapping of table columns to file columns</caption>
        <thead className="bg-bg-subtle">
          <tr className="border-b border-border text-left text-[11.5px] font-medium text-muted">
            <th scope="col" className="h-8 px-3">Table column</th>
            <th scope="col" className="w-6" aria-hidden />
            <th scope="col" className="px-3">File column</th>
          </tr>
        </thead>
        <tbody>
          {view.rows.map((r) => (
            <tr key={r.column} className="border-b border-border align-top last:border-0">
              <td className="px-3 py-2">
                <div className="flex flex-wrap items-center gap-1.5">
                  <span className={cn('font-mono', r.required && 'font-semibold')}>{r.column}</span>
                  <TypeChip type={r.type} />
                  {r.required && <Badge>required</Badge>}
                </div>
              </td>
              <td className="py-2.5 text-subtle">
                <ArrowRight className="size-3.5 rotate-180" aria-hidden />
              </td>
              <td className="px-3 py-2">
                <div className="flex flex-col gap-1">
                  <div className="flex items-center gap-2">
                    <select aria-label={`File column for ${r.column}`} className={selectCls} value={r.file} onChange={(e) => onChange(r.column, e.target.value)}>
                      <option value="">— none (null) —</option>
                      {columns.map((c) => (
                        <option key={c} value={c}>
                          {fileTypes.get(c) ? `${c} (${fileTypes.get(c)})` : c}
                        </option>
                      ))}
                    </select>
                    {r.file && (v3LoadKind(r.type) === 'geometry' || v3LoadKind(r.type) === 'geography') && needsEncoding(format, r.fileType) && (
                      <GeoEncodingSelect label={`Geometry encoding for ${r.column}`} value={encodings[r.column] ?? ''} onChange={(v) => onEncoding(r.column, v)} />
                    )}
                    {r.changed && <Badge tone="accent">changed</Badge>}
                  </div>
                  {r.file && v3Hint(r.type, format, r.fileType) && (
                    <p className="text-[12px] text-subtle">
                      {v3Hint(r.type, format, r.fileType)}
                      {shredHint && v3LoadKind(r.type) === 'variant' && (shredHint === 'on' ? ' Shredding is on for this load.' : ' Shredding can be turned on under the options below.')}
                    </p>
                  )}
                  {r.notes
                    // The v3 hint above already says how values are read, failure
                    // and quoting rules included, for every source format and
                    // target the server sends a hint for (mapping.test.ts).
                    .filter((n) => !(n.hint && r.file && v3Hint(r.type, format, r.fileType)))
                    .map((n, i) => (
                      <p key={i} className={cn('text-[12px]', n.blocking ? 'text-danger' : n.hint ? 'text-subtle' : 'text-warning')}>
                        {n.blocking && <span className="sr-only">Blocking: </span>}
                        {messageWithoutColumn(n)}
                      </p>
                    ))}
                </div>
              </td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  )
}
