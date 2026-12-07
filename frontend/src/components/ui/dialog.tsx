import * as D from '@radix-ui/react-dialog'
import { X } from 'lucide-react'
import { useRef, type ReactNode } from 'react'
import { cn } from '@/lib/cn'

export const Dialog = D.Root
export const DialogTrigger = D.Trigger
export const DialogClose = D.Close

/**
 * Focus return. Radix returns focus to whatever was focused when the dialog
 * opened, but dialogs opened from a menu item (and mounted only while open)
 * remember the menu item, which is gone by the time the dialog closes, so
 * focus fell to <body>. We remember the control the user last pressed —
 * for a menu item, the menu's trigger — and hand focus back to it.
 */
let lastPressed: { el: HTMLElement; at: number } | null = null

function returnTarget(target: EventTarget | null): HTMLElement | null {
  if (!(target instanceof Element)) return null
  const menu = target.closest('[role="menu"]')
  if (menu) {
    const trigger = menu.getAttribute('aria-labelledby')
    return trigger ? document.getElementById(trigger) : null
  }
  return target.closest<HTMLElement>('button, a[href], input, select, textarea, summary, [tabindex]')
}

if (typeof document !== 'undefined') {
  const remember = (e: Event) => {
    const el = returnTarget(e.target)
    if (el) lastPressed = { el, at: Date.now() }
  }
  document.addEventListener('pointerdown', remember, true)
  document.addEventListener('keydown', remember, true)
}

export function DialogContent({
  title,
  description,
  children,
  className,
  wide,
  dismissible = true,
}: {
  title: ReactNode
  description?: ReactNode
  children: ReactNode
  className?: string
  wide?: boolean
  /** false: Escape, a click outside and the close button do nothing (e.g. while a load runs) */
  dismissible?: boolean
}) {
  const returnTo = useRef<HTMLElement | null>(null)
  return (
    <D.Portal>
      <D.Overlay className="fixed inset-0 z-50 bg-black/40 backdrop-blur-[1px] data-[state=open]:animate-fade-in" />
      <D.Content
        onEscapeKeyDown={dismissible ? undefined : (e) => e.preventDefault()}
        onInteractOutside={dismissible ? undefined : (e) => e.preventDefault()}
        onOpenAutoFocus={() => {
          // Only a press that just happened can have opened this dialog.
          returnTo.current = lastPressed && Date.now() - lastPressed.at < 2000 ? lastPressed.el : null
        }}
        onCloseAutoFocus={(e) => {
          const el = returnTo.current
          if (el?.isConnected) {
            e.preventDefault()
            el.focus()
          }
        }}
        className={cn(
          'fixed left-1/2 top-[12vh] z-50 w-[calc(100vw-2rem)] -translate-x-1/2 rounded-[var(--radius-modal)] border border-border bg-bg shadow-pop',
          'data-[state=open]:animate-pop-in focus:outline-none',
          wide ? 'max-w-2xl' : 'max-w-md',
          className,
        )}
      >
        <div className="flex items-start justify-between gap-4 border-b border-border px-5 py-4">
          <div className="min-w-0">
            <D.Title className="text-[15px] font-semibold leading-6">{title}</D.Title>
            {description ? (
              <D.Description className="mt-0.5 text-[12.5px] text-muted">{description}</D.Description>
            ) : (
              <D.Description className="sr-only">{typeof title === 'string' ? title : 'Dialog'}</D.Description>
            )}
          </div>
          {dismissible && (
            <D.Close className="rounded p-1 text-muted hover:bg-surface hover:text-fg" aria-label="Close">
              <X className="size-4" />
            </D.Close>
          )}
        </div>
        {children}
      </D.Content>
    </D.Portal>
  )
}

export function DialogBody({ className, children }: { className?: string; children: ReactNode }) {
  return <div className={cn('flex max-h-[60vh] flex-col gap-4 overflow-y-auto px-5 py-4', className)}>{children}</div>
}

export function DialogFooter({ children, className }: { children: ReactNode; className?: string }) {
  return (
    <div className={cn('flex items-center justify-end gap-2 rounded-b-[var(--radius-modal)] border-t border-border bg-bg-subtle px-5 py-3', className)}>
      {children}
    </div>
  )
}
