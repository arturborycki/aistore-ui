import { vi } from 'vitest'
import { fireEvent } from '@testing-library/react'

/**
 * Gives jsdom a layout for windowed lists: scroll boxes 600px tall and
 * table rows `rowHeight` px. Returns a function that restores jsdom.
 */
export function fakeLayout(rowHeight = 37) {
  const spies = [
    vi.spyOn(HTMLElement.prototype, 'clientHeight', 'get').mockReturnValue(600),
    vi.spyOn(HTMLElement.prototype, 'clientWidth', 'get').mockReturnValue(800),
    vi.spyOn(HTMLElement.prototype, 'offsetHeight', 'get').mockImplementation(function (this: HTMLElement) {
      return this.tagName === 'TR' ? rowHeight : 0
    }),
    vi.spyOn(Element.prototype, 'getBoundingClientRect').mockImplementation(function (this: Element) {
      const height = this.tagName === 'TR' ? rowHeight : 0
      return { x: 0, y: 0, top: 0, left: 0, right: 800, bottom: height, width: 800, height, toJSON: () => ({}) } as DOMRect
    }),
  ]
  return () => spies.forEach((s) => s.mockRestore())
}

/** Scrolls a scroll box to `top` the way a user would. */
export function scrollTo(el: HTMLElement, top: number) {
  Object.defineProperty(el, 'scrollTop', { configurable: true, value: top })
  fireEvent.scroll(el)
}

/** The rendered data rows of a table (without the windowing spacers). */
export const dataRows = (root: ParentNode) => Array.from(root.querySelectorAll('tbody tr:not([data-spacer])'))
