import { createContext, useCallback, useContext, useEffect, useMemo, useRef, type ReactNode } from 'react'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { Navigate, useLocation, useNavigate } from 'react-router'
import { LoaderCircle } from 'lucide-react'
import { ApiError, onSessionExpired, registerCsrfRefresher, setCsrfToken } from '@/lib/api'
import { sessionApi, type Me } from '@/lib/session'

interface AuthValue {
  me: Me | null
  loading: boolean
  logout: () => Promise<void>
  setMe: (me: Me) => void
}

const Ctx = createContext<AuthValue | null>(null)

export function AuthProvider({ children }: { children: ReactNode }) {
  const qc = useQueryClient()
  const navigate = useNavigate()
  const location = useLocation()

  const q = useQuery({
    queryKey: ['me'],
    queryFn: async () => {
      try {
        // Background: polling must not keep an unattended tab's session alive.
        return await sessionApi.me(true)
      } catch (e) {
        if (e instanceof ApiError && e.status === 401) return null
        throw e
      }
    },
    staleTime: 60_000,
    refetchInterval: 5 * 60_000,
    retry: 1,
  })

  const me = q.data ?? null
  useEffect(() => {
    setCsrfToken(me?.csrfToken ?? '')
  }, [me?.csrfToken])

  const setMe = useCallback(
    (m: Me) => {
      setCsrfToken(m.csrfToken)
      qc.setQueryData(['me'], m)
    },
    [qc],
  )

  // Any API call answering 401 means the server-side session is gone.
  useEffect(
    () =>
      onSessionExpired(() => {
        if (qc.getQueryData(['me'])) qc.setQueryData(['me'], null)
      }),
    [qc],
  )

  // A write rejected for a stale CSRF token (e.g. after signing in again in
  // another tab): adopt the current session's token, and allow the retry only
  // while the session still belongs to the same user.
  useEffect(() => {
    registerCsrfRefresher(async () => {
      const before = qc.getQueryData<Me | null>(['me'])
      let m: Me
      try {
        m = await sessionApi.me(true)
      } catch (e) {
        if (e instanceof ApiError && e.status === 401) qc.setQueryData(['me'], null)
        return false
      }
      setMe(m)
      return !!before && before.user.sub === m.user.sub
    })
    return () => registerCsrfRefresher(null)
  }, [qc, setMe])

  // When the session ends, or another user's session replaces it, nothing
  // cached for the previous user may survive: the next user signing in on
  // this browser must not see it. A session that ended on its own (inactivity,
  // revoked, a 401 anywhere) also goes to sign-in with "session ended".
  const sub = me?.user.sub ?? null
  const prevSub = useRef<string | null>(null)
  const loggingOut = useRef(false)
  const here = location.pathname + location.search
  useEffect(() => {
    const prev = prevSub.current
    prevSub.current = sub
    if (!prev || prev === sub) return
    if (sub) {
      // Another user signed in on this browser: refetch what is shown as them.
      void qc.resetQueries({ predicate: (query) => query.queryKey[0] !== 'me' })
      return
    }
    qc.removeQueries({ predicate: (query) => query.queryKey[0] !== 'me' })
    if (loggingOut.current) {
      loggingOut.current = false
      return
    }
    if (location.pathname !== '/login') navigate(`/login?expired=1&returnTo=${encodeURIComponent(here)}`, { replace: true })
  }, [sub, qc, navigate, here, location.pathname])

  const logout = useCallback(async () => {
    let redirect: string | undefined
    loggingOut.current = true
    try {
      redirect = (await sessionApi.logout()).redirect
    } finally {
      setCsrfToken('')
      qc.clear()
      qc.setQueryData(['me'], null)
    }
    if (redirect) window.location.assign(redirect)
    else navigate('/login', { replace: true })
  }, [qc, navigate])

  const value = useMemo<AuthValue>(() => ({ me, loading: q.isPending, logout, setMe }), [me, q.isPending, logout, setMe])
  return <Ctx.Provider value={value}>{children}</Ctx.Provider>
}

export function useAuth() {
  const v = useContext(Ctx)
  if (!v) throw new Error('useAuth outside AuthProvider')
  return v
}

export function useMe(): Me {
  const { me } = useAuth()
  if (!me) throw new Error('useMe requires an authenticated session')
  return me
}

export function FullScreenSpinner() {
  return (
    <div className="flex h-screen items-center justify-center text-muted" role="status" aria-label="Loading">
      <LoaderCircle className="size-5 animate-spin" />
    </div>
  )
}

export function RequireAuth({ children }: { children: ReactNode }) {
  const { me, loading } = useAuth()
  const location = useLocation()
  if (loading) return <FullScreenSpinner />
  if (!me) return <Navigate to={`/login?returnTo=${encodeURIComponent(location.pathname + location.search)}`} replace />
  return <>{children}</>
}
