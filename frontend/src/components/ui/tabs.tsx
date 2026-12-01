import * as T from '@radix-ui/react-tabs'
import { useLayoutEffect, useRef, type ReactNode } from 'react'
import { ChevronLeft, ChevronRight } from 'lucide-react'
import { cn } from '@/lib/cn'
import { useScrollEdges } from './scroll-x'

export const Tabs = T.Root

/**
 * A tab strip that scrolls horizontally when the tabs do not fit, with fades
 * and scroll buttons at the clipped edges. (Keyboard users move with the
 * arrow keys; the focused tab scrolls into view.)
 */
export function TabsList({ children, className }: { children: ReactNode; className?: string }) {
  const ref = useRef<HTMLDivElement>(null)
  // Start with the selected tab visible (e.g. a deep link to the last tab).
  useLayoutEffect(() => {
    const el = ref.current
    const active = el?.querySelector<HTMLElement>('[role="tab"][data-state="active"]')
    if (el && active && active.offsetLeft + active.offsetWidth > el.clientWidth) el.scrollLeft = active.offsetLeft - el.clientWidth / 3
  }, [])
  const edges = useScrollEdges(ref)
  const scroll = (dir: 1 | -1) => ref.current?.scrollBy({ left: dir * ref.current.clientWidth * 0.6, behavior: 'smooth' })
  const fade = 'pointer-events-none absolute top-0 bottom-px flex w-14 items-center'
  const btn = 'pointer-events-auto flex size-6 items-center justify-center rounded-full border border-border bg-bg text-muted shadow-sm hover:text-fg [&_svg]:size-3.5'
  return (
    <div className="relative">
      <T.List
        ref={ref}
        className={cn(
          // The baseline is an inset shadow so the tabs' 2px indicator can sit on it without overflowing the scroller.
          'flex items-center gap-1 overflow-x-auto shadow-[inset_0_-1px_0_var(--border)] [scrollbar-width:none] [&::-webkit-scrollbar]:hidden',
          className,
        )}
      >
        {children}
      </T.List>
      {edges.start && (
        <div className={cn(fade, 'left-0 justify-start bg-linear-to-r from-bg via-bg/90 to-transparent')}>
          <button type="button" tabIndex={-1} aria-hidden className={btn} onClick={() => scroll(-1)}>
            <ChevronLeft />
          </button>
        </div>
      )}
      {edges.end && (
        <div className={cn(fade, 'right-0 justify-end bg-linear-to-l from-bg via-bg/90 to-transparent')}>
          <button type="button" tabIndex={-1} aria-hidden className={btn} onClick={() => scroll(1)}>
            <ChevronRight />
          </button>
        </div>
      )}
    </div>
  )
}

export function TabsTrigger({ value, children, icon, count }: { value: string; children: ReactNode; icon?: ReactNode; count?: number }) {
  return (
    <T.Trigger
      value={value}
      className={cn(
        'relative flex h-9 shrink-0 items-center gap-1.5 whitespace-nowrap border-b-2 border-transparent px-2.5 text-[13px] text-muted transition-colors',
        'hover:text-fg focus-visible:outline-offset-[-2px] data-[state=active]:border-accent data-[state=active]:font-medium data-[state=active]:text-fg [&_svg]:size-4',
      )}
    >
      {icon}
      {children}
      {count != null && <span className="rounded-full bg-surface px-1.5 text-[11px] tabular text-muted">{count}</span>}
    </T.Trigger>
  )
}

export function TabsContent({ value, children, className }: { value: string; children: ReactNode; className?: string }) {
  return (
    <T.Content value={value} className={cn('pt-4 focus:outline-none data-[state=active]:animate-slide-in', className)}>
      {children}
    </T.Content>
  )
}
