import { useMemo, useState } from 'react'
import { ChartCard, Days, GroupTable, Ranked } from '../charts'
import { AgentBadge, EffectBadge, OutcomeBadge, RiskBadge, SeverityBadge, stateOf } from '../labels'
import { del, post, useAction, useApi } from '../lib/api'
import { ago, count, date, dateTime, money, percent, person, shortModel, words } from '../lib/format'
import { Link, navigate, useQuery } from '../lib/router'
import type { Agent, AgentPage, AgentRow, Containment, Discovery, Permission, Spec } from '../lib/types'
import { useMe } from '../session'
import { Ask, Badge, Button, Card, Choice, Dialog, Diff, Empty, Facts, Load, Page, Problem, Secret, Switcher, Table, Text } from '../ui'
import { AgentForm, blank } from './agent-form'
import { advice } from './findings'
import { costBars } from './overview'
import { SessionTable } from './sessions'

const filters = [
  ['', 'All that exist'],
  ['pending', 'Waiting for approval'],
  ['active', 'Active'],
  ['stopped', 'Stopped'],
  ['retired', 'Retired or rejected'],
] as const

function matches(a: AgentRow, state: string): boolean {
  const now = stateOf(a)
  switch (state) {
    case 'pending':
      return now === 'pending' || !!a.proposed
    case 'active':
      return now === 'active'
    case 'stopped':
      return now === 'quarantined' || now === 'suspended'
    case 'retired':
      return now === 'retired' || now === 'rejected'
  }
  return now !== 'retired' && now !== 'rejected'
}

export function Agents() {
  const { can, overview } = useMe()
  const agents = useApi<AgentRow[]>('/agents', 15)
  const [state, setState] = useQuery('state')
  const [search, setSearch] = useQuery('q')
  const [register, setRegister] = useQuery('register')
  const wanted = search.toLowerCase().split(/\s+/).filter(Boolean)
  return (
    <Page
      title="Agents"
      lead="Every agent of the organisation, who answers for it, and what it may do."
      actions={
        can('operator') && (
          <Button tone="primary" onClick={() => setRegister('new')}>
            Register an agent
          </Button>
        )
      }
    >
      <div className="filters">
        <Text label="Search" type="search" value={search} onChange={setSearch} placeholder="Name, team, or person" />
        <Choice label="State" value={state} options={filters} onChange={setState} />
      </div>
      <Card flush>
        <Load state={agents}>
          {(all) => (
            <Table
              rows={all.filter((a) => {
                const text = [a.spec.name, a.spec.purpose, a.spec.team, a.spec.owner, a.spec.sponsor].join(' ').toLowerCase()
                return matches(a, state) && wanted.every((w) => text.includes(w))
              })}
              id={(a) => a.id}
              href={(a) => `/agents/${a.slug}`}
              empty={
                all.length
                  ? 'No agent matches.'
                  : 'No agent is registered yet. Register the first one, or scan your repositories with "agentgov scan".'
              }
              columns={[
                { head: 'Agent', cell: (a) => a.spec.name, sort: (a) => a.spec.name },
                {
                  head: 'State',
                  cell: (a) => (
                    <>
                      <AgentBadge agent={a} />
                      {a.proposed && a.approval === 'approved' && <Badge tone="info">Change waits</Badge>}
                    </>
                  ),
                  sort: stateOf,
                },
                { head: 'Risk', cell: (a) => words(a.spec.risk_tier), sort: (a) => ['low', 'medium', 'high'].indexOf(a.spec.risk_tier) },
                { head: 'Team', cell: (a) => a.spec.team, sort: (a) => a.spec.team },
                { head: 'Owner', cell: (a) => a.spec.owner, sort: (a) => a.spec.owner },
                { head: 'Last used', cell: (a) => (a.running ? 'running now' : ago(a.last_seen_at)), sort: (a) => a.last_seen_at ?? '' },
                { head: 'Findings', cell: (a) => (a.findings ? a.findings : ''), sort: (a) => a.findings, right: true },
                { head: 'Cost, 30 days', cell: (a) => money(a.usage.cost_usd), sort: (a) => a.usage.cost_usd, right: true },
              ]}
            />
          )}
        </Load>
      </Card>
      {register && (
        <Register
          from={register === 'new' ? '' : register}
          onClose={() => setRegister('')}
          onDone={(agent) => {
            overview.reload()
            navigate(`/agents/${agent.slug}`)
          }}
        />
      )}
    </Page>
  )
}

function Register({ from, onClose, onDone }: { from: string; onClose: () => void; onDone: (agent: Agent) => void }) {
  const { user } = useMe()
  const found = useApi<Discovery[]>(from ? '/discoveries?status=open' : null)
  const seen = found.data?.find((d) => d.id === from)
  if (from && !found.data && !found.error) return null
  const start: Spec = {
    ...blank,
    sponsor: user.email,
    owner: user.email,
    name: seen?.name ?? '',
    framework: seen?.framework ?? '',
    repository: seen?.source === 'repository' ? seen.location : '',
  }
  return (
    <Dialog wide title={seen ? `Register ${seen.name}` : 'Register an agent'} onClose={onClose}>
      <AgentForm
        start={start}
        submit="Register"
        onClose={onClose}
        onSave={async (spec) => {
          const agent = await post<Agent>('/agents', spec)
          try {
            if (seen) await post(`/discoveries/${seen.id}/resolve`, { status: 'registered', agent_id: agent.id })
          } finally {
            onDone(agent) // the finding stays open if this fails
          }
        }}
      />
    </Dialog>
  )
}

const views = [
  ['', 'Overview'],
  ['permissions', 'Permissions'],
  ['keys', 'Keys'],
  ['sessions', 'Sessions'],
  ['history', 'History'],
] as const

export function AgentDetail({ id }: { id: string }) {
  const state = useApi<AgentPage>(`/agents/${encodeURIComponent(id)}`, 15)
  const [view, setView] = useQuery('view')
  const { data: a } = state
  return (
    <Page title={a?.spec.name ?? 'Agent'} lead={a?.spec.purpose} actions={a && <Actions agent={a} onChange={state.reload} />}>
      <Load state={state}>
        {(agent) => (
          <>
            <Notices agent={agent} onChange={state.reload} />
            <div>
              <Switcher label="View" value={view as (typeof views)[number][0]} options={views} onChange={setView} />
            </div>
            {view === '' && <Summary agent={agent} />}
            {view === 'permissions' && <Permissions agent={agent} />}
            {view === 'keys' && <Keys agent={agent} onChange={state.reload} />}
            {view === 'sessions' && (
              <Card flush>
                <SessionTable rows={agent.sessions} hideAgent />
                <p className="more">
                  <Link href={`/sessions?agent=${agent.id}`}>All sessions of this agent</Link>
                </p>
              </Card>
            )}
            {view === 'history' && <History agent={agent} />}
          </>
        )}
      </Load>
    </Page>
  )
}

const stops: [Containment, string, string][] = [
  ['quarantined', 'Quarantine', 'The agent can still use models, but no tools. Use this when you want to see what it is doing.'],
  ['suspended', 'Suspend', 'The agent cannot use models or tools. A running answer ends within a second.'],
  ['retired', 'Retire', 'The agent has done its work. Its keys stop working for good, and its history stays.'],
]

function Actions({ agent: a, onChange }: { agent: AgentPage; onChange: () => void }) {
  const { can, overview } = useMe()
  const [editing, setEditing] = useState(false)
  const [stopping, setStopping] = useState<Containment | ''>('')
  const [reason, setReason] = useState('')
  const { busy, error, run } = useAction()
  const changed = () => {
    onChange()
    overview.reload()
  }
  if (!can('operator') || a.approval === 'rejected') return null
  const order: Containment[] = ['active', 'quarantined', 'suspended', 'retired']
  const further = stops.filter(([s]) => order.indexOf(s) > order.indexOf(a.containment))
  const chosen = stops.find(([s]) => s === stopping)
  return (
    <>
      {a.containment !== 'retired' && <Button onClick={() => setEditing(true)}>Edit</Button>}
      {a.approval === 'approved' && a.containment !== 'active' && can('admin') && (
        <Ask
          label="Let it run again"
          title={`Let ${a.spec.name} run again`}
          reason="Reason"
          action={(why) => post(`/agents/${a.id}/contain`, { state: 'active', reason: why }).then(changed)}
        />
      )}
      {a.approval === 'approved' && further.length > 0 && (
        <Button tone="danger" onClick={() => setStopping(further[0][0])}>
          Stop
        </Button>
      )}
      {chosen && (
        <Dialog title={`Stop ${a.spec.name}`} onClose={() => setStopping('')}>
          <form
            onSubmit={async (event) => {
              event.preventDefault()
              if (await run(() => post(`/agents/${a.id}/contain`, { state: stopping, reason }).then(changed))) setStopping('')
            }}
          >
            <Switcher
              label="How"
              value={stopping as Containment}
              options={further.map(([s, name]) => [s, name] as const)}
              onChange={setStopping}
            />
            <p>{chosen[2]}</p>
            <Text label="Reason" value={reason} onChange={setReason} lines={3} required />
            <Problem>{error}</Problem>
            <footer className="row end">
              <Button onClick={() => setStopping('')}>Cancel</Button>
              <Button type="submit" tone="danger" disabled={busy || !reason.trim()}>
                {chosen[1]}
              </Button>
            </footer>
          </form>
        </Dialog>
      )}
      {editing && (
        <Dialog wide title={`Edit ${a.spec.name}`} onClose={() => setEditing(false)}>
          <AgentForm
            start={a.proposed ?? a.spec}
            id={a.id}
            submit="Save"
            onClose={() => setEditing(false)}
            onSave={() => {
              setEditing(false)
              changed()
            }}
          />
        </Dialog>
      )}
    </>
  )
}

const asText = (spec: Spec) =>
  Object.entries(spec)
    .map(([key, value]) => (Array.isArray(value) ? [`${key}:`, ...value.map((v) => `  - ${v}`)].join('\n') : `${key}: ${value}`))
    .join('\n')

// Notices shows what needs a decision about this agent.
function Notices({ agent: a, onChange }: { agent: AgentPage; onChange: () => void }) {
  const { can, overview } = useMe()
  const changed = () => {
    onChange()
    overview.reload()
  }
  const isNew = a.approval === 'pending'
  const due = a.approval === 'approved' && a.review_due && new Date(a.review_due).getTime() < Date.now()
  return (
    <>
      {a.stopped && a.approval === 'approved' && <Problem>{a.stopped}</Problem>}
      {(isNew || a.proposed) && a.approval !== 'rejected' && (
        <Card
          title={isNew ? 'This agent waits for approval' : 'A change waits for approval'}
          note={`Requested by ${person(a.requested_by || a.created_by)}. ${isNew ? 'It cannot do anything until somebody approves it.' : 'Until then the approved registration stays in force.'}`}
          actions={
            can('approver') && (
              <>
                <Ask
                  label="Reject"
                  title={isNew ? `Reject ${a.spec.name}` : 'Reject the change'}
                  reason="Reason"
                  action={(note) => post(`/agents/${a.id}/reject`, { note }).then(changed)}
                />
                <Ask
                  tone="primary"
                  label="Approve"
                  title={isNew ? `Approve ${a.spec.name}` : 'Approve the change'}
                  text={isNew ? <p>The agent may then use the models and tools in its registration, within the policy.</p> : undefined}
                  reason="Note"
                  optional
                  action={(note) => post(`/agents/${a.id}/approve`, { note }).then(changed)}
                />
              </>
            )
          }
        >
          {a.proposed && !isNew && <Diff before={asText(a.spec)} after={asText(a.proposed)} />}
        </Card>
      )}
      {due && (
        <Card
          title="The review of this agent is due"
          note="Check its purpose, its people, and its permissions. Then confirm that it is still needed."
          actions={
            can('approver') && (
              <Ask
                tone="primary"
                label="Confirm"
                title={`Confirm ${a.spec.name}`}
                reason="Note"
                optional
                action={(note) => post(`/agents/${a.id}/confirm`, { note }).then(changed)}
              />
            )
          }
        >
          {null}
        </Card>
      )}
      {a.issues.length > 0 && (
        <Card title="Findings">
          <ul className="list">
            {a.issues.map((f) => (
              <li key={f.id}>
                <div className="row">
                  <SeverityBadge value={f.severity} />
                  <strong>{words(f.kind)}</strong>
                </div>
                <p>
                  {f.title}. {advice(f).text}
                </p>
              </li>
            ))}
          </ul>
        </Card>
      )}
    </>
  )
}

function Summary({ agent: a }: { agent: AgentPage }) {
  const { report } = a
  return (
    <>
      <Card>
        <Facts
          items={[
            ['State', <AgentBadge key="s" agent={a} />],
            ['Risk', <RiskBadge key="r" value={a.spec.risk_tier} />],
            ['Answers for it', a.spec.sponsor],
            ['Technical contact', a.spec.owner],
            ['Team', a.spec.team],
            ['Environment', words(a.spec.environment)],
            ['Data', a.spec.data_classes.map(words).join(', ')],
            ['Usual task', a.spec.default_task && words(a.spec.default_task)],
            ['Framework', a.spec.framework],
            ['Repository', a.spec.repository],
            ['Last used', a.running ? 'running now' : ago(a.last_seen_at)],
            ['Next review', date(a.review_due)],
          ]}
        />
      </Card>
      {report.total.calls + report.total.tool_calls === 0 ? (
        <Card>
          <Empty>No calls in the last 30 days.</Empty>
        </Card>
      ) : (
        <>
          <div className="tiles">
            <div className="card tile">
              <span>Cost in 30 days</span>
              <strong>{money(report.total.cost_usd)}</strong>
              <small>{count(report.total.tokens_in + report.total.tokens_out)} tokens</small>
            </div>
            <div className="card tile">
              <span>Model calls</span>
              <strong>{count(report.total.calls)}</strong>
              <small>{percent(report.total.calls ? report.total.errors / report.total.calls : 0, 1)} failed</small>
            </div>
            <div className="card tile">
              <span>Tool calls</span>
              <strong>{count(report.total.tool_calls)}</strong>
              <small>{count(report.total.denied)} calls refused</small>
            </div>
          </div>
          <div className="halves">
            <ChartCard
              title="Cost per day"
              chart={<Days data={report.daily} value={(d) => d.cost_usd} format={money} name="Cost" />}
              table={<GroupTable rows={costBars(report.daily.toReversed(), (d) => date(d.key))} name="Day" format={money} />}
            />
            <ChartCard
              title="Cost by model"
              chart={<Ranked rows={costBars(report.models, (m) => shortModel(m.key))} format={money} />}
              table={<GroupTable rows={costBars(report.models, (m) => shortModel(m.key))} name="Model" format={money} />}
            />
          </div>
        </>
      )}
    </>
  )
}

function Permissions({ agent: a }: { agent: AgentPage }) {
  const table = (rows: Permission[], name: string, empty: string) => (
    <Table
      rows={rows}
      id={(p) => p.name}
      empty={empty}
      columns={[
        { head: name, cell: (p) => <span className="mono">{p.name}</span>, sort: (p) => p.name },
        ...(rows.some((p) => p.effect)
          ? [{ head: 'Effect', cell: (p: Permission) => <EffectBadge value={p.effect ?? ''} />, sort: (p: Permission) => p.effect ?? '' }]
          : []),
        { head: 'Decision', cell: (p) => <OutcomeBadge value={p.outcome} />, sort: (p) => p.outcome },
        { head: 'Why', cell: (p) => p.reason, wide: true },
      ]}
    />
  )
  return (
    <>
      <Card title="What the registration grants">
        <Facts
          items={[
            [
              'Models',
              <span key="m" className="mono">
                {a.spec.models.join(', ') || 'every approved model'}
              </span>,
            ],
            [
              'Tools',
              <span key="t" className="mono">
                {a.spec.tools.join(', ') || 'none'}
              </span>,
            ],
          ]}
        />
      </Card>
      <Card
        flush
        title="Tools"
        note="What the policy decides about a call right now. Some rules also look at the arguments and at what the session has read."
      >
        {table(a.tools, 'Tool', 'This agent may not use any tool.')}
      </Card>
      <Card flush title="Models">
        {table(a.models, 'Model', 'No model server is connected.')}
      </Card>
    </>
  )
}

function Keys({ agent: a, onChange }: { agent: AgentPage; onChange: () => void }) {
  const { can } = useMe()
  const [label, setLabel] = useState('')
  const [secret, setSecret] = useState('')
  const { busy, error, run } = useAction()
  const settings = useApi<{ gateway_url: string }>('/settings')
  const url = settings.data?.gateway_url ?? ''
  return (
    <Card title="Keys" note="An agent proves with a key who it is. The platform stores only a digest of it.">
      <div className="stack">
        {secret && (
          <>
            <Secret value={secret}>This is the new key. It is shown only once, so put it into your secret store now.</Secret>
            <pre className="code">{`OPENAI_BASE_URL=${url}/v1\nOPENAI_API_KEY=${secret}\n\n# Claude Code and other clients of the Messages API\nANTHROPIC_BASE_URL=${url}\nANTHROPIC_AUTH_TOKEN=${secret}\n\n# Tools, for every MCP client\n${url}/mcp`}</pre>
          </>
        )}
        {can('operator') && a.approval === 'approved' && a.containment !== 'retired' && (
          <form
            className="filters"
            onSubmit={(event) => {
              event.preventDefault()
              run(async () => {
                setSecret((await post<{ secret: string }>(`/agents/${a.id}/keys`, { label })).secret)
                setLabel('')
                onChange()
              })
            }}
          >
            <Text label="Name of the new key" value={label} onChange={setLabel} placeholder="Where it will be used" required />
            <Button type="submit" tone="primary" disabled={busy || !label.trim()}>
              Create key
            </Button>
          </form>
        )}
        <Problem>{error}</Problem>
        <Table
          rows={a.keys}
          id={(k) => k.id}
          empty="No keys yet."
          columns={[
            { head: 'Name', cell: (k) => k.label },
            {
              head: 'State',
              cell: (k) =>
                k.revoked_at ? (
                  <Badge>Revoked</Badge>
                ) : new Date(k.expires_at).getTime() < Date.now() ? (
                  <Badge>Expired</Badge>
                ) : (
                  <Badge tone="good">Valid</Badge>
                ),
            },
            { head: 'Expires', cell: (k) => date(k.expires_at), sort: (k) => k.expires_at },
            { head: 'Last used', cell: (k) => ago(k.last_used_at), sort: (k) => k.last_used_at ?? '' },
            { head: 'Created by', cell: (k) => person(k.created_by) },
            {
              head: '',
              right: true,
              cell: (k) =>
                can('operator') &&
                !k.revoked_at && (
                  <Ask
                    small
                    tone="danger"
                    label="Revoke"
                    title={`Revoke the key ${k.label}`}
                    text={<p>Whoever uses this key is locked out within a second.</p>}
                    action={() => del(`/agents/${a.id}/keys/${k.id}`).then(onChange)}
                  />
                ),
            },
          ]}
        />
      </div>
    </Card>
  )
}

function History({ agent: a }: { agent: AgentPage }) {
  const steps = useMemo(() => a.revisions.toSorted((x, y) => y.revision - x.revision), [a.revisions])
  if (steps.length === 0) {
    return (
      <Card>
        <Empty>Nothing has been approved yet.</Empty>
      </Card>
    )
  }
  return (
    <Card title="Approved versions" actions={<Link href={`/audit?agent=${a.id}`}>Audit log of this agent</Link>}>
      <ul className="list">
        {steps.map((r, i) => (
          <li key={r.revision}>
            <p>
              <strong>Version {r.revision}</strong>, approved by {person(r.approved_by)} on {dateTime(r.approved_at)}
              {r.note && `: ${r.note}`}
            </p>
            {steps[i + 1] && <Diff before={asText(steps[i + 1].spec)} after={asText(r.spec)} />}
          </li>
        ))}
      </ul>
    </Card>
  )
}
