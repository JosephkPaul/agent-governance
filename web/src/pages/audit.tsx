import { useState } from 'react'
import { OutcomeBadge } from '../labels'
import { post, useAction, useApi } from '../lib/api'
import { count, dateTime, person } from '../lib/format'
import { useQuery } from '../lib/router'
import type { AgentRow, AuditEvent } from '../lib/types'
import { Button, Card, Choice, Dialog, Facts, Json, Load, Page, Problem, Table } from '../ui'

const kinds = [
  ['', 'Everything'],
  ['tool.', 'Tool calls'],
  ['model.', 'Model calls and models'],
  ['approval.', 'Approvals'],
  ['agent.', 'Agents'],
  ['finding.', 'Findings'],
  ['policy.', 'Policies'],
  ['budget.', 'Budgets'],
  ['server.', 'Tool servers'],
  ['backend.', 'Model servers'],
  ['user.', 'People'],
  ['platform.', 'Emergency stop'],
] as const

interface Verification {
  ok: boolean
  report: { events: number; checkpoints: number; problems?: string[] }
  anchored: number
  verifier_key: string
}

export function AuditLog() {
  const [kind, setKind] = useQuery('kind')
  const [agent, setAgent] = useQuery('agent')
  const [decision, setDecision] = useQuery('decision')
  const [session, setSession] = useQuery('session')
  const [before, setBefore] = useQuery('before')
  const agents = useApi<AgentRow[]>('/agents')
  const state = useApi<AuditEvent[]>(`/audit?${new URLSearchParams({ kind, agent, decision, session, before })}`, before ? 0 : 10)
  const [open, setOpen] = useState<AuditEvent>()
  const [verified, setVerified] = useState<Verification>()
  const { busy, error, run } = useAction()
  const filter = (set: (v: string) => void) => (value: string) => {
    setBefore('')
    set(value)
  }
  return (
    <Page
      title="Audit log"
      lead="Every decision and every change, in a log that shows when somebody has altered it."
      actions={
        <>
          <Button disabled={busy} onClick={() => run(async () => setVerified(await post<Verification>('/audit/verify')))}>
            {busy ? 'Checking…' : 'Verify the log'}
          </Button>
          <a className="button" href="/api/v1/audit/export" download>
            Export
          </a>
        </>
      }
    >
      <Problem>{error}</Problem>
      {verified &&
        (verified.ok ? (
          <p className="good-news">
            The log is complete and unchanged: {count(verified.report.events)} events, {count(verified.report.checkpoints)} signed
            checkpoints
            {verified.anchored > 0 && `, ${count(verified.anchored)} of them compared with the copy outside the database`}.
          </p>
        ) : (
          <Problem>The log has been altered or is damaged. {verified.report.problems?.join(' ')}</Problem>
        ))}
      <div className="filters">
        <Choice label="Kind" value={kind} options={kinds} onChange={filter(setKind)} />
        <Choice
          label="Agent"
          value={agent}
          onChange={filter(setAgent)}
          options={[['', 'All agents'], ...(agents.data ?? []).map((a) => [a.id, a.spec.name] as const)]}
        />
        <Choice
          label="Decision"
          value={decision}
          onChange={filter(setDecision)}
          options={[
            ['', 'All'],
            ['deny', 'Refused'],
            ['needs_approval', 'Needs approval'],
            ['allow', 'Allowed'],
          ]}
        />
        {session && <Button onClick={() => filter(setSession)('')}>Show all sessions</Button>}
      </div>
      <Card flush>
        <Load state={state}>
          {(events) => (
            <>
              <Table
                rows={events}
                id={(e) => String(e.seq)}
                empty="No events."
                limit={500}
                columns={[
                  {
                    head: 'Time',
                    cell: (e) => (
                      <button type="button" className="as-link" onClick={() => setOpen(e)}>
                        {dateTime(e.at)}
                      </button>
                    ),
                  },
                  { head: 'What', cell: (e) => <span className="mono">{e.kind}</span> },
                  { head: 'Who', cell: (e) => (e.agent_id && e.actor.startsWith('agent:') ? e.agent : person(e.actor)) },
                  { head: 'On', cell: (e) => <span className="mono">{e.resource}</span> },
                  { head: 'Decision', cell: (e) => e.decision && <OutcomeBadge value={e.decision} /> },
                ]}
              />
              {(events.length === 100 || before) && (
                <p className="more row">
                  {before && (
                    <Button small onClick={() => setBefore('')}>
                      Newest
                    </Button>
                  )}
                  {events.length === 100 && (
                    <Button small onClick={() => setBefore(String(events[events.length - 1].seq))}>
                      Older
                    </Button>
                  )}
                </p>
              )}
            </>
          )}
        </Load>
      </Card>
      {open && (
        <Dialog wide title={open.kind} onClose={() => setOpen(undefined)}>
          <div className="stack">
            <Facts
              items={[
                ['Number', String(open.seq)],
                ['Time', dateTime(open.at)],
                ['Who', person(open.actor)],
                !!open.agent_id && ['Agent', open.agent],
              ]}
            />
            <Json value={open.record} />
          </div>
        </Dialog>
      )}
    </Page>
  )
}
