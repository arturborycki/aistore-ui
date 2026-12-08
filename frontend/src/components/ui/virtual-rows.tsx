import type { RefObject } from 'react'
import { measureElement, useVirtualizer } from '@tanstack/react-virtual'

/** Lists longer than this render only the rows in view (plus a margin); shorter ones render every row. */
export const VIRTUAL_MIN = 200

/**
 * Windowing for table rows in the scroll container `scrollRef`: only the
 * rows in view plus `overscan` are rendered, between two spacer rows of
 * `padTop` / `padBottom` pixels, so the table keeps its native layout and
 * semantics. Rows are measured once rendered (`measure` as their ref, with
 * `data-index`), so they may differ in height. Disabled, it windows nothing.
 */
export function useRowWindow(scrollRef: RefObject<HTMLElement | null>, { count, enabled, estimate, overscan = 10 }: { count: number; enabled: boolean; estimate: number; overscan?: number }) {
  // eslint-disable-next-line react-hooks/incompatible-library -- the virtualizer's methods are read during render on purpose
  const v = useVirtualizer({
    count: enabled ? count : 0,
    getScrollElement: () => scrollRef.current,
    estimateSize: () => estimate,
    overscan,
    // A row without layout (e.g. in a hidden container) keeps its estimate:
    // zero heights would pull every row into the window.
    measureElement: (el, entry, instance) => measureElement(el, entry, instance) || estimate,
  })
  const items = v.getVirtualItems()
  const padTop = items.length ? items[0].start : 0
  // Before the first measurement nothing is in the window: the spacer still gives the box its full height.
  const padBottom = items.length ? v.getTotalSize() - items[items.length - 1].end : v.getTotalSize()
  return { items, padTop, padBottom, measure: v.measureElement }
}

/** An invisible table row of `height` px that stands in for rows outside the window. */
export function SpacerRow({ height, colSpan }: { height: number; colSpan: number }) {
  if (height <= 0) return null
  return (
    <tr aria-hidden="true" data-spacer="">
      <td colSpan={colSpan} style={{ height, padding: 0, border: 0 }} />
    </tr>
  )
}
