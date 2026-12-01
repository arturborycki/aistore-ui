import { describe, expect, it } from 'vitest'
import { useState } from 'react'
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { createMemoryRouter, Link, RouterProvider } from 'react-router'
import { UnsavedChangesDialog, useUnsavedChanges } from './unsaved-changes'

function Editor() {
  const [draft, setDraft] = useState('')
  const { blocker } = useUnsavedChanges(draft !== '')
  return (
    <div>
      <input aria-label="Draft" value={draft} onChange={(e) => setDraft(e.target.value)} />
      <Link to="/elsewhere">Elsewhere</Link>
      <Link to="/editor?tab=yaml">YAML tab</Link>
      <Link to="/login">Sign in</Link>
      <UnsavedChangesDialog blocker={blocker} />
    </div>
  )
}

function setup() {
  const router = createMemoryRouter(
    [
      { path: '/editor', element: <Editor /> },
      { path: '/elsewhere', element: <p>elsewhere page</p> },
      { path: '/login', element: <p>login page</p> },
    ],
    { initialEntries: ['/editor'] },
  )
  render(<RouterProvider router={router} />)
  return router
}

describe('unsaved changes guard', () => {
  it('leaves without asking when nothing is unsaved', async () => {
    const router = setup()
    await userEvent.click(screen.getByRole('link', { name: 'Elsewhere' }))
    expect(router.state.location.pathname).toBe('/elsewhere')
  })

  it('asks before leaving; Stay keeps the draft', async () => {
    const router = setup()
    await userEvent.type(screen.getByLabelText('Draft'), 'edit')
    await userEvent.click(screen.getByRole('link', { name: 'Elsewhere' }))

    expect(await screen.findByRole('dialog', { name: 'Discard unsaved changes?' })).toBeInTheDocument()
    expect(router.state.location.pathname).toBe('/editor')

    await userEvent.click(screen.getByRole('button', { name: 'Stay' }))
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
    expect(router.state.location.pathname).toBe('/editor')
    expect(screen.getByLabelText('Draft')).toHaveValue('edit')
  })

  it('leaves after confirming', async () => {
    const router = setup()
    await userEvent.type(screen.getByLabelText('Draft'), 'edit')
    await userEvent.click(screen.getByRole('link', { name: 'Elsewhere' }))
    await userEvent.click(await screen.findByRole('button', { name: 'Discard and leave' }))
    expect(router.state.location.pathname).toBe('/elsewhere')
    expect(screen.getByText('elsewhere page')).toBeInTheDocument()
  })

  it('does not ask for tab changes on the same page or for sign-in', async () => {
    const router = setup()
    await userEvent.type(screen.getByLabelText('Draft'), 'edit')
    await userEvent.click(screen.getByRole('link', { name: 'YAML tab' }))
    expect(router.state.location.search).toBe('?tab=yaml')
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument()

    await userEvent.click(screen.getByRole('link', { name: 'Sign in' }))
    expect(router.state.location.pathname).toBe('/login')
  })
})
