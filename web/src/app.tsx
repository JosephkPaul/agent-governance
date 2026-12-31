import { type ReactNode, useEffect, useState } from 'react'
import { ApiError, get, post, signedOut, useAction, useApi } from './lib/api'
import { Link, navigate, usePath } from './lib/router'
import type { Overview, Role, User } from './lib/types'
import { AgentDetail, Agents } from './pages/agents'
import { Approvals } from './pages/approvals'
import { AuditLog } from './pages/audit'
import { Budgets } from './pages/budgets'
import { Findings } from './pages/findings'
import { Models } from './pages/models'
import { OverviewPage } from './pages/overview'
import { PolicyPage } from './pages/policy'
import { RoutingPage } from './pages/routing'
import { SessionDetail, Sessions } from './pages/sessions'
import { SettingsPage } from './pages/settings'
import { ToolsPage } from './pages/tools'
import { SessionContext } from './session'
import { Ask, Boundary, Button, Card, Page, Problem, Text } from './ui'

interface Status {
  needs_setup: boolean
  demo: boolean
}

const pages: [path: string, name: string, page: ReactNode][] = [
  ['/', 'Overview', <OverviewPage key="p" />],
  ['/agents', 'Agents', <Agents key="p" />],
  ['/findings', 'Findings', <Findings key="p" />],
  ['/approvals', 'Approvals', <Approvals key="p" />],
  ['/models', 'Models', <Models key="p" />],
  ['/routing', 'Routing', <RoutingPage key="p" />],
  ['/sessions', 'Sessions', <Sessions key="p" />],
  ['/tools', 'Tools', <ToolsPage key="p" />],
  ['/policy', 'Policy', <PolicyPage key="p" />],
  ['/budgets', 'Budgets', <Budgets key="p" />],
  ['/audit', 'Audit log', <AuditLog key="p" />],
  ['/settings', 'Settings', <SettingsPage key="p" />],
]

const details: [prefix: string, page: (id: string) => ReactNode][] = [
  ['/agents/', (id) => <AgentDetail key={id} id={id} />],
  ['/sessions/', (id) => <SessionDetail key={id} id={id} />],
  ['/approvals/', (id) => <Approvals key={id} id={id} />],
]

export function App() {
  const [user, setUser] = useState<User | null | undefined>()
  const [status, setStatus] = useState<Status>()
  const [problem, setProblem] = useState('')

  useEffect(() => {
    get<Status>('/status').then(setStatus, (e) => setProblem(e.message))
    get<User>('/me').then(setUser, (e) => (e instanceof ApiError && e.status === 401 ? setUser(null) : setProblem(e.message)))
    const end = () => setUser(null)
    signedOut.addEventListener('change', end)
    return () => signedOut.removeEventListener('change', end)
  }, [])

  if (problem) {
    return (
      <div className="gate">
        <Problem>{problem}</Problem>
        <Button onClick={() => location.reload()}>Try again</Button>
      </div>
    )
  }
  if (user === undefined || !status) return null
  if (!user) {
    const enter = (person: User) => {
      setStatus({ ...status, needs_setup: false })
      setUser(person)
    }
    return <Gate setup={status.needs_setup} onUser={enter} />
  }
  return <Shell user={user} demo={status.demo} onSignOut={() => post('/logout').finally(() => setUser(null))} />
}

// Gate signs people in and creates the first account.
function Gate({ setup, onUser }: { setup: boolean; onUser: (user: User) => void }) {
  const [form, setForm] = useState({ token: location.hash.slice(1), name: '', email: '', password: '' })
  const { busy, error, run } = useAction()
  const set = (key: keyof typeof form) => (value: string) => setForm({ ...form, [key]: value })
  return (
    <main className="gate">
      <span className="brand">
        <img src="/favicon.svg" alt="" />
        Agent Governance
      </span>
      <Card title={setup ? 'Create the first account' : 'Sign in'}>
        <form
          onSubmit={(event) => {
            event.preventDefault()
            run(async () => {
              onUser(await post<User>(setup ? '/setup' : '/login', setup ? form : { email: form.email, password: form.password }))
              if (setup) navigate('/', true)
            })
          }}
        >
          {setup && (
            <>
              <Text
                label="Setup code"
                hint="The program prints it when it starts without an account."
                value={form.token}
                onChange={set('token')}
                required
                autoComplete="off"
              />
              <Text label="Your name" value={form.name} onChange={set('name')} required autoComplete="name" />
            </>
          )}
          <Text label="Email" type="email" value={form.email} onChange={set('email')} required autoComplete="username" />
          <Text
            label="Password"
            type="password"
            hint={setup ? 'At least 12 characters.' : undefined}
            value={form.password}
            onChange={set('password')}
            required
            autoComplete={setup ? 'new-password' : 'current-password'}
          />
          <Problem>{error}</Problem>
          <Button type="submit" tone="primary" disabled={busy}>
            {setup ? 'Create account' : 'Sign in'}
          </Button>
        </form>
      </Card>
    </main>
  )
}

const ranks: Role[] = ['viewer', 'operator', 'approver', 'admin']

function Shell({ user, demo, onSignOut }: { user: User; demo: boolean; onSignOut: () => void }) {
  const path = usePath()
  const [open, setOpen] = useState(false)
  const overview = useApi<Overview>('/overview?days=30', 15)
  const { data } = overview
  const can = (role: Role) => ranks.indexOf(user.role) >= ranks.indexOf(role)
  const counts: Record<string, number | undefined> = {
    '/approvals': data?.approvals,
    '/findings': data?.findings.high,
    '/tools': data?.reviews,
    '/agents': data?.requests,
  }
  const waiting = data && data.approvals + data.reviews + data.requests
  const page = pages.find(([p]) => p === path)?.[2] ?? details.find(([p]) => path.startsWith(p))
  // biome-ignore lint/correctness/useExhaustiveDependencies: a new page closes the menu
  useEffect(() => setOpen(false), [path])

  return (
    <SessionContext value={{ user, can, overview }}>
      <div className="shell">
        <aside className={`side ${open ? 'open' : ''}`}>
          <Link className="brand" href="/">
            <img src="/favicon.svg" alt="" />
            Agent Governance
          </Link>
          <Button className="menu-button" small aria-expanded={open} onClick={() => setOpen(!open)}>
            Menu
            {!!waiting && <span className="count">{waiting}</span>}
          </Button>
          <nav aria-label="Main">
            {pages.map(([p, name]) => (
              <Link key={p} href={p} aria-current={path === p || (p !== '/' && path.startsWith(`${p}/`)) ? 'page' : undefined}>
                {name}
                {!!counts[p] && <span className="count">{counts[p]}</span>}
              </Link>
            ))}
          </nav>
          <footer>
            {data && !data.control.halted && can('operator') && (
              <Ask
                label="Stop all agents"
                title="Stop all agents"
                tone="danger"
                confirm="Stop all agents now"
                reason="Reason"
                text={
                  <p>
                    Every running answer and tool call ends within a second, and no agent can start a new one. Only an administrator can let
                    them run again.
                  </p>
                }
                action={(reason) => post('/halt', { halted: true, reason }).then(overview.reload)}
              />
            )}
            <div className="row apart">
              <Link href="/settings" title={user.email}>
                {user.name}
              </Link>
              <Button small tone="quiet" onClick={onSignOut}>
                Sign out
              </Button>
            </div>
            <Theme />
          </footer>
        </aside>
        <div>
          {demo && <p className="banner">This is a demo. Its agents, people, and numbers are invented.</p>}
          {data?.control.halted && (
            <div className="banner stop" role="alert">
              <span>
                All agents are stopped: {data.control.halted_reason} ({data.control.halted_by?.replace('user:', '')})
              </span>
              {can('admin') && (
                <Ask
                  label="Let agents run again"
                  title="Let agents run again"
                  reason="Reason"
                  text={<p>Agents that were stopped one by one stay stopped.</p>}
                  action={(reason) => post('/halt', { halted: false, reason }).then(overview.reload)}
                />
              )}
            </div>
          )}
          <Boundary key={path}>
            {Array.isArray(page) ? page[1](decodeURIComponent(path.slice(page[0].length))) : (page ?? <NotFound />)}
          </Boundary>
        </div>
      </div>
    </SessionContext>
  )
}

function NotFound() {
  return (
    <Page title="Page not found">
      <p>
        There is no page at this address. <Link href="/">Go to the overview</Link>
      </p>
    </Page>
  )
}

const themes = { auto: 'System theme', light: 'Light theme', dark: 'Dark theme' }
type ThemeName = keyof typeof themes

const dark = matchMedia('(prefers-color-scheme: dark)')

export function applyTheme() {
  const wanted = (localStorage.getItem('theme') ?? 'auto') as ThemeName
  document.documentElement.dataset.theme = wanted === 'auto' ? (dark.matches ? 'dark' : 'light') : wanted
  return wanted
}

dark.addEventListener('change', applyTheme)

function Theme() {
  const [theme, setTheme] = useState(applyTheme)
  return (
    <select
      aria-label="Theme"
      value={theme}
      onChange={(event) => {
        localStorage.setItem('theme', event.target.value)
        setTheme(applyTheme())
      }}
    >
      {Object.entries(themes).map(([key, text]) => (
        <option key={key} value={key}>
          {text}
        </option>
      ))}
    </select>
  )
}
