import { useState } from 'react'
import { ApprovalBadge } from '../labels'
import { post, useAction, useApi } from '../lib/api'
import { ago, dateTime, person } from '../lib/format'
import { Link } from '../lib/router'
import type { Approval } from '../lib/types'
import { useMe } from '../session'
import { Badge, Button, Card, Facts, Json, Load, Page, Problem, Table, Text } from '../ui'

// Approvals lists what waits for a person. With an ID it shows one request,
// which is where links in messages lead.
export function Approvals({ id }: { id?: string }) {
  return id ? <One id={id} /> : <All />
}

function One({ id }: { id: string }) {
  const { overview } = useMe()
  const state = useApi<Approval>(`/approvals/${encodeURIComponent(id)}`, 5)
  const changed = () => {
    state.reload()
    overview.reload()
  }
  return (
    <Page title="Approval" actions={<Link href="/approvals">All approvals</Link>}>
      <Load state={state}>{(request) => <Request request={request} onChange={changed} />}</Load>
    </Page>
  )
}

function All() {
  const { overview } = useMe()
  const state = useApi<Approval[]>('/approvals?limit=200', 5)
  const changed = () => {
    state.reload()
    overview.reload()
  }
  return (
    <Page title="Approvals" lead="Calls that a rule does not allow without a person. The agent waits, or asks again later.">
      <Load state={state}>
        {(all) => {
          const waiting = all.filter((a) => a.status === 'pending')
          const decided = all.filter((a) => a.status !== 'pending')
          return (
            <>
              {waiting.length === 0 && <p className="good-news">Nothing waits for you.</p>}
              {waiting.map((a) => (
                <Request key={a.id} request={a} onChange={changed} />
              ))}
              <Card flush title="Decided">
                <Table
                  rows={decided}
                  id={(a) => a.id}
                  href={(a) => `/approvals/${a.id}`}
                  empty="No decisions yet."
                  columns={[
                    { head: 'What', cell: (a) => <span className="mono">{a.subject}</span>, sort: (a) => a.subject },
                    { head: 'Agent', cell: (a) => a.agent, sort: (a) => a.agent },
                    { head: 'Result', cell: (a) => <ApprovalBadge value={a.status} />, sort: (a) => a.status },
                    { head: 'By', cell: (a) => person(a.decided_by) },
                    { head: 'Note', cell: (a) => a.note, wide: true },
                    { head: 'Asked', cell: (a) => ago(a.requested_at), sort: (a) => a.requested_at },
                  ]}
                />
              </Card>
            </>
          )
        }}
      </Load>
    </Page>
  )
}

const effects: Record<string, string> = { read: 'reads data', write: 'changes data', destructive: 'can destroy data' }

function Request({ request: r, onChange }: { request: Approval; onChange: () => void }) {
  const { can } = useMe()
  const [note, setNote] = useState('')
  const { busy, error, run } = useAction()
  const decide = (approve: boolean) => run(() => post(`/approvals/${r.id}`, { approve, note: note.trim() }).then(onChange))
  const { arguments: args, effect, on_behalf_of: person_, ...rest } = r.detail
  return (
    <Card
      title={
        <>
          {r.agent} wants to use <span className="mono">{r.subject}</span>
        </>
      }
      note={r.reason}
      actions={<ApprovalBadge value={r.status} />}
    >
      <div className="stack">
        {typeof effect === 'string' && effect !== 'read' && (
          <div>
            <Badge tone={effect === 'destructive' ? 'critical' : 'warning'}>This tool {effects[effect] ?? effect}</Badge>
          </div>
        )}
        {args !== undefined && (
          <div>
            <h3>With exactly these values</h3>
            <Json value={args} />
          </div>
        )}
        <Facts
          items={[
            ['Asked', ago(r.requested_at)],
            r.status === 'pending' && ['Expires', dateTime(r.expires_at)],
            !!person_ && ['On behalf of', String(person_)],
            !!r.session_id && [
              'Session',
              <Link key="s" href={`/sessions/${r.session_id}`}>
                What happened before
              </Link>,
            ],
            Array.isArray(rest.rules) && ['Rule', rest.rules.join(', ')],
            !!r.decided_by && ['Decided by', `${person(r.decided_by)}, ${ago(r.decided_at)}`],
            !!r.note && ['Note', r.note],
          ]}
        />
        {r.status === 'pending' &&
          (can('approver') ? (
            <>
              <Text label="Note" value={note} onChange={setNote} placeholder="Optional, the agent can read it" />
              <Problem>{error}</Problem>
              <div className="row decide">
                <Button tone="primary" disabled={busy} onClick={() => decide(true)}>
                  Approve once
                </Button>
                <Button tone="danger" disabled={busy} onClick={() => decide(false)}>
                  Reject
                </Button>
              </div>
            </>
          ) : (
            <p className="quiet">Your role does not allow you to decide about this.</p>
          ))}
      </div>
    </Card>
  )
}
