import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { useAuth } from '@/auth/AuthContext'
import { isAbort, loadCapabilities, previewLoad, previewSampleOf, uploadCreateLoad, uploadLoad, type CsvOptions, type LoadCapabilities, type LoadFormat, type LoadPlan, type LoadResult, type UploadCallbacks, type UploadHandle, type XlsxOptions } from '@/lib/load'
import type { Namespace } from '@/lib/namespace'

/** What loading the server allows (off when /auth/me does not report it). */
export function useLoadCapabilities(): LoadCapabilities {
  const { me } = useAuth()
  return useMemo(() => loadCapabilities(me), [me])
}

// A File cannot be part of a query key (it serialises to {}): number them.
const fileIds = new WeakMap<Blob, number>()
let fileSeq = 0
function fileKey(f: Blob | null): number {
  if (!f) return 0
  let id = fileIds.get(f)
  if (id == null) {
    id = ++fileSeq
    fileIds.set(f, id)
  }
  return id
}

/** The value, once it has stopped changing for `ms` (compared as JSON). */
export function useDebounced<T>(value: T, ms: number): T {
  const key = JSON.stringify(value)
  const [out, setOut] = useState(key)
  useEffect(() => {
    const t = window.setTimeout(() => setOut(key), ms)
    return () => window.clearTimeout(t)
  }, [key, ms])
  return useMemo(() => JSON.parse(out) as T, [out])
}

/**
 * Previews a file: sends its sample with the options and returns the
 * inferred schema, sample rows and warnings (and, with `table`, the proposed
 * mapping). Runs again when the file or an option changes; text options are
 * debounced. The last answer for the same file stays shown meanwhile.
 */
export function useLoadPreview(args: { cluster: string; wh: string; ns: Namespace; file: File | null; format: LoadFormat | null; csv: CsvOptions; xlsx?: XlsxOptions; table?: string; formatVersion?: number }) {
  const { cluster, wh, ns, file, format, table, formatVersion } = args
  const csv = useDebounced(args.csv, 350)
  const xlsx = format === 'xlsx' ? (args.xlsx ?? {}) : null
  const id = fileKey(file)
  return useQuery({
    queryKey: ['load-preview', cluster, wh, ns.join('\u001f'), id, format, format === 'csv' ? csv : xlsx, table ?? '', table ? 0 : (formatVersion ?? 0)],
    queryFn: async ({ signal }) => {
      const { sample, ranges } = await previewSampleOf(file!, format!)
      return previewLoad(
        cluster,
        wh,
        ns,
        { format: format!, csv: format === 'csv' ? csv : {}, fileSize: file!.size, table, formatVersion: table ? undefined : formatVersion, ...(xlsx ? { xlsx } : {}), ...(ranges ? { ranges } : {}) },
        sample,
        signal,
      )
    },
    enabled: !!file && !!format,
    retry: false,
    staleTime: Infinity,
    gcTime: 60_000,
    placeholderData: (prev, prevQuery) => (prevQuery?.queryKey[4] === id ? prev : undefined),
  })
}

export type UploadPhase = 'idle' | 'uploading' | 'committing' | 'done' | 'failed'

export interface UploadState {
  phase: UploadPhase
  sent: number
  total: number
  result?: LoadResult
  error?: unknown
}

const IDLE: UploadState = { phase: 'idle', sent: 0, total: 0 }

/** Where an upload goes: into an existing table, or into a table created by the same commit. */
export type UploadTarget = { cluster: string; wh: string; ns: Namespace; plan: LoadPlan; file: File } & ({ table: string; create?: undefined } | { create: Record<string, unknown>; table?: undefined })

/**
 * One upload at a time: progress of the bytes sent, then "committing" until
 * the server answers. Unmounting (e.g. leaving the page) aborts it.
 */
export function useLoadUpload() {
  const [state, setState] = useState<UploadState>(IDLE)
  const handle = useRef<UploadHandle | null>(null)
  useEffect(() => () => handle.current?.abort(), [])

  const start = useCallback(async (a: UploadTarget): Promise<{ result: LoadResult; error?: undefined } | { result?: undefined; error: unknown }> => {
    setState({ phase: 'uploading', sent: 0, total: a.file.size })
    const cb: UploadCallbacks = {
      onProgress: (sent, total) => setState((s) => (s.phase === 'uploading' ? { ...s, sent, total: total || s.total } : s)),
      onSent: () => setState((s) => (s.phase === 'uploading' ? { ...s, phase: 'committing', sent: s.total } : s)),
    }
    const h = a.create ? uploadCreateLoad(a.cluster, a.wh, a.ns, a.create, a.plan, a.file, cb) : uploadLoad(a.cluster, a.wh, a.ns, a.table, a.plan, a.file, cb)
    handle.current = h
    try {
      const result = await h.promise
      setState((s) => ({ ...s, phase: 'done', result }))
      return { result }
    } catch (error) {
      setState((s) => ({ ...s, phase: 'failed', error }))
      return { error }
    } finally {
      if (handle.current === h) handle.current = null
    }
  }, [])

  const cancel = useCallback(() => handle.current?.abort(), [])
  const reset = useCallback(() => setState(IDLE), [])
  const running = state.phase === 'uploading' || state.phase === 'committing'
  const cancelled = state.phase === 'failed' && isAbort(state.error)
  return { ...state, running, cancelled, start, cancel, reset }
}
