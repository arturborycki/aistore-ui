import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { useEffect } from 'react'
import { act, fireEvent, render, screen } from '@testing-library/react'
import { TOAST_MS, ToastProvider, useToast } from './toast'

const holder: { api?: ReturnType<typeof useToast> } = {}
function Grab() {
  const toast = useToast()
  useEffect(() => {
    holder.api = toast
  }, [toast])
  return null
}
const api = { success: (t: string) => holder.api!.success(t), error: (t: string, d?: string) => holder.api!.error(t, d) }

beforeEach(() => {
  vi.useFakeTimers()
  render(
    <ToastProvider>
      <Grab />
    </ToastProvider>,
  )
})
afterEach(() => vi.useRealTimers())

describe('toasts', () => {
  it('dismisses success toasts after a while, pausing while hovered or focused', () => {
    act(() => api.success('Saved'))
    const toast = screen.getByRole('status')
    expect(toast).toHaveTextContent('Saved')
    act(() => vi.advanceTimersByTime(TOAST_MS - 1000))
    fireEvent.mouseEnter(toast)
    act(() => vi.advanceTimersByTime(TOAST_MS * 3))
    expect(screen.getByRole('status')).toBeInTheDocument()
    fireEvent.mouseLeave(toast)
    act(() => screen.getByRole('button', { name: 'Dismiss' }).focus())
    act(() => vi.advanceTimersByTime(TOAST_MS * 3))
    expect(screen.getByRole('status')).toBeInTheDocument()
    act(() => screen.getByRole('button', { name: 'Dismiss' }).blur())
    // only the remaining second is left
    act(() => vi.advanceTimersByTime(999))
    expect(screen.getByRole('status')).toBeInTheDocument()
    act(() => vi.advanceTimersByTime(2))
    expect(screen.queryByRole('status')).toBeNull()
  })

  it('keeps errors until dismissed and announces each toast once', () => {
    act(() => api.error('Commit failed', 'conflict'))
    act(() => vi.advanceTimersByTime(60_000))
    const alert = screen.getByRole('alert')
    expect(alert).toHaveTextContent('Commit failed')
    expect(alert.closest('[aria-live]')).toBeNull()
    fireEvent.click(screen.getByRole('button', { name: 'Dismiss' }))
    expect(screen.queryByRole('alert')).toBeNull()
  })
})
