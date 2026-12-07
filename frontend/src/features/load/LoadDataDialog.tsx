import { useEffect, useMemo, useState } from 'react'
import { useQueryClient } from '@tanstack/react-query'
import { ArrowRight } from 'lucide-react'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Dialog, DialogBody, DialogContent, DialogFooter } from '@/components/ui/dialog'
import { Skeleton } from '@/components/ui/skeleton'
import { useToast } from '@/components/ui/toast'
import { TypeChip } from '@/components/ui/type-chip'
import { UnsavedChangesDialog, useUnsavedChanges } from '@/components/ui/unsaved-changes'
import { cn } from '@/lib/cn'
import { formatNumber } from '@/lib/format'
import { typeLabel } from '@/lib/iceberg'
import { canLoad, describeLoadError, formatOfName, newLoadId, type LoadFormat, type LoadResult } from '@/lib/load'
import { namespaceLabel, type Namespace } from '@/lib/namespace'
import { invalidateCluster } from '@/features/warehouses/WarehouseDialogs'
import { CsvOptionsPanel, csvFormFor, FilePicker, LoadFailurePanel, LoadProgress, Notice, resultSummary, SampleRows, toCsvOptions, WarningList, type CsvForm } from './LoadParts'
import { initialMapping, mappingView, toPlanMapping, type MappingChoice } from './mapping'
import { useLoadCapabilities, useLoadPreview, useLoadUpload } from './useLoad'

const selectCls = 'h-7 w-full min-w-40 rounded-[var(--radius-control)] border border-border-control bg-bg px-1.5 font-mono text-[12px]'

/**
 * Append a file to an existing table (DATA_LOADING §3.2): pick the file,
 * check the mapping of table columns to file columns the server proposes,
 * change matches, then stream the file. Render it only while open, so each
 * opening starts afresh.
 */
export function LoadDataDialog({
  cluster,
  wh,
  ns,
  table,
  onOpenChange,
  initialFile = null,
  initialCsv,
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
  /** guard navigation while a load runs (off when the page guards it) */
  guard?: boolean
  onRunningChange?: (running: boolean) => void
  onLoaded?: (r: LoadResult) => void
}) {
  const caps = useLoadCapabilities()
  const qc = useQueryClient()
  const toast = useToast()
  const [file, setFile] = useState<File | null>(initialFile)
  const [format, setFormat] = useState<LoadFormat | null>(() => (initialFile ? (formatOfName(initialFile.name) ?? 'csv') : null))
  const [csv, setCsv] = useState<CsvForm>(initialCsv ?? csvFormFor(initialFile?.name))
  const [overrides, setOverrides] = useState<MappingChoice>({})
  const [notice, setNotice] = useState<string | null>(null)
  const upload = useLoadUpload()
  const preview = useLoadPreview({ cluster, wh, ns, file, format, csv: toCsvOptions(csv), table })
  const leave = useUnsavedChanges(guard && upload.running)

  useEffect(() => onRunningChange?.(upload.running), [upload.running, onRunningChange])

  const data = preview.data
  const tableSchema = data?.tableSchema
  const columns = useMemo(() => data?.columns ?? [], [data])
  const choice = useMemo(() => {
    if (!tableSchema) return {}
    const base = initialMapping(tableSchema.fields, columns, data?.mapping)
    for (const [k, v] of Object.entries(overrides)) if (k in base && (v === '' || columns.includes(v))) base[k] = v
    return base
  }, [tableSchema, columns, data?.mapping, overrides])
  const view = useMemo(
    () => (tableSchema && format ? mappingView({ tableSchema, fileSchema: data?.schema, columns, choice, proposed: data?.mapping, problems: data?.problems, format }) : null),
    [tableSchema, data, columns, choice, format],
  )

  const tooLarge = !!file && caps.maxBytes > 0 && file.size > caps.maxBytes
  const failed = upload.phase === 'failed'
  const failure = failed ? describeLoadError(upload.error, caps.maxBytes) : null
  const ready = !!file && !!format && canLoad(caps, format) && !tooLarge && !!view && !view.blocking && !preview.isFetching && !preview.isError

  const start = async () => {
    if (!ready || !file || !format || !tableSchema) return
    setNotice(null)
    const r = await upload.start({
      cluster,
      wh,
      ns,
      table,
      file,
      plan: {
        format,
        csv: format === 'csv' ? toCsvOptions(csv) : {},
        schemaId: data?.schemaId ?? tableSchema['schema-id'],
        mapping: toPlanMapping(tableSchema.fields, choice),
        loadId: newLoadId(),
        fileSize: file.size,
        fileSchema: data?.schema,
      },
    })
    if (r.result) {
      invalidateCluster(qc, cluster)
      toast.success('Data loaded', `${namespaceLabel(ns)}.${table}: ${resultSummary(r.result)}`)
      onLoaded?.(r.result)
      onOpenChange(false)
    } else if (describeLoadError(r.error).schemaChanged) {
      // The table changed since the preview: check the mapping again.
      setNotice('The table schema changed since the preview, so the mapping was checked again. Review it, then load.')
      setOverrides({})
      upload.reset()
      void preview.refetch()
    }
  }

  const busy = upload.running
  return (
    <Dialog open onOpenChange={(o) => !busy && onOpenChange(o)}>
      <DialogContent
        wide
        className="max-w-4xl"
        dismissible={!busy}
        title="Load data"
        description={
          <span>
            Append the rows of a file to <span className="font-mono">{namespaceLabel(ns)}.{table}</span>
          </span>
        }
      >
        <DialogBody className="max-h-[70vh]">
          {busy ? (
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
                  setNotice(null)
                  if (f) setCsv(csvFormFor(f.name))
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
                  <WarningList items={data.warnings} label="Warnings" />
                  {view && tableSchema && (
                    <MappingTable
                      view={view}
                      columns={columns}
                      fileTypes={new Map((data.schema?.fields ?? []).map((f) => [f.name, typeLabel(f.type)]))}
                      onChange={(col, file) => setOverrides((o) => ({ ...o, [col]: file }))}
                    />
                  )}
                  {view && <WarningList items={view.general} label="Problems" />}
                  {view && view.ignored.length > 0 && (
                    <p className="text-[12.5px] text-muted">
                      Ignored file columns (not in the table):{' '}
                      {view.ignored.map((c, i) => (
                        <span key={c}>
                          {i > 0 && ', '}
                          <span className="font-mono text-fg">{c}</span>
                        </span>
                      ))}
                      . Adding columns to the table during a load comes later; evolve the schema first to keep them.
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
              {failure && !failure.schemaChanged && <LoadFailurePanel failure={failure} actions={<Button size="sm" onClick={upload.reset}>Load again</Button>} />}
            </>
          )}
        </DialogBody>
        <DialogFooter>
          {view?.blocking && !busy && <span className="mr-auto text-[12px] text-danger">Fix the blocking problems to load.</span>}
          <Button variant="ghost" onClick={() => onOpenChange(false)} disabled={busy}>
            Close
          </Button>
          <Button variant="primary" onClick={start} disabled={!ready || busy || failed} loading={busy}>
            Load
          </Button>
        </DialogFooter>
      </DialogContent>
      {guard && <UnsavedChangesDialog blocker={leave.blocker} description="A load is running. Leaving the page cancels it; nothing is committed." />}
    </Dialog>
  )
}

function MappingTable({
  view,
  columns,
  fileTypes,
  onChange,
}: {
  view: NonNullable<ReturnType<typeof mappingView>>
  columns: string[]
  fileTypes: Map<string, string>
  onChange: (tableColumn: string, fileColumn: string) => void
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
                    {r.changed && <Badge tone="accent">changed</Badge>}
                  </div>
                  {r.notes.map((n, i) => (
                    <p key={i} className={cn('text-[12px]', n.blocking ? 'text-danger' : 'text-warning')}>
                      {n.blocking && <span className="sr-only">Blocking: </span>}
                      {n.message}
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
