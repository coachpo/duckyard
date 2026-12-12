import '@fontsource/ibm-plex-sans/latin-400.css'
import '@fontsource/ibm-plex-sans/latin-500.css'
import '@fontsource/ibm-plex-sans/latin-600.css'
import '@fontsource/ibm-plex-mono/latin-400.css'
import './styles.css'
import { Boxes, ChevronRight, LogOut, Menu, Package, Server, X } from 'lucide-react'
import { createRoot } from 'react-dom/client'
import { useCallback, useEffect, useLayoutEffect, useRef, useState } from 'react'
import { api, APIError, useQuery, write } from './api'
import type { Host } from './api'
import { DuckMark, Form, FormActions, Loading, Notice } from './components'
import { AppsPage, CatalogPage, HostPage, HostsPage } from './inventory'
import { InstancePage, OperationPage } from './instances'
import { OperationHistoryPage } from './operation-history'
import type { ConfigurationRecovery, TrackConfigurationSubmission, UpdateConfigurationRecovery } from './instances'
import { MarketplacesPage } from './marketplaces'

const navigation = [
  { route: 'apps', label: 'Applications', Icon: Boxes },
  { route: 'catalog', label: 'Catalog', Icon: Package },
  { route: 'hosts', label: 'Hosts', Icon: Server },
] as const

function locationRoute() {
  const fragment = window.location.hash.replace(/^#\/?/, '')
  const separator = fragment.indexOf('?')
  const path = separator < 0 ? fragment : fragment.slice(0, separator)
  const params = new URLSearchParams(separator < 0 ? '' : fragment.slice(separator + 1))
  const [section, value] = path.split('/')
  let id: string | undefined
  if (value) {
    try {
      id = decodeURIComponent(value)
    } catch {
      id = undefined
    }
  }
  return { section: section || 'apps', id, params }
}

function Brand() {
  return <a className="brand" href="#/apps"><DuckMark /><span>Duckyard</span></a>
}

type SessionState = { kind: 'loading' | 'sign-in' } | { kind: 'active'; signedIn?: boolean } | { kind: 'error'; detail: string }

function App() {
  const [session, setSession] = useState<SessionState>({ kind: 'loading' })

  async function checkSession(signal?: AbortSignal) {
    setSession({ kind: 'loading' })
    try {
      await api('/session', { signal })
      if (!signal?.aborted) setSession({ kind: 'active' })
    } catch (error) {
      if (signal?.aborted) return
      setSession(error instanceof APIError && error.status === 401
        ? { kind: 'sign-in' }
        : { kind: 'error', detail: error instanceof Error ? error.message : 'The Server could not be reached.' })
    }
  }

  useEffect(() => {
    const controller = new AbortController()
    void checkSession(controller.signal)
    const requireLogin = () => setSession({ kind: 'sign-in' })
    window.addEventListener('duckyard:sign-in-required', requireLogin)
    return () => {
      controller.abort()
      window.removeEventListener('duckyard:sign-in-required', requireLogin)
    }
  }, [])

  if (session.kind === 'active') return <Workspace focusOnEntry={session.signedIn} onSignOut={() => setSession({ kind: 'sign-in' })} />
  if (session.kind === 'sign-in') return <Login onSignedIn={() => setSession({ kind: 'active', signedIn: true })} />
  return <div className="auth-frame">
    <main className="auth-sheet"><Brand /><h1>Administration</h1>
      {session.kind === 'error' ? <Notice retry={() => void checkSession()}>{session.detail}</Notice> : <Loading label="Connecting to the Server…" />}
    </main>
  </div>
}

function Login({ onSignedIn }: { onSignedIn: () => void }) {
  const [password, setPassword] = useState('')
  const [working, setWorking] = useState(false)
  const [error, setError] = useState<string>()
  async function signIn() {
    setWorking(true)
    setError(undefined)
    try {
      await write('/session', 'POST', { password })
      onSignedIn()
    } catch (failure) {
      setError(failure instanceof Error ? failure.message : 'Could not sign in.')
    } finally {
      setWorking(false)
    }
  }
  return <div className="auth-frame">
    <main className="auth-sheet">
      <Brand />
      <header><h1>Sign in</h1><p>Use your Duckyard administrator password.</p></header>
      <Form onSubmit={signIn} error={error}>
        <input type="text" name="username" autoComplete="username" value="admin" readOnly hidden />
        <div className="field"><label htmlFor="admin-password">Administrator password</label>
          <input id="admin-password" name="password" type="password" autoComplete="current-password" autoFocus required readOnly={working} value={password} onChange={(event) => setPassword(event.target.value)} />
        </div>
        <FormActions submit="Sign in" working={working} disabled={!password} />
      </Form>
    </main>
  </div>
}

function Workspace({ focusOnEntry, onSignOut }: { focusOnEntry?: boolean; onSignOut: () => void }) {
  const [route, setRoute] = useState(locationRoute)
  const [recoveries, setRecoveries] = useState(() => new Map<string, { submission: number; recovery?: ConfigurationRecovery }>())
  const nextSubmission = useRef(0)
  const trackSubmission: TrackConfigurationSubmission = useCallback((instanceId) => {
    const submission = ++nextSubmission.current
    return (recovery) => {
      setRecoveries((previous) => {
        const current = previous.get(instanceId)
        if (current && current.submission >= submission) return previous
        return new Map(previous).set(instanceId, { submission, recovery })
      })
    }
  }, [])
  const updateRecovery: UpdateConfigurationRecovery = useCallback((instanceId, update) => {
    setRecoveries((previous) => {
      const current = previous.get(instanceId)
      if (!current) return previous
      const recovery = update(current.recovery)
      if (current.recovery === recovery) return previous
      // Keep the accepted submission number even after its draft is cleared.
      return new Map(previous).set(instanceId, { ...current, recovery })
    })
  }, [])
  const [menu, setMenu] = useState(false)
  const main = useRef<HTMLElement>(null)
  const menuToggle = useRef<HTMLButtonElement>(null)
  const focusAfterNavigation = useRef(focusOnEntry)
  const [signingOut, setSigningOut] = useState(false)
  const [sessionError, setSessionError] = useState<string>()
  const hostQuery = useQuery<Host[] | null>('/hosts', 3500)
  const hosts = hostQuery.data ?? []
  const hostStatusUnavailable = hostQuery.data === undefined || Boolean(hostQuery.error)
  const active = route.section === 'catalog' ? 'catalog' : route.section === 'hosts' ? 'hosts' : 'apps'
  const activeLabel = navigation.find((item) => item.route === active)?.label

  useEffect(() => {
    const navigate = () => {
      focusAfterNavigation.current = true
      setRoute(locationRoute())
      setMenu(false)
    }
    window.addEventListener('hashchange', navigate)
    return () => window.removeEventListener('hashchange', navigate)
  }, [])

  useLayoutEffect(() => {
    if (!focusAfterNavigation.current) return
    focusAfterNavigation.current = false
    window.scrollTo(0, 0)
    main.current?.focus({ preventScroll: true })
  }, [route])

  async function signOut() {
    setSigningOut(true)
    setSessionError(undefined)
    try {
      await write('/session', 'DELETE')
      onSignOut()
    } catch (failure) {
      if (failure instanceof APIError && failure.status === 401) onSignOut()
      else setSessionError(failure instanceof Error ? failure.message : 'Could not sign out.')
    } finally {
      setSigningOut(false)
    }
  }

  function view() {
    if (route.section === 'catalog' && route.id === 'marketplaces') return <MarketplacesPage />
    if (route.section === 'catalog') {
      const instanceId = route.params.get('reuseFrom')
      const hostId = route.params.get('host')
      const packageId = route.params.get('package')
      const reuse = instanceId && hostId && packageId ? { instanceId, hostId, packageId } : undefined
      const sourceId = reuse ? undefined : route.params.get('sourceId') ?? undefined
      return <CatalogPage key={reuse || sourceId !== undefined ? route.params.toString() : 'catalog'} hostQuery={hostQuery} reuse={reuse} sourceId={sourceId} />
    }
    if (route.section === 'hosts' && route.id) return <HostPage key={route.id} id={route.id} />
    if (route.section === 'hosts') return <HostsPage hosts={hosts} loaded={hostQuery.data !== undefined} error={hostQuery.error} retry={hostQuery.retry} startRegistration={route.params.get('register') === '1'} />
    if (route.section === 'instances' && route.id) return <InstancePage key={route.id} id={route.id} hosts={hosts} hostStatusUnavailable={hostStatusUnavailable}
      recovery={recoveries.get(route.id)?.recovery} trackSubmission={trackSubmission} updateRecovery={updateRecovery} />
    if (route.section === 'operations') {
      const instanceId = route.params.get('instance')?.trim() || undefined
      if (!route.id) return <OperationHistoryPage instanceId={instanceId} />
      return <OperationPage key={route.id} id={route.id} hosts={hosts} hostStatusUnavailable={hostStatusUnavailable}
        returnInstanceId={instanceId} fromHistory={route.params.get('from') === 'history'} />
    }
    return <AppsPage hosts={hosts} hostStatusUnavailable={hostStatusUnavailable} hostError={hostQuery.error} retryHosts={hostQuery.retry} />
  }

  return <div className="workspace">
    <a className="skip-link" href="#workspace" onClick={(event) => { event.preventDefault(); main.current?.focus() }}>Skip to content</a>
    <aside className="sidebar" onKeyDown={(event) => {
      if (menu && event.key === 'Escape' && menuToggle.current?.getClientRects().length) {
        menuToggle.current.focus()
        setMenu(false)
      }
    }}>
      <button ref={menuToggle} type="button" className="icon-button menu-toggle" aria-expanded={menu} aria-controls="main-navigation" aria-label={menu ? 'Close navigation' : 'Open navigation'} onClick={() => setMenu((value) => !value)}>{menu ? <X size={20} /> : <Menu size={20} />}</button>
      <Brand />
      <nav id="main-navigation" className={menu ? 'navigation open' : 'navigation'} aria-label="Main navigation">
        {navigation.map(({ route, label, Icon }) => <a key={route} href={`#/${route}`} className={active === route ? 'current' : ''} aria-current={active === route ? 'page' : undefined} onClick={(event) => {
          if (menu && event.currentTarget.hash === window.location.hash && !event.metaKey && !event.ctrlKey && !event.shiftKey && !event.altKey) {
            setMenu(false)
            main.current?.focus()
          }
        }}>
          <Icon size={18} strokeWidth={1.6} /><span>{label}</span>
        </a>)}
      </nav>
    </aside>
    <header className="top-bar">
      <div className="scope"><span>Homelab</span><ChevronRight size={14} /><span>{activeLabel}</span></div>
      <button type="button" className="sign-out" onClick={signOut} disabled={signingOut}><LogOut size={16} /> <span>Sign out</span></button>
    </header>
    <main ref={main} id="workspace" className="sheet" tabIndex={-1}>
      {sessionError && <Notice retry={signOut}>{sessionError}</Notice>}
      {view()}
    </main>
  </div>
}

createRoot(document.getElementById('root')!).render(<App />)
