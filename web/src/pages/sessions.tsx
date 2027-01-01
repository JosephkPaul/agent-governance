import { useState } from 'react'
import { Waterfall } from '../charts'
import { reasons, tiers } from '../labels'
import { post, useAction, useApi } from '../lib/api'
import { ago, count, dateTime, duration, money, percent, person, shortModel, words } from '../lib/format'
import { Link, useQuery } from '../lib/router'
import type { AgentRow, Decision, Session, SessionPage, Span } from '../lib/types'
import { useMe } from '../session'
import { Badge, Button, Card, Choice, Empty, Facts, Json, Load, Page, Problem, Table, Text } from '../ui'
import { tasks } from './agent-form'

export function Result({ session: s }: { session: Session }) {
  if (!s.outcome_tier) return <Badge>Unknown</Badge>
  const title = tiers[s.outcome_tier]
  if (s.outcome >= 0.75) {
    return (
      <Badge tone="good" title={title}>
        Solved
      </Badge>
    )
  }
  if (s.outcome > 0.25) {
    return (
      <Badge tone="warning" title={title}>
        Partly
      </Badge>
    )
  }
  return (
    <Badge tone="critical" title={title}>
      Not solved
    </Badge>
  )
}

export function SessionTable({ rows, hideAgent }: { rows: Session[]; hideAgent?: boolean }) {
  return (
    <Table
      rows={rows}
      id={(s) => s.id}
      href={(s) => `/sessions/${s.id}`}
      empty="No sessions."
      columns={[
        ...(hideAgent ? [] : [{ head: 'Agent', cell: (s: Session) => s.agent }]),
        { head: 'Task', cell: (s) => words(s.task || 'unknown') },
        { head: 'Model', cell: (s) => shortModel(s.model_id) || 'none' },
        { head: 'Result', cell: (s) => <Result session={s} /> },
        { head: 'Steps', cell: (s) => count(s.steps), right: true },
        { head: 'Switches', cell: (s) => s.switches || '', right: true },
        { head: 'Tokens', cell: (s) => count(s.tokens_in + s.tokens_out), right: true },
        { head: 'Cost', cell: (s) => money(s.cost_usd), right: true },
        { head: 'Last call', cell: (s) => ago(s.last_at) },
      ]}
    />
  )
}

export function Sessions() {
  const [agent, setAgent] = useQuery('agent')
  const [task, setTask] = useQuery('task')
  const [model, setModel] = useQuery('model')
  const [before, setBefore] = useQuery('before')
  const agents = useApi<AgentRow[]>('/agents')
  const query = new URLSearchParams({ agent, task, model, before })
  const sessions = useApi<Session[]>(`/sessions?${query}`, before ? 0 : 10)
  const filter = (set: (v: string) => void) => (value: string) => {
    setBefore('')
    set(value)
  }
  return (
    <Page title="Sessions" lead="A session is one piece of work of an agent, with every model call, tool call, and decision in it.">
      <div className="filters">
        <Choice
          label="Agent"
          value={agent}
          onChange={filter(setAgent)}
          options={[['', 'All agents'], ...(agents.data ?? []).map((a) => [a.id, a.spec.name] as const)]}
        />
        <Choice
          label="Task"
          value={task}
          onChange={filter(setTask)}
          options={[['', 'All tasks'], ...tasks.map((t) => [t, words(t)] as const)]}
        />
        <Text label="Model" type="search" value={model} onChange={filter(setModel)} placeholder="lab/model" />
      </div>
      <Card flush>
        <Load state={sessions}>
          {(rows) => (
            <>
              <SessionTable rows={rows} />
              {(rows.length === 50 || before) && (
                <p className="more row">
                  {before && (
                    <Button small onClick={() => setBefore('')}>
                      Newest
                    </Button>
                  )}
                  {rows.length === 50 && (
                    <Button small onClick={() => setBefore(rows[rows.length - 1].last_at)}>
                      Older
                    </Button>
                  )}
                </p>
              )}
            </>
          )}
        </Load>
      </Card>
    </Page>
  )
}

export function SessionDetail({ id }: { id: string }) {
  const state = useApi<SessionPage>(`/sessions/${encodeURIComponent(id)}`, 10)
  const [selected, setSelected] = useState<Span>()
  const { data } = state
  return (
    <Page
      title={data ? `${words(data.task || 'unknown')} by ${data.agent}` : 'Session'}
      lead={data && `Started ${dateTime(data.started_at)}, last call ${ago(data.last_at)}.`}
      actions={data && <Link href={`/audit?session=${data.id}`}>Audit log of this session</Link>}
    >
      <Load state={state}>
        {(s) => (
          <>
            <Card>
              <Facts
                items={[
                  [
                    'Agent',
                    <Link key="a" href={`/agents/${s.agent_id}`}>
                      {s.agent}
                    </Link>,
                  ],
                  ['Result', <Result key="r" session={s} />],
                  ['Model', shortModel(s.model_id)],
                  ['Steps', `${count(s.steps)}${s.errors ? `, ${s.errors} failed` : ''}`],
                  ['Cost', `${money(s.cost_usd)}${s.saved_usd >= 0.01 ? `, ${money(s.saved_usd)} saved` : ''}`],
                  ['Tokens read', `${count(s.tokens_in)}, ${percent(s.tokens_in ? s.tokens_cached / s.tokens_in : 0)} from the cache`],
                  ['Tokens written', count(s.tokens_out)],
                  [
                    'Has read',
                    [s.untrusted && 'content from outside', s.sensitive && 'sensitive data'].filter(Boolean).join(' and ') ||
                      'nothing of concern',
                  ],
                ]}
              />
            </Card>
            <div className="columns">
              <Card title="What happened" note="Time runs from left to right. Choose a call to see its details.">
                {s.spans.length ? (
                  <Waterfall spans={s.spans} active={selected?.span_id} onSelect={setSelected} />
                ) : (
                  <Empty>The calls of this session are older than the time for which they are kept.</Empty>
                )}
              </Card>
              <div className="stack">
                {selected && <SpanCard span={selected} />}
                <Card title="Choice of model">
                  <Decisions rows={s.decisions} />
                </Card>
                <Card title="Results">
                  {s.outcomes.length === 0 && <p className="quiet">Nobody has said yet whether the work was done.</p>}
                  <ul className="list">
                    {s.outcomes.map((o) => {
                      const stuck = o.source.startsWith('escalation:')
                      return (
                        <li key={o.id}>
                          <strong>{stuck ? `${shortModel(o.model_id)} was stuck` : `${percent(o.value)} by ${person(o.source)}`}</strong>
                          <small>{[tiers[o.tier] ?? o.tier, !stuck && shortModel(o.model_id), ago(o.at)].filter(Boolean).join(', ')}</small>
                          {o.note && <p>{o.note}</p>}
                          {o.taken_over && (
                            <p className="quiet">This does not count in the comparison of models, because another model was stuck here.</p>
                          )}
                        </li>
                      )
                    })}
                  </ul>
                  <Rate id={s.id} onChange={state.reload} />
                </Card>
              </div>
            </div>
          </>
        )}
      </Load>
    </Page>
  )
}

function SpanCard({ span: s }: { span: Span }) {
  return (
    <Card title={s.tool || (s.model_id && shortModel(s.model_id)) || s.name}>
      <Facts
        items={[
          ['Status', words(s.status)],
          !!s.message && ['Message', s.message],
          ['Started', dateTime(s.started_at)],
          ['Took', duration(s.duration_ms)],
          !!s.first_ms && ['First word after', duration(s.first_ms)],
          !!s.tokens_in && ['Tokens read', `${count(s.tokens_in)}, ${count(s.tokens_cached ?? 0)} from the cache`],
          !!s.tokens_out && ['Tokens written', count(s.tokens_out)],
          !!s.cost_usd && ['Cost', money(s.cost_usd)],
        ]}
      />
      {s.attributes && Object.keys(s.attributes).length > 0 && <Json value={s.attributes} />}
    </Card>
  )
}

interface Candidate {
  model_id: string
  success: number
  cost_usd: number
  unpriced?: boolean
  propensity: number
  trial?: boolean
}

interface Handoff {
  mode: string
  coverage: number
}

const modes: Record<string, string> = {
  full: 'the whole conversation',
  masked: 'the conversation without old tool results',
  compact: 'a summary with all goals, limits, and names, and the latest steps',
  trimmed: 'a summary with all limits and the latest steps, but only the beginning and end of long messages',
}

export function Decisions({ rows }: { rows: Decision[] }) {
  if (rows.length === 0) return <p className="quiet">No model has been chosen yet.</p>
  return (
    <ul className="list">
      {rows.map((d) => {
        const candidates = (d.candidates ?? []) as Candidate[]
        const handoff = d.handoff as Handoff | null
        return (
          <li key={d.id}>
            <p>
              <strong>{shortModel(d.model_id)}</strong>
              {d.previous && d.previous !== d.model_id && ` instead of ${shortModel(d.previous)}`}
            </p>
            <small>
              {reasons[d.reason] ?? d.reason}, {ago(d.at)}
            </small>
            {d.previous && handoff?.mode && (
              <p>
                It received {modes[handoff.mode] ?? handoff.mode}, with {percent(handoff.coverage)} of the names and values in use.
              </p>
            )}
            {candidates.length > 1 && (
              <details>
                <summary>{candidates.length} models compared</summary>
                <Table
                  rows={candidates}
                  id={(c) => c.model_id + c.cost_usd}
                  columns={[
                    { head: 'Model', cell: (c) => shortModel(c.model_id) + (c.trial ? ' (trial)' : '') },
                    { head: 'Expected success', cell: (c) => percent(c.success), right: true },
                    { head: 'Expected cost', cell: (c) => (c.unpriced ? 'unknown' : money(c.cost_usd)), right: true },
                  ]}
                />
              </details>
            )}
          </li>
        )
      })}
    </ul>
  )
}

const ratings = [
  [1, 'Solved'],
  [0.5, 'Partly'],
  [0, 'Not solved'],
] as const

function Rate({ id, onChange }: { id: string; onChange: () => void }) {
  const { can } = useMe()
  const [note, setNote] = useState('')
  const { busy, error, run } = useAction()
  if (!can('operator')) return null
  return (
    <div className="form rate">
      <Text label="Was the work done?" value={note} onChange={setNote} placeholder="Note (optional)" />
      <div className="row">
        {ratings.map(([value, label]) => (
          <Button
            key={value}
            small
            disabled={busy}
            onClick={() =>
              run(async () => {
                await post(`/sessions/${id}/outcome`, { value, note })
                setNote('')
                onChange()
              })
            }
          >
            {label}
          </Button>
        ))}
      </div>
      <Problem>{error}</Problem>
    </div>
  )
}
