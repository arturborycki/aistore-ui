import { useLayoutEffect, useRef, useState, type ReactNode, type RefObject } from 'react'
import { cn } from '@/lib/cn'

/** Whether a horizontal scroller has hidden content before / after its visible part. */
export function useScrollEdges(ref: RefObject<HTMLElement | null>) {
  const [edges, setEdges] = useState({ start: false, end: false })
  useLayoutEffect(() => {
    const el = ref.current
    if (!el) return
    const update = () => {
      const start = el.scrollLeft > 1
      const end = el.scrollLeft + el.clientWidth < el.scrollWidth - 1
      setEdges((e) => (e.start === start && e.end === end ? e : { start, end }))
    }
    update()
    el.addEventListener('scroll', update, { passive: true })
    const ro = typeof ResizeObserver === 'undefined' ? null : new ResizeObserver(update)
    ro?.observe(el)
    if (el.firstElementChild) ro?.observe(el.firstElementChild)
    return () => {
      el.removeEventListener('scroll', update)
      ro?.disconnect()
    }
  }, [ref])
  return edges
}

/**
 * A horizontal scroller that shows a shadow at each edge that hides content.
 * `scrollRef` / `scrollClassName` reach the scrolling element (e.g. to also
 * scroll vertically).
 */
export function ScrollX({ children, className, scrollRef, scrollClassName }: { children: ReactNode; className?: string; scrollRef?: RefObject<HTMLDivElement | null>; scrollClassName?: string }) {
  const own = useRef<HTMLDivElement>(null)
  const ref = scrollRef ?? own
  const { start, end } = useScrollEdges(ref)
  const shade = 'pointer-events-none absolute inset-y-0 z-[2] w-8 from-black/15 to-transparent dark:from-black/60'
  return (
    <div className={cn('relative overflow-hidden', className)}>
      <div ref={ref} className={cn('overflow-x-auto', scrollClassName)}>
        {children}
      </div>
      {start && <div aria-hidden className={cn(shade, 'left-0 bg-linear-to-r')} />}
      {end && <div aria-hidden className={cn(shade, 'right-0 bg-linear-to-l')} />}
    </div>
  )
}
