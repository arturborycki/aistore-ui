import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { act, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { createMemoryRouter, Route, RouterProvider, Routes } from 'react-router'
import { api } from '@/lib/api'
import type { Me } from '@/lib/session'
import { AuthProvider, RequireAuth, useAuth } from './AuthContext'

const me = (sub: string, csrfToken = `tok-${sub}`): Me => ({
  user: { sub, username: sub, method: 'builtin', admin: false },
  csrfToken,
  clusters: [{ id: 'dev', name: 'dev', available: true }],
  expiresAt: new Date(Date.now() + 3600_000).toISOString(),
  idleTimeoutSeconds: 1800,
  version: 'test',
})
const json = (status: number, body: unknown) => new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } })
const unauthorized = () => json(401, { error: { message: 'not signed in', type: 'NotAuthorized', code: 401 } })

let session: Me | null
const fetchMock = vi.fn<typeof fetch>()

function Page() {
  const { me, logout } = useAuth()
  return (
    <div>
      <p>signed in as {me?.user.username}</p>
      <button onClick={() => void logout()}>Sign out</button>
    </div>
  )
}

function renderApp(path = '/c/dev/warehouses') {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  const router = createMemoryRouter(
    [
      {
        path: '*',
        element: (
          <AuthProvider>
            <Routes>
              <Route path="/login" element={<p>login page</p>} />
              <Route
                path="*"
                element={
                  <RequireAuth>
                    <Page />
                  </RequireAuth>
                }
              />
            </Routes>
          </AuthProvider>
        ),
      },
    ],
    { initialEntries: [path] },
  )
  render(
    <QueryClientProvider client={qc}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  )
  const seed = () => {
    qc.setQueryData(['warehouses', 'dev'], ['previous-user-warehouse'])
    qc.setQueryData(['activity', 'me'], { records: ['previous-user-activity'] })
  }
  const href = () => router.state.location.pathname + router.state.location.search
  return { qc, router, seed, href }
}

describe('AuthProvider session end', () => {
  beforeEach(() => {
    session = me('alice')
    fetchMock.mockReset()
    fetchMock.mockImplementation(async (url) => {
      if (url === '/auth/me') return session ? json(200, session) : unauthorized()
      if (url === '/auth/logout') return json(200, {})
      return json(404, {})
    })
    vi.stubGlobal('fetch', fetchMock)
  })
  afterEach(() => vi.unstubAllGlobals())

  it('clears cached data and reports "session ended" when the session expires', async () => {
    const { qc, seed, href } = renderApp()
    await screen.findByText('signed in as alice')
    seed()

    // Idle timeout: /auth/me now answers 401 (no onSessionExpired event).
    session = null
    await act(() => qc.invalidateQueries({ queryKey: ['me'] }))

    await waitFor(() => expect(href()).toBe(`/login?expired=1&returnTo=${encodeURIComponent('/c/dev/warehouses')}`))
    expect(qc.getQueryData(['warehouses', 'dev'])).toBeUndefined()
    expect(qc.getQueryData(['activity', 'me'])).toBeUndefined()
    expect(await screen.findByText('login page')).toBeInTheDocument()
  })

  it('clears cached data on an explicit sign-out without "session ended"', async () => {
    const { qc, seed, href } = renderApp()
    await screen.findByText('signed in as alice')
    seed()

    session = null
    await userEvent.click(screen.getByRole('button', { name: 'Sign out' }))

    await waitFor(() => expect(href()).toBe('/login'))
    expect(qc.getQueryData(['warehouses', 'dev'])).toBeUndefined()
    expect(qc.getQueryData(['activity', 'me'])).toBeUndefined()
  })

  it('drops the previous user’s data when another user’s session replaces it', async () => {
    const { qc, seed } = renderApp()
    await screen.findByText('signed in as alice')
    seed()

    session = me('bob')
    await act(() => qc.invalidateQueries({ queryKey: ['me'] }))

    await screen.findByText('signed in as bob')
    expect(qc.getQueryData(['warehouses', 'dev'])).toBeUndefined()
    expect(qc.getQueryData(['activity', 'me'])).toBeUndefined()
  })
})

describe('AuthProvider CSRF refresh', () => {
  const csrfRejected = () => json(403, { error: { message: 'missing or invalid CSRF token', type: 'CSRFRejected', code: 403 } })
  const writes: (string | undefined)[] = []

  beforeEach(() => {
    writes.length = 0
    session = me('alice', 'old')
    fetchMock.mockReset()
    fetchMock.mockImplementation(async (url, init) => {
      if (url === '/auth/me') return session ? json(200, session) : unauthorized()
      const token = ((init?.headers ?? {}) as Record<string, string>)['X-CSRF-Token']
      writes.push(token)
      return token === session?.csrfToken ? json(200, { ok: true }) : csrfRejected()
    })
    vi.stubGlobal('fetch', fetchMock)
  })
  afterEach(() => vi.unstubAllGlobals())

  it('adopts the current token and retries the write once', async () => {
    const { qc } = renderApp()
    await screen.findByText('signed in as alice')

    // Signed in again in another tab: same user, new session and token.
    session = me('alice', 'fresh')
    const r = await api.post<{ ok: boolean }>('/api/x')

    expect(r.data).toEqual({ ok: true })
    expect(writes).toEqual(['old', 'fresh'])
    expect(qc.getQueryData<Me>(['me'])?.csrfToken).toBe('fresh')
  })

  it('does not replay the write as a different user', async () => {
    const { qc } = renderApp()
    await screen.findByText('signed in as alice')

    session = me('bob', 'bobs')
    await expect(api.post('/api/x')).rejects.toMatchObject({ type: 'CSRFRejected' })

    expect(writes).toEqual(['old'])
    await waitFor(() => expect(qc.getQueryData<Me>(['me'])?.user.sub).toBe('bob'))
  })
})
