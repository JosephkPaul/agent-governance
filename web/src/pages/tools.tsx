import { useState } from 'react'
import { EffectBadge, HealthBadge, ToolBadge } from '../labels'
import { del, post, put, useAction, useApi } from '../lib/api'
import { ago, count, date, person } from '../lib/format'
import { useQuery } from '../lib/router'
import type { Tool, ToolDefinition, ToolServer } from '../lib/types'
import { useMe } from '../session'
import { Ask, Badge, Button, Card, Check, Choice, Dialog, Diff, Facts, Load, Page, Problem, Table, Text } from '../ui'

const waits = (t: Tool) => t.present && (t.status === 'new' || t.status === 'changed')

export function ToolsPage() {
  const { can, overview } = useMe()
  const state = useApi<ToolServer[]>('/servers', 15)
  const [open, setOpen] = useQuery('tool')
  const [editing, setEditing] = useState<ToolServer | 'new'>()
  const { busy, error, run } = useAction()
  const changed = () => {
    state.reload()
    overview.reload()
  }
  const shown = state.data?.flatMap((s) => s.tools).find((t) => t.id === open)
  return (
    <Page
      title="Tools"
      lead="Tool servers and the tools that agents can reach through the gateway. An agent sees a tool only after somebody has reviewed it."
      actions={
        <>
          {can('operator') && (
            <Button disabled={busy} onClick={() => run(() => post('/servers/refresh').then(changed))}>
              Look for tools now
            </Button>
          )}
          {can('admin') && (
            <Button tone="primary" onClick={() => setEditing('new')}>
              Connect a server
            </Button>
          )}
        </>
      }
    >
      <Problem>{error}</Problem>
      <Load state={state}>
        {(servers) => {
          const waiting = servers.flatMap((s) => (s.enabled ? s.tools : [])).filter(waits)
          return (
            <>
              {waiting.length > 0 && (
                <Card title={`${waiting.length === 1 ? 'One tool waits' : `${waiting.length} tools wait`} for a review`}>
                  <ul className="list">
                    {waiting.map((t) => (
                      <li key={t.id}>
                        <div className="row apart">
                          <div className="row">
                            <span className="mono">{t.public}</span>
                            <ToolBadge value={t.status} />
                            <Warnings tool={t} />
                          </div>
                          <Button small tone="primary" onClick={() => setOpen(t.id)}>
                            Review
                          </Button>
                        </div>
                        <p className="quiet">{(t.proposed ?? t.definition).description}</p>
                      </li>
                    ))}
                  </ul>
                </Card>
              )}
              {servers.length === 0 && (
                <Card>
                  <p className="empty">
                    No tool server is connected yet. The gateway works with every server that speaks the Model Context Protocol.
                  </p>
                </Card>
              )}
              {servers.map((s) => (
                <Card
                  key={s.id}
                  flush
                  title={s.name}
                  note={s.url || 'Started by the platform on this machine'}
                  actions={
                    <>
                      <HealthBadge healthy={s.healthy} enabled={s.enabled} detail={s.status_detail} />
                      {can('admin') && s.managed_by !== 'config' && (
                        <Button small onClick={() => setEditing(s)}>
                          Edit
                        </Button>
                      )}
                    </>
                  }
                >
                  {s.status_detail && <Problem>{s.status_detail}</Problem>}
                  <Table
                    rows={s.tools}
                    id={(t) => t.id}
                    empty="This server offers no tools."
                    columns={[
                      {
                        head: 'Tool',
                        cell: (t) => (
                          <button type="button" className="as-link mono" onClick={() => setOpen(t.id)}>
                            {t.name}
                          </button>
                        ),
                        sort: (t) => t.name,
                      },
                      {
                        head: 'State',
                        cell: (t) => (t.present ? <ToolBadge value={t.status} /> : <Badge>Gone</Badge>),
                        sort: (t) => t.status,
                      },
                      { head: 'Effect', cell: (t) => <EffectBadge value={t.effect} />, sort: (t) => t.effect },
                      {
                        head: 'Data',
                        cell: (t) => [t.sensitive && 'sensitive', t.open_world && 'from outside'].filter(Boolean).join(', '),
                      },
                      { head: 'What it does', cell: (t) => <span className="clamp">{t.definition.description}</span>, wide: true },
                      { head: 'Reviewed by', cell: (t) => person(t.decided_by) },
                    ]}
                  />
                </Card>
              ))}
            </>
          )
        }}
      </Load>
      {shown && <Review key={shown.proposed_hash || shown.hash} tool={shown} onClose={() => setOpen('')} onChange={changed} />}
      {editing && (
        <ServerForm
          server={editing === 'new' ? undefined : editing}
          onClose={() => setEditing(undefined)}
          onDone={() => {
            setEditing(undefined)
            changed()
          }}
        />
      )}
    </Page>
  )
}

const signs: Record<string, string> = {
  hidden_text: 'Contains invisible characters',
  overrides_instructions: 'Tells the model to ignore its instructions',
  asks_for_secrecy: 'Tells the model to hide something from people',
  imitates_system_message: 'Imitates a system message',
  asks_to_send_secrets: 'Asks for keys or passwords',
  steers_other_tools: 'Tries to control how other tools are used',
  invalid_schema: 'Its parameters are not described correctly',
}

function Warnings({ tool }: { tool: Tool }) {
  return tool.warnings.map((w) => (
    <Badge key={w} tone="critical">
      {signs[w] ?? w}
    </Badge>
  ))
}

const asText = (d: ToolDefinition) =>
  [
    d.title && `Title: ${d.title}`,
    d.description,
    `Parameters: ${JSON.stringify(d.inputSchema, null, 2)}`,
    d.outputSchema && `Result: ${JSON.stringify(d.outputSchema, null, 2)}`,
  ]
    .filter(Boolean)
    .join('\n\n')

function Review({ tool: t, onClose, onChange }: { tool: Tool; onClose: () => void; onChange: () => void }) {
  const { can } = useMe()
  const now = t.proposed ?? t.definition
  const [effect, setEffect] = useState(t.effect)
  const [openWorld, setOpenWorld] = useState(t.open_world)
  const [sensitive, setSensitive] = useState(t.sensitive)
  const { busy, error, run } = useAction()
  const decide = (status: 'approved' | 'blocked') =>
    run(async () => {
      await post(`/tools/${t.id}/decide`, { status, effect, open_world: openWorld, sensitive, hash: t.proposed_hash || t.hash })
      onChange()
      onClose()
    })
  return (
    <Dialog wide title={t.public} onClose={onClose}>
      <div className="stack">
        <div className="row">
          <ToolBadge value={t.status} />
          <Warnings tool={t} />
          {t.decided_by && (
            <small>
              reviewed by {person(t.decided_by)} on {date(t.decided_at)}
            </small>
          )}
        </div>
        {t.proposed ? (
          <>
            <p>The server changed this tool after the review. Models would now read this:</p>
            <Diff before={asText(t.definition)} after={asText(t.proposed)} />
          </>
        ) : (
          <pre className="code">{asText(now)}</pre>
        )}
        {can('approver') ? (
          <>
            <div className="pair">
              <Choice
                label="What does it do to data?"
                value={effect}
                onChange={setEffect}
                options={[
                  ['read', 'It only reads'],
                  ['write', 'It changes data'],
                  ['destructive', 'It can delete or overwrite data'],
                ]}
                hint="Policies use your answer, not what the server claims."
              />
              <div className="stack">
                <Check
                  label="It returns content from outside"
                  hint="Such as web pages or emails, where a stranger could hide instructions."
                  value={openWorld}
                  onChange={setOpenWorld}
                />
                <Check
                  label="It returns sensitive data"
                  hint="Such as customer data or internal documents."
                  value={sensitive}
                  onChange={setSensitive}
                />
              </div>
            </div>
            <Problem>{error}</Problem>
            <footer className="row end">
              <Button tone="danger" disabled={busy} onClick={() => decide('blocked')}>
                Block
              </Button>
              <Button tone="primary" disabled={busy || !t.present} onClick={() => decide('approved')}>
                {t.status === 'approved' ? 'Save' : 'Approve'}
              </Button>
            </footer>
          </>
        ) : (
          <p className="quiet">Your role does not allow you to review tools.</p>
        )}
      </div>
    </Dialog>
  )
}

function ServerForm({ server, onClose, onDone }: { server?: ToolServer; onClose: () => void; onDone: () => void }) {
  const [form, setForm] = useState({
    name: server?.name ?? '',
    url: server?.url ?? '',
    token: '',
    internal: server?.internal ?? false,
    enabled: server?.enabled ?? true,
  })
  const { busy, error, run } = useAction()
  const set = <K extends keyof typeof form>(key: K, value: (typeof form)[K]) => setForm((old) => ({ ...old, [key]: value }))
  const save = () => {
    const body = { ...form, token: form.token || (server ? null : '') }
    return (server ? put(`/servers/${server.id}`, body) : post('/servers', body)).then(onDone)
  }
  return (
    <Dialog title={server ? `Edit ${server.name}` : 'Connect a tool server'} onClose={onClose}>
      <form
        onSubmit={(event) => {
          event.preventDefault()
          run(save)
        }}
      >
        <Text
          label="Name"
          value={form.name}
          onChange={(v) => set('name', v)}
          required
          autoFocus
          hint="Agents see its tools as name__tool."
        />
        <Text
          label="Address"
          type="url"
          value={form.url}
          onChange={(v) => set('url', v)}
          required
          placeholder="https://tools.example.com/mcp"
          hint="If the server expects its key in the address, write {token} there and enter the key below."
        />
        <Text
          label="Access token"
          type="password"
          value={form.token}
          onChange={(v) => set('token', v)}
          autoComplete="off"
          hint={
            server?.has_token
              ? 'A token is stored. Leave this empty to keep it.'
              : 'Only if the server needs one. It is stored encrypted, and agents never see it.'
          }
        />
        <Check
          label="In our own network"
          hint="Without this, the gateway refuses private addresses, so that nobody can use it to reach internal systems."
          value={form.internal}
          onChange={(v) => set('internal', v)}
        />
        <Check label="Switched on" value={form.enabled} onChange={(v) => set('enabled', v)} />
        {server && (
          <Facts
            items={[
              ['Tools', count(server.tools.length)],
              ['Checked', ago(server.checked_at)],
            ]}
          />
        )}
        <Problem>{error}</Problem>
        <footer className="row apart">
          {server ? (
            <Ask
              tone="danger"
              label="Delete"
              title={`Delete ${server.name}`}
              text={<p>No agent can use its tools anymore, and their reviews are lost.</p>}
              action={() => del(`/servers/${server.id}`).then(onDone)}
            />
          ) : (
            <span />
          )}
          <div className="row">
            <Button onClick={onClose}>Cancel</Button>
            <Button type="submit" tone="primary" disabled={busy}>
              {busy ? 'Connecting…' : 'Save'}
            </Button>
          </div>
        </footer>
      </form>
    </Dialog>
  )
}
