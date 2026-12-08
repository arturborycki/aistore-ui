import { useEffect, useMemo, useRef, useState } from 'react'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { Link, useNavigate, useParams, useSearchParams } from 'react-router'
import { Code, Plus, Trash2 } from 'lucide-react'
import { Button } from '@/components/ui/button'
import { EntityBadgeIcon } from '@/components/ui/entity-icon'
import { Field, Input, Label } from '@/components/ui/input'
import { JsonView } from '@/components/ui/json-view'
import { Card, CardHeader, PageHeader } from '@/components/ui/layout'
import { Skeleton } from '@/components/ui/skeleton'
import { InlineError } from '@/components/ui/states'
import { useToast } from '@/components/ui/toast'
import { UnsavedChangesDialog, useUnsavedChanges } from '@/components/ui/unsaved-changes'
import { createTable } from '@/lib/catalog'
import { cn } from '@/lib/cn'
import { assignPartitionFieldIds, type SpecFieldDraft } from '@/lib/commits'
import { formatNumber } from '@/lib/format'
import type { SortField } from '@/lib/iceberg'
import { canLoad, describeLoadError, hasFeature, loadTypeProblem, withoutV3Sources, newLoadId, unloadableKinds, v3LoadKind, type GeoEncoding, type LoadFormat, type LoadPlan, type LoadResult, type PreviewResponse } from '@/lib/load'
import { decodeNamespaceParam, namespaceLabel } from '@/lib/namespace'
import { newField, toIcebergFields, validateFields } from '@/lib/schemaModel'
import { paths } from '@/layout/paths'
import { useCluster } from '@/layout/useCluster'
import { validateDrafts } from '@/features/namespaces/PropertiesEditor'
import { invalidateCluster } from '@/features/warehouses/WarehouseDialogs'
import { LoadDataDialog } from '@/features/load/LoadDataDialog'
import {
  CsvOptionsPanel,
  csvFormFor,
  DEFAULT_CSV,
  DEFAULT_SKIP,
  DEFAULT_XLSX,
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
  WarningList,
  XlsxOptionsPanel,
  type CsvForm,
  type SkipForm,
  type XlsxForm,
} from '@/features/load/LoadParts'
import { createMapping, mergeInferred, needsEncoding, v3Hint, type FileSchemaState } from '@/features/load/mapping'
import { useLoadCapabilities, useLoadPreview, useLoadUpload } from '@/features/load/useLoad'
import { PartitionFieldsEditor, partitionProblems, SortFieldsEditor, sourceColumns } from './LayoutEditors'
import { SchemaEditor, type DraftField } from './SchemaEditor'

const NAME_RE = /^[a-z0-9_]{1,250}$/
const byteLen = (s: string) => new TextEncoder().encode(s).length
const FORBIDDEN_PROP = (k: string) =>
  k.startsWith('write.data.path') ||
  (k.startsWith('write.metadata.') && !['write.metadata.compression-codec', 'write.metadata.metrics.default', 'write.metadata.previous-versions-max', 'write.metadata.delete-after-commit.enabled'].includes(k))

function initialFields(): DraftField[] {
  const id = newField('id', { kind: 'primitive', name: 'long' })
  id.required = true
  return [id, newField('created_at', { kind: 'primitive', name: 'timestamptz' }), newField('payload', { kind: 'primitive', name: 'string' })]
}

/** A table name suggested by a file name: orders-2026.csv.gz → orders_2026. */
export function tableNameFor(fileName: string): string {
  const base = fileName.replace(/(\.gz)?$/i, '').replace(/\.[^.]*$/, '')
  return base
    .toLowerCase()
    .replace(/[^a-z0-9_]+/g, '_')
    .replace(/^_+|_+$/g, '')
    .slice(0, 250)
}

/**
 * Create an Iceberg table: schema (with nested types), partition spec,
 * sort order, format version and properties. AIStor manages the location
 * and does not support column default values; both are enforced here and
 * again by the server.
 *
 * From a file (DATA_LOADING §3.1, ?source=file): the schema is prefilled from
 * the file's inferred schema. "Create and load" sends the CreateTable
 * request and the file to the create-and-load route, which creates the table
 * and loads the rows in one commit, so a failed load creates nothing
 * (feature "createAndLoad"). On a server without it, the table is created
 * first and the file streamed into it; a failed load then keeps the (empty)
 * table and offers "Load again".
 */
export function CreateTablePage() {
  const cluster = useCluster()
  const params = useParams()
  const wh = params.wh!
  const ns = useMemo(() => decodeNamespaceParam(params.ns), [params.ns])
  const navigate = useNavigate()
  const qc = useQueryClient()
  const toast = useToast()
  const [search, setSearch] = useSearchParams()
  const caps = useLoadCapabilities()
  const fileAllowed = canLoad(caps)
  const fromFile = fileAllowed && search.get('source') === 'file'
  const canSkip = hasFeature(caps, 'skipBadRows')
  const canShred = hasFeature(caps, 'variantShredding')
  const oneCommit = hasFeature(caps, 'createAndLoad')
  // From a file, offer only the v3 types this server can load.
  const exclude = fromFile ? unloadableKinds(caps) : undefined

  const [name, setName] = useState('')
  // From a file, the schema stays empty until the file is read.
  const [fields, setFields] = useState<DraftField[]>(() => (fromFile ? [] : initialFields()))
  const [spec, setSpec] = useState<SpecFieldDraft[]>([])
  const [order, setOrder] = useState<SortField[]>([])
  const [formatVersion, setFormatVersion] = useState(2)
  const [props, setProps] = useState<{ id: number; key: string; value: string }[]>([
    { id: 1, key: 'write.format.default', value: 'parquet' },
    { id: 2, key: 'write.parquet.compression-codec', value: 'zstd' },
  ])
  const [showJson, setShowJson] = useState(false)
  const [touched, setTouched] = useState(false)

  // ---- from a file
  const [file, setFile] = useState<File | null>(null)
  const [format, setFormat] = useState<LoadFormat | null>(null)
  const [csv, setCsv] = useState<CsvForm>(DEFAULT_CSV)
  const [xlsx, setXlsx] = useState<XlsxForm>(DEFAULT_XLSX)
  const [fileMeta, setFileMeta] = useState<Omit<FileSchemaState, 'fields'> | null>(null)
  const [skip, setSkip] = useState<SkipForm>(DEFAULT_SKIP)
  const [shred, setShred] = useState(false)
  /** field uid → how its file column writes geometries */
  const [encodings, setEncodings] = useState<Record<string, GeoEncoding>>({})
  const [created, setCreated] = useState<string | null>(null)
  /** a load whose result has more to show than the toast (skipped rows) */
  const [done, setDone] = useState<LoadResult | null>(null)
  const [reloading, setReloading] = useState(false)
  const [dialogRunning, setDialogRunning] = useState(false)
  const preview = useLoadPreview({ cluster, wh, ns, file: fromFile ? file : null, format, csv: toCsvOptions(csv), xlsx: toXlsxOptions(xlsx), formatVersion })
  const upload = useLoadUpload()
  const leave = useUnsavedChanges(upload.running || dialogRunning)

  // Prefill (or update) the schema from each new inference.
  const applied = useRef<PreviewResponse | undefined>(undefined)
  useEffect(() => {
    const d = preview.data
    if (!fromFile || !d || d === applied.current) return
    applied.current = d
    const next = mergeInferred(fileMeta ? { fields, ...fileMeta } : null, d.schema)
    setFields(next.fields)
    setFileMeta({ origin: next.origin, inferred: next.inferred })
  }, [fromFile, preview.data, fields, fileMeta])

  const chooseFile = (f: File | null, fmt: LoadFormat | null) => {
    setFile(f)
    setFormat(fmt)
    setFileMeta(null)
    setEncodings({})
    applied.current = undefined
    setXlsx(DEFAULT_XLSX)
    if (f) {
      setCsv(csvFormFor(f.name))
      if (!name) setName(tableNameFor(f.name))
    }
  }

  const setSource = (s: 'empty' | 'file') => {
    const p = new URLSearchParams(search)
    if (s === 'file') p.set('source', 'file')
    else p.delete('source')
    setSearch(p, { replace: true })
    if (s === 'file' && !fromFile) setFields([])
    if (s === 'empty' && fromFile) {
      setFields(initialFields())
      setFileMeta(null)
      applied.current = undefined
    }
  }

  const schemaProblems = validateFields(fields, { formatVersion })
  const built = useMemo(() => toIcebergFields(fields, 1), [fields])
  const cols = useMemo(() => sourceColumns({ fields: built.fields }), [built])
  const specProblems = partitionProblems(spec, cols)
  const propProblem =
    validateDrafts(props.map((p) => ({ ...p, origKey: undefined }))) ??
    props.map((p) => (FORBIDDEN_PROP(p.key) ? `Property "${p.key}" is managed by AIStor or unsupported` : byteLen(p.value) > 2048 ? `Value of "${p.key}" exceeds 2 KB` : null)).find(Boolean) ??
    null
  const nameError = name && !NAME_RE.test(name) ? 'Use 1–250 lowercase letters, digits and underscores' : null
  const fileProblems: string[] = []
  if (fromFile) {
    if (!file) fileProblems.push('Choose a file to load')
    else if (caps.maxBytes > 0 && file.size > caps.maxBytes) fileProblems.push('The file is larger than the server accepts')
    else if (preview.isError) fileProblems.push('The file could not be read; see above')
    else if (!preview.data || preview.isFetching) fileProblems.push('Wait for the file preview')
    for (const f of fields) {
      const col = fileMeta?.origin.get(f.uid)
      if (!col && f.required) fileProblems.push(`"${f.name}" is not in the file, so it must be optional`)
      if (col && f.type.kind === 'primitive' && f.type.name === 'unknown') fileProblems.push(`"${f.name}": choose a type (unknown columns cannot hold data)`)
      const typeProblem = col && f.type.kind === 'primitive' ? loadTypeProblem(caps, f.type.name, formatVersion) : null
      if (typeProblem) fileProblems.push(`"${f.name}": ${typeProblem}`)
    }
    const sp = canSkip ? skipProblem(skip) : null
    if (sp) fileProblems.push(sp)
  }
  const problems = [...(nameError ? [nameError] : []), ...(name ? [] : ['Table name is required']), ...fileProblems, ...schemaProblems.map((p) => p.message), ...specProblems, ...(propProblem ? [propProblem] : [])]

  const body = useMemo(() => {
    // Build against a synthetic metadata so partition field ids start at 1000.
    const specFields = assignPartitionFieldIds({ 'partition-specs': [], 'last-partition-id': 999 } as never, spec)
    const properties = Object.fromEntries(props.filter((p) => p.key).map((p) => [p.key, p.value]))
    properties['format-version'] = String(formatVersion)
    const b: Record<string, unknown> = {
      name,
      schema: { type: 'struct', 'schema-id': 0, fields: built.fields },
      'partition-spec': { 'spec-id': 0, fields: specFields },
      properties,
    }
    if (order.length) b['write-order'] = { 'order-id': 1, fields: order }
    return b
  }, [name, built, spec, order, props, formatVersion])

  const create = useMutation({ mutationFn: () => createTable(cluster, wh, ns, body) })

  const createEmpty = () =>
    create.mutate(undefined, {
      onSuccess: () => {
        invalidateCluster(qc, cluster)
        toast.success('Table created', `${namespaceLabel(ns)}.${name}`)
        navigate(paths.table(cluster, wh, ns, name), { replace: true })
      },
    })

  const openLoaded = (table: string) => {
    // The load just ended; the guard may not have seen it yet.
    leave.allowLeave()
    navigate(paths.table(cluster, wh, ns, table, 'preview'), { replace: true })
  }

  const planFor = (fmt: LoadFormat, f: File, schemaId: number): LoadPlan => ({
    format: fmt,
    csv: fmt === 'csv' ? toCsvOptions(csv) : {},
    ...(fmt === 'xlsx' ? { xlsx: toXlsxOptions(xlsx) } : {}),
    schemaId,
    mapping: createMapping(fields, fileMeta?.origin ?? new Map(), encodings),
    loadId: newLoadId(),
    fileSize: f.size,
    fileSchema: preview.data?.schema,
    ...(canSkip ? skipPlan(skip) : {}),
    ...(showShred && shred ? { shredVariants: true } : {}),
  })

  const loaded = (table: string, result: LoadResult) => {
    invalidateCluster(qc, cluster)
    toast.success('Table created and loaded', `${namespaceLabel(ns)}.${table}: ${resultSummary(result)}`)
    // Skipped rows stay on this page until the user opens the table.
    if (resultHasReport(result)) setDone(result)
    else openLoaded(table)
  }

  const createAndLoad = async () => {
    if (!file || !format) return
    if (oneCommit) {
      // One commit: the server creates the table with its first snapshot, or nothing.
      const table = name
      const r = await upload.start({ cluster, wh, ns, create: body, file, plan: planFor(format, file, 0) })
      if (r.result) {
        setCreated(table)
        loaded(table, r.result)
      }
      return
    }
    let res
    try {
      res = await create.mutateAsync()
    } catch {
      return // shown from create.error
    }
    invalidateCluster(qc, cluster)
    setCreated(name)
    const r = await upload.start({ cluster, wh, ns, table: name, file, plan: planFor(format, file, res.metadata['current-schema-id']) })
    if (r.result) loaded(name, r.result)
  }

  const locked = create.isPending || !!created || upload.running
  const failure = upload.phase === 'failed' ? describeLoadError(upload.error, caps.maxBytes) : null
  const data = fromFile ? preview.data : undefined
  // Columns read from the file into variant, geometry or geography columns.
  const fileTypes = new Map((data?.schema?.fields ?? []).map((f) => [f.name, f.type]))
  const v3Columns = fromFile && format && fileMeta
    ? fields.flatMap((f) => {
        const col = fileMeta.origin.get(f.uid)
        const type = f.type.kind === 'primitive' ? f.type.name : undefined
        return col && v3LoadKind(type) ? [{ field: f, col, type: type!, fileType: fileTypes.get(col) }] : []
      })
    : []
  // Shredding applies to the variant columns read from the file (v3).
  const showShred = canShred && formatVersion >= 3 && v3Columns.some((c) => c.type === 'variant')

  return (
    <div className="flex flex-col gap-5">
      <PageHeader
        icon={<EntityBadgeIcon kind="table" />}
        title="Create table"
        subtitle={
          <span className="font-mono">
            {wh}.{namespaceLabel(ns)}
          </span>
        }
        actions={
          <Button variant="outline" onClick={() => setShowJson((v) => !v)} aria-pressed={showJson}>
            <Code /> {showJson ? 'Hide' : 'Show'} request
          </Button>
        }
      />

      {fileAllowed && (
        <div className="flex flex-wrap items-center gap-3">
          <span className="text-[12px] font-medium text-muted" id="create-source">
            Start from
          </span>
          <div className="flex gap-0.5 rounded-[var(--radius-control)] bg-surface p-0.5 text-[12px]" role="radiogroup" aria-labelledby="create-source">
            {(['empty', 'file'] as const).map((s) => {
              const on = (s === 'file') === fromFile
              return (
                <button
                  key={s}
                  role="radio"
                  aria-checked={on}
                  disabled={locked}
                  onClick={() => setSource(s)}
                  className={cn('h-7 rounded-[4px] px-3 text-muted disabled:opacity-60', on && 'bg-bg font-medium text-fg shadow-sm')}
                >
                  {s === 'file' ? 'From a file' : 'Empty schema'}
                </button>
              )
            })}
          </div>
        </div>
      )}

      <div className={cn('grid gap-5', showJson && 'xl:grid-cols-[minmax(0,1fr)_420px]')}>
        <fieldset className="m-0 flex min-w-0 flex-col gap-5 border-0 p-0" disabled={locked}>
          {fromFile && (
            <Card>
              <CardHeader title="File" description="The schema below is inferred from a sample: the first 4 MiB of a CSV or NDJSON file, the footer of a Parquet file, or the first rows of an Excel sheet." />
              <div className="flex flex-col gap-4 p-4">
                <FilePicker caps={caps} file={file} format={format} onFile={chooseFile} onFormat={setFormat} disabled={locked} />
                {file && format === 'csv' && <CsvOptionsPanel value={csv} onChange={setCsv} disabled={locked} />}
                {file && format === 'xlsx' && <XlsxOptionsPanel value={xlsx} onChange={setXlsx} sheets={data?.sheets} disabled={locked} />}
                {file && canSkip && <SkipBadRowsOption value={skip} onChange={setSkip} disabled={locked} />}
                {file && format && preview.isError && (
                  <Notice tone="danger">
                    <span className="font-medium">{describeLoadError(preview.error, caps.maxBytes).title}: </span>
                    {describeLoadError(preview.error, caps.maxBytes).message}
                  </Notice>
                )}
                {file && format && !preview.isError && !data && (
                  <div className="flex flex-col gap-2" role="status" aria-label="Reading the file">
                    <Skeleton className="h-8" />
                    <Skeleton className="h-24" />
                  </div>
                )}
                {data && (
                  <div className={cn('flex flex-col gap-3 transition-opacity', preview.isFetching && 'opacity-60')} aria-busy={preview.isFetching}>
                    <p className="text-[12.5px] text-muted">
                      {data.columns.length} column{data.columns.length === 1 ? '' : 's'}
                      {data.rowCount >= 0 && <> · {formatNumber(data.rowCount)} rows</>}
                      {data.rows.length > 0 && <> · showing {data.rows.length} sample rows</>}
                    </p>
                    <WarningList items={withoutV3Sources(data.warnings, v3Columns.map((c) => c.col))} label="Warnings" />
                    <SampleRows columns={data.columns} rows={data.rows} caption="Sample rows of the file" />
                  </div>
                )}
              </div>
            </Card>
          )}

          <Card>
            <CardHeader title="Basics" />
            <div className="grid gap-4 p-4 md:grid-cols-[minmax(0,1fr)_220px]">
              <Field label="Table name" error={nameError} hint="Lowercase letters, digits and underscores. AIStor chooses the storage location.">
                {(p) => <Input {...p} value={name} onChange={(e) => setName(e.target.value)} className="font-mono" placeholder="orders" autoFocus spellCheck={false} />}
              </Field>
              <div className="flex flex-col gap-1.5">
                <Label htmlFor="fv">Iceberg format version</Label>
                <select id="fv" value={formatVersion} onChange={(e) => setFormatVersion(Number(e.target.value))} className="h-8 rounded-[var(--radius-control)] border border-border-control bg-bg px-2 text-[13px]">
                  <option value={2}>v2 (widest engine support)</option>
                  <option value={3}>v3 (row lineage, new types)</option>
                </select>
                <span className="text-[11.5px] text-subtle">
                  {formatVersion >= 3 ? 'Adds the types timestamp_ns, timestamptz_ns, variant, geometry, geography and unknown.' : 'v3 adds nanosecond timestamps, variant, geometry and geography.'}
                </span>
              </div>
            </div>
          </Card>

          <Card>
            <CardHeader
              title="Schema"
              description={
                fromFile
                  ? 'Inferred from the file; every column is optional until you mark it required. Rename and retype freely: each column still reads its file column. Columns you add are null.'
                  : 'Nested structs, lists and maps are supported. Column default values are not supported by AIStor.'
              }
            />
            <div className="p-3">
              {fromFile && !fileMeta ? (
                <p className="px-1 py-6 text-center text-[12.5px] text-subtle">Choose a file to infer the schema.</p>
              ) : (
                <SchemaEditor fields={fields} onChange={setFields} problems={touched ? schemaProblems : []} formatVersion={formatVersion} exclude={exclude} />
              )}
              {format && v3Columns.length > 0 && (
                <div className="mt-3 flex flex-col gap-2 rounded-[var(--radius-card)] border border-border p-3" role="group" aria-label="Variant and geometry columns">
                  <h3 className="text-[11px] font-medium uppercase tracking-wide text-subtle">Variant and geometry columns</h3>
                  {v3Columns.map(({ field: f, col, type, fileType }) => (
                    <div key={f.uid} className="flex flex-wrap items-center gap-x-3 gap-y-1 text-[12.5px]">
                      <span className="font-mono">
                        {f.name || col} ← {col}
                      </span>
                      {v3LoadKind(type) !== 'variant' && needsEncoding(format, fileType) && (
                        <GeoEncodingSelect label={`Geometry encoding for ${f.name || col}`} value={encodings[f.uid] ?? ''} onChange={(v) => setEncodings((e) => ({ ...e, [f.uid]: v }))} disabled={locked} />
                      )}
                      <span className="text-[12px] text-subtle">{v3Hint(type, format, fileType)}</span>
                    </div>
                  ))}
                  {showShred && <ShredVariantsOption value={shred} onChange={setShred} disabled={locked} />}
                </div>
              )}
            </div>
          </Card>

          <div className="grid gap-5 xl:grid-cols-2">
            <Card>
              <CardHeader title="Partitioning" description="Hidden partitioning: queries filter on the column, not the partition." />
              <div className="p-4">
                <PartitionFieldsEditor cols={cols} value={spec} onChange={setSpec} />
              </div>
            </Card>
            <Card>
              <CardHeader title="Sort order" description="Optional clustering of rows within data files." />
              <div className="p-4">
                <SortFieldsEditor cols={cols} value={order} onChange={setOrder} />
              </div>
            </Card>
          </div>

          <Card>
            <CardHeader title="Properties" />
            <div className="flex flex-col gap-2 p-4">
              {props.map((p, i) => (
                <div key={p.id} className="flex items-center gap-2">
                  <Input aria-label="Property key" value={p.key} onChange={(e) => setProps((ps) => ps.map((x, j) => (j === i ? { ...x, key: e.target.value } : x)))} className="font-mono text-[12px]" placeholder="key" />
                  <Input aria-label={`Value for ${p.key || 'property'}`} value={p.value} onChange={(e) => setProps((ps) => ps.map((x, j) => (j === i ? { ...x, value: e.target.value } : x)))} className="font-mono text-[12px]" placeholder="value" />
                  <Button size="icon-sm" variant="ghost" aria-label="Remove property" onClick={() => setProps((ps) => ps.filter((_, j) => j !== i))}>
                    <Trash2 />
                  </Button>
                </div>
              ))}
              <div>
                <Button size="sm" variant="ghost" onClick={() => setProps((ps) => [...ps, { id: Date.now(), key: '', value: '' }])}>
                  <Plus /> Add property
                </Button>
              </div>
            </div>
          </Card>
        </fieldset>

        {showJson && (
          <Card className="self-start xl:sticky xl:top-4">
            <CardHeader title="CreateTable request" description="Sent to AIStor with your credentials" />
            <div className="max-h-[70vh] overflow-auto p-3">
              <JsonView value={body} defaultDepth={3} />
            </div>
          </Card>
        )}
      </div>

      <div className="sticky bottom-0 -mx-6 flex flex-col gap-2 border-t border-border bg-bg/95 px-6 py-3 backdrop-blur">
        {touched && problems.length > 0 && !created && (
          <ul className="text-[12.5px] text-warning">
            {problems.slice(0, 4).map((p, i) => (
              <li key={i}>• {p}</li>
            ))}
            {problems.length > 4 && <li>• …and {problems.length - 4} more</li>}
          </ul>
        )}
        <InlineError error={create.error} />
        {upload.running && <LoadProgress state={upload} onCancel={upload.cancel} />}
        {!created && failure && (
          // The create-and-load route commits the table with its rows, or nothing.
          <LoadFailurePanel
            failure={{
              ...failure,
              title: failure.cancelled ? 'Load cancelled' : failure.title,
              message: `Nothing was created: the table is created only together with its rows. ${failure.cancelled ? '' : failure.message}`.trim(),
            }}
          />
        )}
        {created && done && (
          <LoadResultPanel
            result={done}
            title={`Table ${created} created and loaded`}
            actions={
              <Button size="sm" variant="primary" onClick={() => openLoaded(created)}>
                Open table
              </Button>
            }
          />
        )}
        {created && failure && (
          <LoadFailurePanel
            failure={{
              ...failure,
              message: `The table ${created} was created, but ${failure.cancelled ? 'the load was cancelled' : 'no rows were loaded'}. ${failure.message}`,
            }}
            actions={
              <>
                <Link to={paths.table(cluster, wh, ns, created)} className="inline-flex h-7 items-center rounded-[var(--radius-control)] border border-border bg-bg px-2.5 text-[12px] font-medium hover:bg-surface">
                  Open table
                </Link>
                <Button size="sm" variant="primary" onClick={() => setReloading(true)}>
                  Load again…
                </Button>
              </>
            }
          />
        )}
        {!created && (
          <div className="flex items-center justify-end gap-2">
            <Button variant="ghost" onClick={() => navigate(-1)} disabled={upload.running}>
              Cancel
            </Button>
            <Button
              variant="primary"
              loading={create.isPending || upload.running}
              onClick={() => {
                setTouched(true)
                if (problems.length > 0) return
                if (fromFile) void createAndLoad()
                else createEmpty()
              }}
            >
              {fromFile ? 'Create and load' : 'Create table'}
            </Button>
          </div>
        )}
      </div>

      {created && reloading && (
        <LoadDataDialog
          cluster={cluster}
          wh={wh}
          ns={ns}
          table={created}
          initialFile={file}
          initialCsv={csv}
          initialXlsx={xlsx}
          guard={false}
          onRunningChange={setDialogRunning}
          onOpenChange={setReloading}
          onLoaded={() => openLoaded(created)}
        />
      )}
      <UnsavedChangesDialog blocker={leave.blocker} description="A load is running. Leaving the page cancels it; nothing is committed." />
    </div>
  )
}
