import { useCallback, useEffect, useRef } from 'react'
import { useBlocker, type Blocker, type BlockerFunction } from 'react-router'
import { Button } from './button'
import { Dialog, DialogContent, DialogFooter } from './dialog'

/**
 * Guards unsaved edits: in-app navigation to another page waits for the user
 * to confirm (render UnsavedChangesDialog with the returned blocker), and
 * closing or reloading the tab shows the browser's own prompt.
 *
 * Changing only the query string (tabs of the same page) is not leaving, and
 * neither is going to sign-in: the session is over at that point anyway.
 * Call allowLeave() right before a navigation that must not be asked about
 * (e.g. after deleting what was being edited).
 */
export function useUnsavedChanges(dirty: boolean) {
  const bypass = useRef(false)
  const blocker = useBlocker(
    useCallback<BlockerFunction>(
      ({ currentLocation, nextLocation }) =>
        dirty && !bypass.current && currentLocation.pathname !== nextLocation.pathname && nextLocation.pathname !== '/login',
      [dirty],
    ),
  )

  useEffect(() => {
    if (!dirty) return
    const h = (e: BeforeUnloadEvent) => e.preventDefault()
    window.addEventListener('beforeunload', h)
    return () => window.removeEventListener('beforeunload', h)
  }, [dirty])

  const allowLeave = useCallback(() => {
    bypass.current = true
  }, [])

  return { blocker, allowLeave }
}

export function UnsavedChangesDialog({ blocker, description = 'Your unsaved changes will be lost if you leave this page.' }: { blocker: Blocker; description?: string }) {
  const blocked = blocker.state === 'blocked'
  return (
    <Dialog open={blocked} onOpenChange={(open) => !open && blocker.state === 'blocked' && blocker.reset()}>
      <DialogContent title="Discard unsaved changes?" description={description}>
        <DialogFooter>
          <Button variant="ghost" onClick={() => blocker.state === 'blocked' && blocker.reset()}>
            Stay
          </Button>
          <Button variant="danger" onClick={() => blocker.state === 'blocked' && blocker.proceed()}>
            Discard and leave
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
