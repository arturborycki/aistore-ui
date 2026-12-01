import { describe, expect, it } from 'vitest'
import { useState } from 'react'
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { Dialog, DialogBody, DialogContent } from './dialog'
import { Menu, MenuContent, MenuItem, MenuTrigger } from './dropdown'

function Page() {
  const [open, setOpen] = useState(false)
  return (
    <>
      <button type="button">Elsewhere</button>
      <Menu>
        <MenuTrigger asChild>
          <button type="button">Table actions</button>
        </MenuTrigger>
        <MenuContent>
          <MenuItem onSelect={() => setOpen(true)}>Rename…</MenuItem>
        </MenuContent>
      </Menu>
      {open && (
        <Dialog open onOpenChange={setOpen}>
          <DialogContent title="Rename">
            <DialogBody>
              <input aria-label="Name" />
            </DialogBody>
          </DialogContent>
        </Dialog>
      )}
    </>
  )
}

describe('DialogContent focus return', () => {
  it('returns focus to the menu trigger after a dialog opened from a menu item closes', async () => {
    const user = userEvent.setup()
    render(<Page />)
    screen.getByRole('button', { name: 'Table actions' }).focus()
    await user.keyboard('{Enter}')
    await user.keyboard('{Enter}') // selects the highlighted (first) item
    expect(await screen.findByRole('dialog', { name: 'Rename' })).toBeInTheDocument()
    await user.keyboard('{Escape}')
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull())
    await waitFor(() => expect(screen.getByRole('button', { name: 'Table actions' })).toHaveFocus())
  })
})
