import { useState } from 'react'
import { del, post, put, useAction, useApi } from '../lib/api'
import { ago, date, words } from '../lib/format'
import type { Role, User } from '../lib/types'
import { useMe } from '../session'
import { Ask, Badge, Button, Card, Choice, Dialog, Facts, Load, Page, Problem, Secret, Table, Text } from '../ui'

export function SettingsPage() {
  const { can } = useMe()
  return (
    <Page title="Settings">
      {can('admin') && <People />}
      <div className="halves">
        <Tokens />
        <Password />
      </div>
      <Configuration />
    </Page>
  )
}

const roles: [Role, string][] = [
  ['viewer', 'Viewer: sees everything, changes nothing'],
  ['operator', 'Operator: registers and stops agents, manages keys'],
  ['approver', 'Approver: also approves agents, models, tools, and calls'],
  ['admin', 'Administrator: also manages people, servers, budgets, and policies'],
]

function People() {
  const { user } = useMe()
  const state = useApi<User[]>('/people')
  const [adding, setAdding] = useState(false)
  const [changing, setChanging] = useState<User>()
  return (
    <Card
      flush
      title="People"
      actions={
        <Button small tone="primary" onClick={() => setAdding(true)}>
          Add a person
        </Button>
      }
    >
      <Load state={state}>
        {(people) => (
          <Table
            rows={people}
            id={(p) => p.id}
            columns={[
              { head: 'Name', cell: (p) => p.name, sort: (p) => p.name },
              { head: 'Email', cell: (p) => p.email, sort: (p) => p.email },
              { head: 'Role', cell: (p) => words(p.role), sort: (p) => p.role },
              { head: 'State', cell: (p) => (p.disabled ? <Badge>Closed</Badge> : <Badge tone="good">Open</Badge>) },
              { head: 'Last sign-in', cell: (p) => ago(p.last_login_at), sort: (p) => p.last_login_at ?? '' },
              {
                head: '',
                right: true,
                cell: (p) =>
                  p.id !== user.id && (
                    <Button small onClick={() => setChanging(p)}>
                      Change
                    </Button>
                  ),
              },
            ]}
          />
        )}
      </Load>
      {adding && (
        <NewPerson
          onClose={() => setAdding(false)}
          onDone={() => {
            setAdding(false)
            state.reload()
          }}
        />
      )}
      {changing && (
        <ChangePerson
          person={changing}
          onClose={() => setChanging(undefined)}
          onDone={() => {
            setChanging(undefined)
            state.reload()
          }}
        />
      )}
    </Card>
  )
}

function NewPerson({ onClose, onDone }: { onClose: () => void; onDone: () => void }) {
  const [form, setForm] = useState({ name: '', email: '', password: '', role: 'viewer' as Role })
  const { busy, error, run } = useAction()
  const set =
    <K extends keyof typeof form>(key: K) =>
    (value: (typeof form)[K]) =>
      setForm((old) => ({ ...old, [key]: value }))
  return (
    <Dialog title="Add a person" onClose={onClose}>
      <form
        onSubmit={(event) => {
          event.preventDefault()
          run(() => post('/people', form).then(onDone))
        }}
      >
        <Text label="Name" value={form.name} onChange={set('name')} required autoFocus />
        <Text label="Email" type="email" value={form.email} onChange={set('email')} required autoComplete="off" />
        <Text
          label="First password"
          type="password"
          value={form.password}
          onChange={set('password')}
          required
          autoComplete="new-password"
          hint="At least 12 characters. The person can change it here after signing in."
        />
        <Choice label="Role" value={form.role} options={roles} onChange={set('role')} />
        <Problem>{error}</Problem>
        <footer className="row end">
          <Button onClick={onClose}>Cancel</Button>
          <Button type="submit" tone="primary" disabled={busy}>
            Add
          </Button>
        </footer>
      </form>
    </Dialog>
  )
}

function ChangePerson({ person: p, onClose, onDone }: { person: User; onClose: () => void; onDone: () => void }) {
  const [role, setRole] = useState(p.role)
  const [password, setPassword] = useState('')
  const { busy, error, run } = useAction()
  return (
    <Dialog title={p.name} onClose={onClose}>
      <form
        onSubmit={(event) => {
          event.preventDefault()
          run(async () => {
            if (role !== p.role) await put(`/people/${p.id}`, { role, disabled: p.disabled })
            if (password) await post(`/people/${p.id}/password`, { password })
            onDone()
          })
        }}
      >
        <Choice label="Role" value={role} options={roles} onChange={setRole} />
        <Text
          label="New password"
          type="password"
          value={password}
          onChange={setPassword}
          autoComplete="new-password"
          hint="Leave this empty to keep the password. A new one signs the person out everywhere."
        />
        <Problem>{error}</Problem>
        <footer className="row apart">
          <Ask
            tone={p.disabled ? undefined : 'danger'}
            label={p.disabled ? 'Open the account' : 'Close the account'}
            title={p.disabled ? `Open the account of ${p.name}` : `Close the account of ${p.name}`}
            text={!p.disabled && <p>The person is signed out at once. Agents that they answer for appear in the findings.</p>}
            action={() => put(`/people/${p.id}`, { role: p.role, disabled: !p.disabled }).then(onDone)}
          />
          <div className="row">
            <Button onClick={onClose}>Cancel</Button>
            <Button type="submit" tone="primary" disabled={busy || (role === p.role && !password)}>
              Save
            </Button>
          </div>
        </footer>
      </form>
    </Dialog>
  )
}

interface Token {
  id: string
  name: string
  created_at: string
  expires_at: string
  last_used_at?: string
}

function Tokens() {
  const state = useApi<Token[]>('/me/tokens')
  const [name, setName] = useState('')
  const [days, setDays] = useState('90')
  const [secret, setSecret] = useState('')
  const { busy, error, run } = useAction()
  return (
    <Card title="Your access tokens" note="For the command line and for pipelines. A token may do what you may do.">
      <div className="stack">
        {secret && <Secret value={secret}>This is the new token. It is shown only once.</Secret>}
        <form
          className="filters"
          onSubmit={(event) => {
            event.preventDefault()
            run(async () => {
              setSecret((await post<{ secret: string }>('/me/tokens', { name, days: Number(days) })).secret)
              setName('')
              state.reload()
            })
          }}
        >
          <Text label="Name" value={name} onChange={setName} required placeholder="Repository scanner" />
          <Choice
            label="Valid for"
            value={days}
            onChange={setDays}
            options={[
              ['7', '7 days'],
              ['30', '30 days'],
              ['90', '90 days'],
              ['365', '1 year'],
            ]}
          />
          <Button type="submit" disabled={busy || !name.trim()}>
            Create token
          </Button>
        </form>
        <Problem>{error}</Problem>
        <Load state={state}>
          {(tokens) => (
            <Table
              rows={tokens}
              id={(t) => t.id}
              empty="No tokens."
              columns={[
                { head: 'Name', cell: (t) => t.name },
                { head: 'Expires', cell: (t) => date(t.expires_at) },
                { head: 'Last used', cell: (t) => ago(t.last_used_at) },
                {
                  head: '',
                  right: true,
                  cell: (t) => (
                    <Ask
                      small
                      tone="danger"
                      label="Revoke"
                      title={`Revoke the token ${t.name}`}
                      action={() => del(`/me/tokens/${t.id}`).then(state.reload)}
                    />
                  ),
                },
              ]}
            />
          )}
        </Load>
      </div>
    </Card>
  )
}

function Password() {
  const { user } = useMe()
  const [form, setForm] = useState({ current: '', new: '' })
  const { busy, error, run } = useAction()
  return (
    <Card title="Your password" note={`You are signed in as ${user.email} (${words(user.role).toLowerCase()}).`}>
      <form
        onSubmit={(event) => {
          event.preventDefault()
          // A new password ends every session, so the sign-in page follows.
          run(() => post('/me/password', form).then(() => location.reload()))
        }}
      >
        <Text
          label="Current password"
          type="password"
          value={form.current}
          onChange={(v) => setForm({ ...form, current: v })}
          required
          autoComplete="current-password"
        />
        <Text
          label="New password"
          type="password"
          value={form.new}
          onChange={(v) => setForm({ ...form, new: v })}
          required
          autoComplete="new-password"
          hint="At least 12 characters. You then have to sign in again everywhere."
        />
        <Problem>{error}</Problem>
        <div>
          <Button type="submit" disabled={busy}>
            Change password
          </Button>
        </div>
      </form>
    </Card>
  )
}

type Settings = Record<string, string | Record<string, unknown>>

const show = (value: unknown): string =>
  typeof value === 'boolean'
    ? value
      ? 'on'
      : 'off'
    : typeof value === 'object'
      ? JSON.stringify(value)
      : value === ''
        ? 'not set'
        : String(value)

function Configuration() {
  const state = useApi<Settings>('/settings')
  return (
    <Card
      title="Configuration"
      note="These settings come from the configuration file and from environment variables. A change takes effect after a restart."
    >
      <Load state={state}>
        {(all) => (
          <div className="stack">
            <Facts
              items={Object.entries(all)
                .filter(([, v]) => typeof v === 'string')
                .map(
                  ([key, v]) =>
                    [
                      words(key),
                      <span key={key} className="mono">
                        {show(v)}
                      </span>,
                    ] as const,
                )}
            />
            {Object.entries(all)
              .filter(([, v]) => typeof v === 'object')
              .sort(([a], [b]) => a.localeCompare(b))
              .map(([section, values]) => (
                <details key={section}>
                  <summary>{words(section)}</summary>
                  <Facts
                    items={Object.entries(values as object)
                      .sort(([a], [b]) => a.localeCompare(b))
                      .map(
                        ([key, v]) =>
                          [
                            words(key),
                            <span key={key} className="mono">
                              {show(v)}
                            </span>,
                          ] as const,
                      )}
                  />
                </details>
              ))}
          </div>
        )}
      </Load>
    </Card>
  )
}
