import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api, ApiError, registerCsrfRefresher, setCsrfToken } from './api'

const json = (status: number, body: unknown) => new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } })
const csrfRejected = () => json(403, { error: { message: 'missing or invalid CSRF token', type: 'CSRFRejected', code: 403 } })
const tokenOf = (call: unknown[]) => ((call[1] as RequestInit).headers as Record<string, string>)['X-CSRF-Token']

describe('stale CSRF token', () => {
  const fetchMock = vi.fn<typeof fetch>()
  beforeEach(() => {
    fetchMock.mockReset()
    vi.stubGlobal('fetch', fetchMock)
    setCsrfToken('old')
  })
  afterEach(() => {
    registerCsrfRefresher(null)
    vi.unstubAllGlobals()
  })

  it('refreshes the token and retries the request once', async () => {
    const refresher = vi.fn(async () => {
      setCsrfToken('new')
      return true
    })
    registerCsrfRefresher(refresher)
    fetchMock.mockResolvedValueOnce(csrfRejected()).mockResolvedValueOnce(json(200, { ok: true }))

    const r = await api.post<{ ok: boolean }>('/api/x', { a: 1 })
    expect(r.data).toEqual({ ok: true })
    expect(refresher).toHaveBeenCalledTimes(1)
    expect(fetchMock).toHaveBeenCalledTimes(2)
    expect(tokenOf(fetchMock.mock.calls[0])).toBe('old')
    expect(tokenOf(fetchMock.mock.calls[1])).toBe('new')
  })

  it('surfaces the error when the retry is rejected too', async () => {
    registerCsrfRefresher(async () => true)
    fetchMock.mockImplementation(async () => csrfRejected())

    const err = await api.post('/api/x').catch((e) => e)
    expect(err).toBeInstanceOf(ApiError)
    expect(err.type).toBe('CSRFRejected')
    expect(fetchMock).toHaveBeenCalledTimes(2)
  })

  it('does not retry when the refresh fails or is refused', async () => {
    registerCsrfRefresher(async () => {
      throw new Error('offline')
    })
    fetchMock.mockImplementation(async () => csrfRejected())
    await expect(api.post('/api/x')).rejects.toMatchObject({ type: 'CSRFRejected' })
    expect(fetchMock).toHaveBeenCalledTimes(1)

    fetchMock.mockClear()
    registerCsrfRefresher(async () => false)
    await expect(api.post('/api/x')).rejects.toMatchObject({ type: 'CSRFRejected' })
    expect(fetchMock).toHaveBeenCalledTimes(1)
  })

  it('shares one refresh between concurrent requests', async () => {
    const refresher = vi.fn(async () => {
      await new Promise((r) => setTimeout(r, 50))
      setCsrfToken('new')
      return true
    })
    registerCsrfRefresher(refresher)
    fetchMock.mockImplementation(async (_url, init) => (((init?.headers ?? {}) as Record<string, string>)['X-CSRF-Token'] === 'new' ? json(200, {}) : csrfRejected()))

    await Promise.all([api.post('/api/a'), api.put('/api/b'), api.del('/api/c')])
    expect(refresher).toHaveBeenCalledTimes(1)
    expect(fetchMock).toHaveBeenCalledTimes(6)
  })

  it('leaves other 403s alone', async () => {
    const refresher = vi.fn(async () => true)
    registerCsrfRefresher(refresher)
    fetchMock.mockResolvedValueOnce(json(403, { error: { message: 'Access Denied', type: 'ForbiddenException', code: 403 } }))
    await expect(api.post('/api/x')).rejects.toMatchObject({ isAccessDenied: true })
    expect(refresher).not.toHaveBeenCalled()
  })
})
