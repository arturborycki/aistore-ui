import { createContext, useCallback, useContext, useEffect, useMemo, useRef, useState, type ReactNode } from 'react'
import { CircleAlert, CircleCheck, Info, X } from 'lucide-react'
import { cn } from '@/lib/cn'

type ToastTone = 'success' | 'error' | 'info'
interface ToastItem {
  id: number
  tone: ToastTone
  title: string
  description?: string
}

interface ToastApi {
  success: (title: string, description?: string) => void
  error: (title: string, description?: string) => void
  info: (title: string, description?: string) => void
}

/** How long a success or info toast stays (errors stay until dismissed). */
export const TOAST_MS = 4500

const Ctx = createContext<ToastApi | null>(null)

export function ToastProvider({ children }: { children: ReactNode }) {
  const [items, setItems] = useState<ToastItem[]>([])
  const seq = useRef(0)
  const dismiss = useCallback((id: number) => setItems((xs) => xs.filter((x) => x.id !== id)), [])
  const push = useCallback((tone: ToastTone, title: string, description?: string) => {
    const id = ++seq.current
    setItems((xs) => [...xs.slice(-3), { id, tone, title, description }])
  }, [])
  const api = useMemo<ToastApi>(
    () => ({
      success: (t, d) => push('success', t, d),
      error: (t, d) => push('error', t, d),
      info: (t, d) => push('info', t, d),
    }),
    [push],
  )
  return (
    <Ctx.Provider value={api}>
      {children}
      {/* Each toast is its own live region (status or alert); the container is not, so nothing is announced twice. */}
      <section aria-label="Notifications" className="pointer-events-none fixed bottom-4 right-4 z-[70] flex w-[360px] max-w-[calc(100vw-2rem)] flex-col gap-2">
        {items.map((t) => (
          <Toast key={t.id} toast={t} onDismiss={dismiss} />
        ))}
      </section>
    </Ctx.Provider>
  )
}

/** One toast. Its timer pauses while it is hovered or holds focus; errors never time out. */
function Toast({ toast: t, onDismiss }: { toast: ToastItem; onDismiss: (id: number) => void }) {
  const [hovered, setHovered] = useState(false)
  const [focused, setFocused] = useState(false)
  const remaining = useRef(TOAST_MS)
  const paused = hovered || focused
  useEffect(() => {
    if (t.tone === 'error' || paused) return
    const start = Date.now()
    const timer = window.setTimeout(() => onDismiss(t.id), remaining.current)
    return () => {
      window.clearTimeout(timer)
      remaining.current -= Date.now() - start
    }
  }, [t.id, t.tone, paused, onDismiss])
  return (
    <div
      role={t.tone === 'error' ? 'alert' : 'status'}
      className="pointer-events-auto flex items-start gap-3 rounded-[var(--radius-card)] border border-border bg-bg p-3 shadow-pop animate-slide-in"
      onMouseEnter={() => setHovered(true)}
      onMouseLeave={() => setHovered(false)}
      onFocus={() => setFocused(true)}
      onBlur={(e) => !e.currentTarget.contains(e.relatedTarget as Node | null) && setFocused(false)}
    >
      {t.tone === 'success' && <CircleCheck className="mt-0.5 size-4 shrink-0 text-success" aria-hidden />}
      {t.tone === 'error' && <CircleAlert className="mt-0.5 size-4 shrink-0 text-danger" aria-hidden />}
      {t.tone === 'info' && <Info className="mt-0.5 size-4 shrink-0 text-info" aria-hidden />}
      <div className="min-w-0 flex-1">
        <p className="text-[13px] font-medium">{t.title}</p>
        {t.description && <p className={cn('mt-0.5 break-words text-[12px] text-muted')}>{t.description}</p>}
      </div>
      <button onClick={() => onDismiss(t.id)} className="rounded p-0.5 text-muted hover:text-fg" aria-label="Dismiss">
        <X className="size-3.5" />
      </button>
    </div>
  )
}

export function useToast() {
  const v = useContext(Ctx)
  if (!v) throw new Error('useToast outside ToastProvider')
  return v
}
