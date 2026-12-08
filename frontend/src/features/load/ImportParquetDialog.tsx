import { useEffect, useId, useMemo, useRef, useState, type FormEvent } from 'react'
import { useInfiniteQuery, useQueryClient, type InfiniteData, type UseInfiniteQueryResult } from '@tanstack/react-query'
import { ChevronRight, CircleCheck, FileStack, Folder, TriangleAlert } from 'lucide-react'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Dialog, DialogBody, DialogContent, DialogFooter } from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { Skeleton } from '@/components/ui/skeleton'
import { Checkbox } from '@/components/ui/switch'
import { useToast } from '@/components/ui/toast'
import { UnsavedChangesDialog, useUnsavedChanges } from '@/components/ui/unsaved-changes'
import { cn } from '@/lib/cn'
import { formatBytes, formatDateTime, formatNumber } from '@/lib/format'
import {
  checkImport,
  describeImportError,
  isAbort,
  listImportObjects,
  newLoadId,
  runImport,
  type ImportCheckResponse,
  type ImportFileCheck,
  type ImportListResponse,
  type ImportObject,
  type LoadResult,
} from '@/lib/load'
import { namespaceLabel, type Namespace } from '@/lib/namespace'
import { qk } from '@/lib/queryKeys'
import { invalidateCluster } from '@/features/warehouses/WarehouseDialogs'
import {
  checkSummary,
  crumbs,
  failingKeys,
  fileName,
  importSummary,
  locationText,
  matchedByLabel,
  MAX_IMPORT_FILES,
  parseLocation,
  partitionLabel,
  relativeName,
  selectionProblem,
  selectionSize,
  sharedProblems,
  shortNames,
  toggle,
  toggleAll,
  type ImportLocation,
  type Selection,
} from './importParquet'
import { Notice, WarningList } from './LoadParts'

type Step = 'browse' | 'check' | 'done'

/**
 * Add existing Parquet files to a table (DATA_LOADING §3.3, feature
 * "importParquet"): browse a bucket the user can read, pick Parquet files,
 * let the server read their footers and check them against the table, then
 * add them: the server copies each file into the table's data location
 * (a server-side copy, nothing is rewritten) and commits them in one
 * snapshot. The originals are never changed. Render it only while open.
 */
export function ImportParquetDialog({
  cluster,
  wh,
  ns,
  table,
  onOpenChange,
  onImported,
}: {
  cluster: string
  wh: string
  ns: Namespace
  table: string
  onOpenChange: (open: boolean) => void
  onImported?: (r: LoadResult) => void
}) {
  const qc = useQueryClient()
  const toast = useToast()
  const [step, setStep] = useState<Step>('browse')
  const [input, setInput] = useState('')
  const [inputError, setInputError] = useState('')
  const [loc, setLoc] = useState<ImportLocation | null>(null)
  const [sel, setSel] = useState<Selection>(() => new Map())
  const [check, setCheck] = useState<ImportCheckResponse | null>(null)
  const [checking, setChecking] = useState(false)
  const [importing, setImporting] = useState(false)
  const [error, setError] = useState<unknown>(null)
  const [done, setDone] = useState<LoadResult | null>(null)
  const abort = useRef<AbortController | null>(null)
  useEffect(() => () => abort.current?.abort(), [])
  const leave = useUnsavedChanges(importing)

  // One load id per selection: sending the same files again (after a lost
  // response) is answered from the snapshot instead of adding them twice.
  const keys = useMemo(() => [...sel.keys()], [sel])
  const keysKey = keys.join('\u0000')
  const loadId = useMemo(() => (keysKey ? newLoadId() : ''), [keysKey])

  const list = useInfiniteQuery({
    queryKey: ['import-list', cluster, wh, ns.join('\u001f'), table, loc?.bucket ?? '', loc?.prefix ?? ''],
    queryFn: ({ pageParam, signal }) => listImportObjects(cluster, wh, ns, table, { bucket: loc!.bucket, prefix: loc!.prefix, token: pageParam || undefined }, signal),
    initialPageParam: '',
    getNextPageParam: (last) => last.nextToken || undefined,
    enabled: !!loc,
    retry: false,
    staleTime: 30_000,
  })
  const folders = useMemo(() => [...new Set(list.data?.pages.flatMap((p) => p.folders ?? []) ?? [])], [list.data])
  const objects = useMemo(() => list.data?.pages.flatMap((p) => p.objects ?? []) ?? [], [list.data])
  const others = list.data?.pages.reduce((n, p) => n + (p.other ?? 0), 0) ?? 0

  const open = (l: ImportLocation) => {
    if (loc && l.bucket !== loc.bucket) setSel(new Map())
    setLoc(l)
    setInput(`${l.bucket}/${l.prefix}`)
    setInputError('')
  }
  const submit = (e: FormEvent) => {
    e.preventDefault()
    const l = parseLocation(input)
    if (typeof l === 'string') setInputError(l)
    else open(l)
  }

  const runCheck = async () => {
    if (!loc || selectionProblem(sel)) return
    abort.current?.abort()
    const ac = new AbortController()
    abort.current = ac
    setStep('check')
    setCheck(null)
    setError(null)
    setChecking(true)
    try {
      setCheck(await checkImport(cluster, wh, ns, table, { bucket: loc.bucket, keys }, ac.signal))
    } catch (e) {
      if (!isAbort(e)) setError(e)
    } finally {
      setChecking(false)
    }
  }

  const start = async () => {
    if (!loc || !check?.ok) return
    abort.current?.abort()
    const ac = new AbortController()
    abort.current = ac
    setError(null)
    setImporting(true)
    try {
      const r = await runImport(cluster, wh, ns, table, { bucket: loc.bucket, keys, schemaId: check.schemaId, loadId }, ac.signal)
      invalidateCluster(qc, cluster)
      void qc.invalidateQueries({ queryKey: qk.table(cluster, wh, ns, table) })
      toast.success('Parquet files added', `${namespaceLabel(ns)}.${table}: ${importSummary(r, formatNumber)}`)
      setDone(r)
      setStep('done')
    } catch (e) {
      setError(e)
    } finally {
      setImporting(false)
    }
  }

  const close = () => {
    if (done) onImported?.(done)
    onOpenChange(false)
  }

  const failure = error ? describeImportError(error) : null
  const summary = check ? checkSummary(check) : null
  const problem = selectionProblem(sel)
  const busy = importing

  return (
    <Dialog open onOpenChange={(o) => !busy && (o ? onOpenChange(o) : close())}>
      <DialogContent
        wide
        className="max-w-4xl"
        dismissible={!busy}
        title="Add Parquet files"
        description={
          <span>
            Add existing Parquet files to <span className="font-mono">{namespaceLabel(ns)}.{table}</span>. They are copied into the table as they are; the originals stay unchanged.
          </span>
        }
      >
        <DialogBody className="max-h-[70vh]">
          {step === 'browse' && (
            <Browser
              input={input}
              inputError={inputError}
              onInput={setInput}
              onSubmit={submit}
              loc={loc}
              onOpen={open}
              list={list}
              folders={folders}
              objects={objects}
              others={others}
              sel={sel}
              onSel={setSel}
            />
          )}
          {step === 'check' && (
            <div className="flex flex-col gap-3">
              {checking && (
                <div className="flex flex-col gap-2" role="status" aria-label="Checking the files">
                  <p className="text-[12.5px] text-muted">Reading the files’ footers and checking them against the table…</p>
                  <Skeleton className="h-8" />
                  <Skeleton className="h-24" />
                </div>
              )}
              {check && summary && (
                <>
                  <p className="text-[12.5px]" role="status">
                    {summary.bad === 0 ? (
                      <>
                        All {check.files.length === 1 ? 'the file' : `${check.files.length} files`} can be added ({formatNumber(summary.rows)} rows).
                      </>
                    ) : (
                      <>
                        {summary.ok} of {check.files.length} files can be added; <span className="font-medium text-danger">{summary.bad} cannot</span>.
                      </>
                    )}
                  </p>
                  {check.nameMapping === 'set' && (
                    <Notice tone="info">
                      Some files have no Iceberg field ids, so their columns are matched by name. Adding them also sets the table property <span className="font-mono">schema.name-mapping.default</span>, which tells
                      readers to match those files’ columns by name the same way.
                    </Notice>
                  )}
                  <CheckTable files={check.files} partitioned={check.partitioned} />
                </>
              )}
              {importing && (
                <div className="flex items-center justify-between gap-3 rounded-[var(--radius-card)] border border-border p-4">
                  <span role="status" aria-live="polite" className="text-[12.5px] font-medium">
                    Copying {keys.length === 1 ? 'the file' : `${keys.length} files`} into the table and committing…
                  </span>
                  <Button size="sm" variant="outline" onClick={() => abort.current?.abort()}>
                    Cancel
                  </Button>
                </div>
              )}
              {failure && !failure.cancelled && (
                <div role="alert" className="flex flex-col gap-2 rounded-[var(--radius-card)] border border-danger/40 bg-danger-subtle/40 p-4 text-danger">
                  <p className="text-[13px] font-semibold">{failure.title}</p>
                  <p className="break-words text-[12.5px]">{failure.message}</p>
                  {failure.files.length > 0 && <CheckTable files={failure.files} partitioned={false} />}
                  {failure.checkAgain && (
                    <div>
                      <Button size="sm" onClick={runCheck}>
                        Check again
                      </Button>
                    </div>
                  )}
                </div>
              )}
              {failure?.cancelled && <Notice tone="info">{failure.message}</Notice>}
            </div>
          )}
          {step === 'done' && done && <ImportResult result={done} />}
        </DialogBody>
        <DialogFooter>
          {step === 'browse' && (
            <>
              <span className={cn('mr-auto text-[12px]', sel.size > MAX_IMPORT_FILES ? 'text-danger' : 'text-muted')} aria-live="polite">
                {sel.size > 0 ? `${sel.size} file${sel.size === 1 ? '' : 's'} selected · ${formatBytes(selectionSize(sel))}` : 'No files selected'}
                {sel.size > MAX_IMPORT_FILES && ` (at most ${MAX_IMPORT_FILES})`}
              </span>
              {sel.size > 0 && (
                <Button variant="ghost" onClick={() => setSel(new Map())}>
                  Clear selection
                </Button>
              )}
              <Button variant="ghost" onClick={close}>
                Close
              </Button>
              <Button variant="primary" onClick={runCheck} disabled={!!problem}>
                Check files
              </Button>
            </>
          )}
          {step === 'check' && (
            <>
              <Button variant="ghost" onClick={() => setStep('browse')} disabled={busy}>
                Back
              </Button>
              {check && summary && summary.bad > 0 && summary.ok > 0 && (
                <Button
                  variant="outline"
                  disabled={busy}
                  onClick={() => {
                    const bad = new Set(failingKeys(check))
                    const next = new Map([...sel].filter(([k]) => !bad.has(k)))
                    setSel(next)
                    setCheck({ ...check, files: check.files.filter((f) => !bad.has(f.key)), ok: true })
                  }}
                >
                  Leave out {summary.bad === 1 ? 'the file' : `the ${summary.bad} files`} that cannot be added
                </Button>
              )}
              {check && summary && summary.ok === 0 && check.files.length > 0 && !checking ? (
                <p className="text-[12.5px] text-muted" role="note">
                  {check.files.every((f) => f.matchedBy)
                    ? 'None of these files fit the table as they are. Use Load data to convert a file, or change the table’s schema.'
                    : 'None of these files can be added; each one’s problem is listed above.'}
                </p>
              ) : (
                <Button variant="primary" onClick={start} disabled={!check?.ok || checking || busy} loading={busy}>
                  {keys.length === 1 ? 'Add 1 file' : `Add ${keys.length} files`}
                </Button>
              )}
            </>
          )}
          {step === 'done' && (
            <Button variant="primary" onClick={close}>
              Done
            </Button>
          )}
        </DialogFooter>
      </DialogContent>
      <UnsavedChangesDialog blocker={leave.blocker} description="Files are being added. Leaving the page cancels it; nothing is committed." />
    </Dialog>
  )
}

function Browser({
  input,
  inputError,
  onInput,
  onSubmit,
  loc,
  onOpen,
  list,
  folders,
  objects,
  others,
  sel,
  onSel,
}: {
  input: string
  inputError: string
  onInput: (v: string) => void
  onSubmit: (e: FormEvent) => void
  loc: ImportLocation | null
  onOpen: (l: ImportLocation) => void
  list: UseInfiniteQueryResult<InfiniteData<ImportListResponse, unknown>>
  folders: string[]
  objects: ImportObject[]
  others: number
  sel: Selection
  onSel: (s: Selection) => void
}) {
  const id = useId()
  const allShown = objects.length > 0 && objects.every((o) => sel.has(o.key))
  const listError = list.isError ? describeImportError(list.error) : null
  return (
    <div className="flex flex-col gap-3">
      <form onSubmit={onSubmit} className="flex flex-col gap-1">
        <label htmlFor={`${id}-loc`} className="text-[12px] font-medium">
          Bucket and folder
        </label>
        <div className="flex gap-2">
          <Input
            id={`${id}-loc`}
            value={input}
            onChange={(e) => onInput(e.target.value)}
            placeholder="bucket/folder/ or s3://bucket/folder/"
            spellCheck={false}
            autoComplete="off"
            aria-invalid={!!inputError}
            aria-describedby={inputError ? `${id}-loc-err` : `${id}-loc-hint`}
            className="font-mono text-[12.5px]"
          />
          <Button type="submit" variant="outline">
            Open
          </Button>
        </div>
        {inputError ? (
          <p id={`${id}-loc-err`} className="text-[12px] text-danger">
            {inputError}
          </p>
        ) : (
          <p id={`${id}-loc-hint`} className="text-[12px] text-muted">
            Any bucket you can read. Files are listed with your own credentials.
          </p>
        )}
      </form>
      {loc && (
        <nav aria-label="Folder" className="flex flex-wrap items-center gap-1 text-[12.5px]">
          {crumbs(loc).map((c, i, all) => (
            <span key={c.prefix} className="flex items-center gap-1">
              {i > 0 && <ChevronRight className="size-3.5 text-subtle" aria-hidden />}
              {i === all.length - 1 ? (
                <span className="font-mono font-medium" aria-current="location">
                  {c.label}
                </span>
              ) : (
                <button type="button" className="font-mono text-accent hover:underline" onClick={() => onOpen({ bucket: loc.bucket, prefix: c.prefix })}>
                  {c.label}
                </button>
              )}
            </span>
          ))}
        </nav>
      )}
      {loc && listError && (
        <Notice tone="danger">
          <span className="font-medium">{listError.title}: </span>
          {listError.message}
        </Notice>
      )}
      {loc && list.isPending && (
        <div className="flex flex-col gap-2" role="status" aria-label="Listing the folder">
          <Skeleton className="h-8" />
          <Skeleton className="h-24" />
        </div>
      )}
      {loc && list.data && (
        <>
          {folders.length === 0 && objects.length === 0 ? (
            <p className="rounded-[var(--radius-card)] border border-dashed border-border p-4 text-center text-[12.5px] text-muted">
              No Parquet files or folders in <span className="font-mono">{locationText(loc)}</span>
              {others > 0 && ` (${formatNumber(others)} other object${others === 1 ? '' : 's'})`}.
            </p>
          ) : (
            <div className="overflow-x-auto rounded-[var(--radius-card)] border border-border">
              <table className="w-full border-collapse text-[12.5px]">
                <caption className="sr-only">Parquet files and folders in {locationText(loc)}</caption>
                <thead className="bg-bg-subtle">
                  <tr className="border-b border-border text-left text-[11.5px] font-medium text-muted">
                    <th scope="col" className="h-8 w-10 px-3">
                      {objects.length > 0 && <Checkbox label="Select all files shown" checked={allShown} onCheckedChange={(v) => onSel(toggleAll(sel, objects, v))} />}
                    </th>
                    <th scope="col" className="px-3">Name</th>
                    <th scope="col" className="px-3 text-right">Size</th>
                    <th scope="col" className="px-3">Modified</th>
                  </tr>
                </thead>
                <tbody>
                  {folders.map((f) => (
                    <tr key={f} className="border-b border-border last:border-0">
                      <td className="px-3 py-1.5" />
                      <td className="px-3 py-1.5" colSpan={3}>
                        <button type="button" className="flex items-center gap-1.5 font-mono text-accent hover:underline" onClick={() => onOpen({ bucket: loc.bucket, prefix: f })}>
                          <Folder className="size-3.5" aria-hidden />
                          {relativeName(loc.prefix, f)}
                        </button>
                      </td>
                    </tr>
                  ))}
                  {objects.map((o) => {
                    const name = relativeName(loc.prefix, o.key)
                    const on = sel.has(o.key)
                    return (
                      <tr key={o.key} className={cn('border-b border-border last:border-0', on && 'bg-accent-subtle/40')}>
                        <td className="px-3 py-1.5">
                          <Checkbox label={`Select ${name}`} checked={on} disabled={!on && sel.size >= MAX_IMPORT_FILES} onCheckedChange={(v) => onSel(toggle(sel, o, v))} />
                        </td>
                        <td className="px-3 py-1.5">
                          <span className="flex items-center gap-1.5 font-mono">
                            <FileStack className="size-3.5 text-subtle" aria-hidden />
                            {name}
                          </span>
                        </td>
                        <td className="tabular px-3 py-1.5 text-right">{formatBytes(o.size)}</td>
                        <td className="px-3 py-1.5 text-muted">{o.lastModified ? formatDateTime(o.lastModified) : ''}</td>
                      </tr>
                    )
                  })}
                </tbody>
              </table>
            </div>
          )}
          <div className="flex items-center justify-between gap-2 text-[12px] text-muted">
            <span>{others > 0 && `${formatNumber(others)} other object${others === 1 ? '' : 's'} here are not Parquet files (by name) and are not shown.`}</span>
            {list.hasNextPage && (
              <Button size="sm" variant="outline" onClick={() => list.fetchNextPage()} loading={list.isFetchingNextPage}>
                Show more
              </Button>
            )}
          </div>
        </>
      )}
    </div>
  )
}

function ProblemList({ problems, label }: { problems: ImportFileCheck['problems']; label: string }) {
  return (
    <ul className="flex flex-col gap-1" aria-label={label}>
      {(problems ?? []).map((p, i) => (
        <li key={i} className="flex items-start gap-1.5 text-danger">
          <TriangleAlert className="mt-0.5 size-3.5 shrink-0" aria-hidden />
          <span className="min-w-0 break-words">
            {p.column && <span className="font-mono">{p.column} </span>}
            {p.message}
          </span>
        </li>
      ))}
    </ul>
  )
}

/**
 * The per-file outcome of a check. When every refused file has the same
 * problems, they are listed once above the table and the rows only say
 * that the file cannot be added.
 */
function CheckTable({ files, partitioned }: { files: ImportFileCheck[]; partitioned: boolean }) {
  const shared = sharedProblems(files)
  const refused = files.filter((f) => !f.ok).length
  const names = shortNames(files.map((f) => f.key))
  const same = shared?.length === 1 ? 'the same problem' : 'the same problems'
  return (
    <div className="flex flex-col gap-2">
      {shared && (
        <div className="flex flex-col gap-1.5 text-[12.5px]">
          <p className="font-medium">{refused === files.length ? `All ${refused} files have ${same}:` : `The ${refused} files that cannot be added have ${same}:`}</p>
          <ProblemList problems={shared} label="Problems of every file that cannot be added" />
        </div>
      )}
      <div className="overflow-x-auto rounded-[var(--radius-card)] border border-border text-fg">
        <table className="w-full border-collapse text-[12.5px]">
          <caption className="sr-only">Checked files</caption>
          <thead className="bg-bg-subtle">
            <tr className="border-b border-border text-left text-[11.5px] font-medium text-muted">
              <th scope="col" className="h-8 px-3">File</th>
              <th scope="col" className="px-3 text-right">Rows</th>
              <th scope="col" className="px-3">Columns matched</th>
              {partitioned && <th scope="col" className="px-3">Partition</th>}
              <th scope="col" className="px-3">Result</th>
            </tr>
          </thead>
          <tbody>
            {files.map((f) => (
              <tr key={f.key} className="border-b border-border align-top last:border-0">
                <td className="max-w-72 break-all px-3 py-2 font-mono" title={f.key}>
                  {names.get(f.key) ?? fileName(f.key)}
                </td>
                <td className="tabular px-3 py-2 text-right">{f.matchedBy ? formatNumber(f.rows) : ''}</td>
                <td className="px-3 py-2 text-muted">{matchedByLabel(f.matchedBy)}</td>
                {partitioned && <td className="px-3 py-2 font-mono text-[12px]">{f.ok ? partitionLabel(f.partition) : ''}</td>}
                <td className="px-3 py-2">
                  {f.ok ? (
                    <Badge tone="success">
                      <CircleCheck className="size-3" aria-hidden /> Can be added
                    </Badge>
                  ) : shared ? (
                    <Badge tone="danger">
                      <TriangleAlert className="size-3" aria-hidden /> Cannot be added
                    </Badge>
                  ) : (
                    <ProblemList problems={f.problems} label={`Problems of ${f.key}`} />
                  )}
                  {(f.warnings?.length ?? 0) > 0 && <WarningList items={f.warnings} label={`Warnings of ${f.key}`} />}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
    </div>
  )
}

function ImportResult({ result }: { result: LoadResult }) {
  const files = result.imported ?? []
  return (
    <section aria-label="Parquet files added" className="flex flex-col gap-3 rounded-[var(--radius-card)] border border-success/40 bg-success-subtle/40 p-4">
      <div role="status" className="flex items-start gap-2">
        <CircleCheck className="mt-0.5 size-4 shrink-0 text-success" aria-hidden />
        <div className="min-w-0 text-[12.5px]">
          <p className="text-[13px] font-semibold">{result.replayed ? 'These files were already added' : 'Parquet files added'}</p>
          <p className="mt-0.5 tabular text-muted">{importSummary(result, formatNumber)}</p>
        </div>
      </div>
      {result.nameMappingSet && (
        <p className="text-[12.5px]">
          The table property <span className="font-mono">schema.name-mapping.default</span> was set, so readers match the columns of files without field ids by name.
        </p>
      )}
      <WarningList items={result.warnings} label="Warnings" />
      {files.length > 0 && (
        <ul className="flex flex-col gap-1 text-[12px]" aria-label="Added files">
          {files.map((f) => (
            <li key={f.path} className="break-all">
              <span className="font-mono">{f.source}</span> <span className="text-muted">→</span> <span className="font-mono text-muted">{f.path}</span> <span className="tabular text-muted">({formatNumber(f.rows)} rows)</span>
            </li>
          ))}
        </ul>
      )}
    </section>
  )
}
