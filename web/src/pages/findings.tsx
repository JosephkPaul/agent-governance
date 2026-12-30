import { useState } from 'react'
import { SeverityBadge } from '../labels'
import { post, useAction, useApi } from '../lib/api'
import { ago, count, person, shortModel, words } from '../lib/format'
import { Link, useQuery } from '../lib/router'
import type { AgentRow, Discovery, Finding } from '../lib/types'
import { useMe } from '../session'
import { Ask, Badge, Button, Card, Choice, Dialog, Load, Page, Problem, Switcher } from '../ui'

const list = (value: unknown) => (Array.isArray(value) ? value.map(String) : [])

// advice says what to do about a finding and where.
export function advice(f: Finding): { text: string; href: string } {
  const agent = `/agents/${f.agent_id}`
  switch (f.kind) {
    case 'ownerless':
      return { text: 'Name a new sponsor or owner.', href: agent }
    case 'unregistered':
      return { text: 'Register it, connect it to an agent that is registered, or ignore it.', href: '/findings' }
    case 'overlap':
      return { text: 'Compare the two agents and retire one of them if they do the same work.', href: agent }
    case 'idle':
      return { text: 'Retire it if nobody needs it anymore.', href: agent }
    case 'overdue_review':
      return { text: 'Check whether the registration is still right, then confirm it.', href: agent }
    case 'key_expiring':
      return { text: 'Issue a new key and give it to the agent before the old one ends.', href: `${agent}?view=keys` }
    case 'unused_permissions':
      return { text: 'Remove the tools that it does not need from its registration.', href: `${agent}?view=permissions` }
    case 'many_tools':
      return {
        text: 'Let the agent use the address /mcp/search, which finds tools when they are needed.',
        href: `${agent}?view=permissions`,
      }
    case 'often_refused':
      return { text: 'Look at what was refused.', href: `/audit?agent=${f.agent_id}&decision=deny` }
    case 'loop':
      return { text: 'Look at the sessions in which it repeated itself.', href: `/sessions?agent=${f.agent_id}` }
    case 'unstable_prompt':
      return { text: 'Move parts that change, such as the time, from the beginning of its prompt to the end.', href: agent }
    case 'over_budget':
      return { text: 'Raise the budget or find out what costs so much.', href: '/budgets' }
    case 'server_unreachable':
      return { text: 'Check the server.', href: '/tools' }
    case 'tool_changed':
    case 'tool_review':
      return { text: 'Review the tools.', href: '/tools' }
    case 'restricted_licence':
    case 'model_review':
      return { text: 'Decide about the models.', href: '/models' }
    case 'model_update':
      return { text: 'Put the successor on trial. It then proves itself on a small share of the work.', href: '/models' }
  }
  return { text: '', href: f.agent_id ? agent : '/findings' }
}

const views = [
  ['open', 'Open'],
  ['dismissed', 'Accepted'],
  ['closed', 'Solved'],
] as const

export function Findings() {
  const { can, overview } = useMe()
  const [status, setStatus] = useQuery('status', 'open')
  const findings = useApi<Finding[]>(`/findings?status=${status}`, 30)
  const discoveries = useApi<Discovery[]>('/discoveries?status=open', 30)
  const { busy, error, run } = useAction()
  const reload = () => {
    findings.reload()
    discoveries.reload()
    overview.reload()
  }
  return (
    <Page
      title="Findings"
      lead="Signs of agent sprawl, wasted money, and risk. The platform looks for them every five minutes."
      actions={
        can('operator') && (
          <Button disabled={busy} onClick={() => run(() => post('/findings/check').then(reload))}>
            Check now
          </Button>
        )
      }
    >
      <Problem>{error}</Problem>
      {status === 'open' && (
        <Load state={discoveries}>{(found) => found.length > 0 && <Unregistered found={found} onChange={reload} />}</Load>
      )}
      <Card
        title="Findings"
        actions={<Switcher label="State" value={status as (typeof views)[number][0]} options={views} onChange={setStatus} />}
      >
        <Load state={findings}>
          {(all) => {
            const shown = all.filter((f) => status !== 'open' || f.kind !== 'unregistered')
            if (shown.length === 0) return <p className="good-news">{status === 'open' ? 'No open findings.' : 'Nothing here.'}</p>
            return (
              <ul className="list">
                {shown.map((f) => (
                  <Entry key={f.id} finding={f} onChange={reload} />
                ))}
              </ul>
            )
          }}
        </Load>
      </Card>
    </Page>
  )
}

function Entry({ finding: f, onChange }: { finding: Finding; onChange: () => void }) {
  const { can } = useMe()
  const { text, href } = advice(f)
  const names = [...list(f.detail.unused), ...list(f.detail.tools), ...list(f.detail.models).map(shortModel)]
  return (
    <li>
      <div className="row apart">
        <div className="row">
          <SeverityBadge value={f.severity} />
          <strong>{words(f.kind)}</strong>
          <small>first seen {ago(f.first_seen)}</small>
        </div>
        {can('approver') && f.status === 'open' && (
          <Ask
            small
            tone="quiet"
            label="Accept"
            title="Accept this finding"
            text={<p>It disappears from the list for as long as the situation stays the same. Your reason is kept in the audit log.</p>}
            reason="Why is this acceptable?"
            action={(reason) => post(`/findings/${f.id}/dismiss`, { reason }).then(onChange)}
          />
        )}
        {can('approver') && f.status === 'dismissed' && (
          <Ask
            small
            tone="quiet"
            label="Open again"
            title="Open this finding again"
            reason="Reason"
            optional
            action={(reason) => post(`/findings/${f.id}/reopen`, { reason }).then(onChange)}
          />
        )}
      </div>
      <p>{f.title}</p>
      {names.length > 0 && <p className="mono names">{names.join(', ')}</p>}
      {f.status === 'open' && text && (
        <p>
          <Link href={href}>{text}</Link>
        </p>
      )}
      {f.status === 'dismissed' && (
        <p className="quiet">
          Accepted by {person(f.closed_by)}: {f.note}
        </p>
      )}
    </li>
  )
}

function Unregistered({ found, onChange }: { found: Discovery[]; onChange: () => void }) {
  const { can } = useMe()
  const [linking, setLinking] = useState<Discovery>()
  return (
    <Card
      title="Agents that nobody has registered"
      note="Seen in telemetry or found by the scanner in a repository. They run without permissions, budgets, or an owner."
    >
      <ul className="list">
        {found.map((d) => (
          <li key={d.id}>
            <div className="row">
              <strong>{d.name}</strong>
              <Badge tone={d.source === 'telemetry' ? 'critical' : 'warning'}>
                {d.source === 'telemetry' ? 'Running' : 'In a repository'}
              </Badge>
              <small>last seen {ago(d.last_seen)}</small>
            </div>
            <p>
              {d.location}
              {d.framework && `, built with ${d.framework}`}
              {d.sightings > 1 && `, seen ${count(d.sightings)} times`}
            </p>
            {can('operator') && (
              <div className="row">
                <Link className="button small primary" href={`/agents?register=${d.id}`}>
                  Register
                </Link>
                <Button small onClick={() => setLinking(d)}>
                  It is a registered agent
                </Button>
                <Ask
                  small
                  tone="quiet"
                  label="Ignore"
                  title={`Ignore ${d.name}`}
                  text={<p>Do this only for something that is not an agent or that does not belong to your organisation.</p>}
                  action={() => post(`/discoveries/${d.id}/resolve`, { status: 'ignored', agent_id: '' }).then(onChange)}
                />
              </div>
            )}
          </li>
        ))}
      </ul>
      {linking && (
        <Connect
          found={linking}
          onClose={() => setLinking(undefined)}
          onDone={() => {
            setLinking(undefined)
            onChange()
          }}
        />
      )}
    </Card>
  )
}

function Connect({ found, onClose, onDone }: { found: Discovery; onClose: () => void; onDone: () => void }) {
  const agents = useApi<AgentRow[]>('/agents')
  const [id, setId] = useState('')
  const { busy, error, run } = useAction()
  return (
    <Dialog title={`Which agent is ${found.name}?`} onClose={onClose}>
      <form
        onSubmit={(event) => {
          event.preventDefault()
          run(() => post(`/discoveries/${found.id}/resolve`, { status: 'registered', agent_id: id }).then(onDone))
        }}
      >
        <Choice
          label="Registered agent"
          value={id}
          onChange={setId}
          options={[['', 'Choose one'], ...(agents.data ?? []).map((a) => [a.id, a.spec.name] as const)]}
        />
        <Problem>{error || agents.error}</Problem>
        <footer className="row end">
          <Button onClick={onClose}>Cancel</Button>
          <Button type="submit" tone="primary" disabled={busy || !id}>
            Connect
          </Button>
        </footer>
      </form>
    </Dialog>
  )
}
