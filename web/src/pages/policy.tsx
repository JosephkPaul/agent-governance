import { useState } from 'react'
import { OutcomeBadge } from '../labels'
import { post, useAction, useApi } from '../lib/api'
import { count, dateTime, person } from '../lib/format'
import type { AgentRow, BackendRow, PolicyCheck, PolicyDecision, PolicyVersion, ToolServer } from '../lib/types'
import { useMe } from '../session'
import { Ask, Badge, Button, Card, Check, Choice, Diff, Load, Page, Problem, Table, Text } from '../ui'

interface Policies {
  versions: PolicyVersion[]
  schema: string
  default: string
}

export function PolicyPage() {
  const state = useApi<Policies>('/policies')
  return (
    <Page
      title="Policy"
      lead={
        <>
          Rules in{' '}
          <a href="https://www.cedarpolicy.com" target="_blank" rel="noreferrer">
            Cedar
          </a>{' '}
          that every model call and every tool call has to pass. They can only narrow what the registration of an agent grants.
        </>
      }
    >
      <Load state={state}>{(data) => <Rules key={data.versions[0]?.version} data={data} onChange={state.reload} />}</Load>
    </Page>
  )
}

function Rules({ data, onChange }: { data: Policies; onChange: () => void }) {
  const { can } = useMe()
  const active = data.versions.find((v) => v.active)
  const inForce = active?.source ?? data.default
  const [source, setSource] = useState(inForce)
  const [result, setResult] = useState<PolicyCheck>()
  const { busy, error, run } = useAction()
  const changed = source !== inForce
  const edit = (text: string) => {
    setSource(text)
    setResult(undefined)
  }
  const check = () => run(async () => setResult(await post<PolicyCheck>('/policies/check', { source })))
  return (
    <>
      <Card
        title={changed ? 'Draft' : active ? `Version ${active.version}, in force` : 'Default policy, in force'}
        note={changed ? 'Check what the draft would change before you put it into force.' : undefined}
        actions={
          <>
            {changed && (
              <Button tone="quiet" onClick={() => edit(inForce)}>
                Discard the draft
              </Button>
            )}
            <Button disabled={busy || !changed} onClick={check}>
              Check
            </Button>
            {can('admin') && (
              <Ask
                tone="primary"
                label="Put into force"
                title="Put this policy into force"
                disabled={!changed || !result || result.errors.length > 0}
                text={result && <Impact result={result} />}
                reason="What does it change, and why?"
                action={(note) => post('/policies', { source, note }).then(onChange)}
              />
            )}
          </>
        }
      >
        <textarea className="mono" aria-label="Policy" rows={24} spellCheck={false} value={source} onChange={(e) => edit(e.target.value)} />
        <Problem>{error}</Problem>
        {result && (
          <div className="stack">
            <Impact result={result} />
          </div>
        )}
      </Card>
      <Simulator draft={changed ? source : ''} />
      <Card title="Earlier versions">
        <ul className="list">
          {data.versions.map((v, i) => (
            <li key={v.version}>
              <div className="row apart">
                <div className="row">
                  <strong>Version {v.version}</strong>
                  {v.active && <Badge tone="good">In force</Badge>}
                  <small>
                    {person(v.created_by)}, {dateTime(v.created_at)}
                  </small>
                </div>
                {!v.active && (
                  <Button small onClick={() => edit(v.source)}>
                    Load as a draft
                  </Button>
                )}
              </div>
              {v.note && <p>{v.note}</p>}
              {data.versions[i + 1] && (
                <details>
                  <summary>What it changed</summary>
                  <Diff before={data.versions[i + 1].source} after={v.source} />
                </details>
              )}
            </li>
          ))}
        </ul>
      </Card>
      <Card title="What rules can refer to" note="The schema, with an action for each approved tool. Every rule is checked against it.">
        <details>
          <summary>Show the schema</summary>
          <pre className="code">{data.schema}</pre>
        </details>
      </Card>
    </>
  )
}

function Impact({ result: r }: { result: PolicyCheck }) {
  if (r.errors.length > 0) return <Problem>{r.errors.join('\n')}</Problem>
  if (r.changes.length === 0) {
    return (
      <p className="good-news">
        The draft is valid. For today's agents, models, and tools it changes none of {count(r.compared)} decisions.
      </p>
    )
  }
  return (
    <>
      <p>
        The draft is valid. It changes {count(r.changes.length)} of {count(r.compared)} decisions:
      </p>
      <Table
        rows={r.changes}
        id={(c) => c.agent + c.kind + c.name}
        limit={20}
        columns={[
          { head: 'Agent', cell: (c) => c.agent },
          { head: 'What', cell: (c) => <span className="mono">{c.name}</span> },
          { head: 'Now', cell: (c) => <OutcomeBadge value={c.before} /> },
          { head: 'Then', cell: (c) => <OutcomeBadge value={c.after} /> },
          { head: 'Why', cell: (c) => c.reason, wide: true },
        ]}
      />
    </>
  )
}

// Simulator answers what would happen if an agent did something.
function Simulator({ draft }: { draft: string }) {
  const agents = useApi<AgentRow[]>('/agents')
  const servers = useApi<ToolServer[]>('/servers')
  const backends = useApi<BackendRow[]>('/backends')
  const [agent, setAgent] = useState('')
  const [target, setTarget] = useState('')
  const [args, setArgs] = useState('{}')
  const [untrusted, setUntrusted] = useState(false)
  const [sensitive, setSensitive] = useState(false)
  const [approved, setApproved] = useState(false)
  const [answer, setAnswer] = useState<PolicyDecision>()
  const { busy, error, run } = useAction()
  const tools = (servers.data ?? []).flatMap((s) => s.tools).filter((t) => t.status === 'approved' && t.present)
  const models = [...new Set((backends.data ?? []).flatMap((b) => b.deployments.map((d) => d.model_id)))].sort()
  const kind = target.slice(0, target.indexOf(':'))
  const name = target.slice(target.indexOf(':') + 1)
  return (
    <Card title="What would happen if…" note={draft ? 'The answer uses your draft.' : 'The answer uses the policy in force.'}>
      <form
        onSubmit={(event) => {
          event.preventDefault()
          run(async () => {
            setAnswer(undefined)
            setAnswer(
              await post<PolicyDecision>('/policies/simulate', {
                source: draft,
                agent_id: agent,
                [kind]: name,
                ...(kind === 'tool' && { arguments: JSON.parse(args || '{}') }),
                untrusted,
                sensitive,
                approved,
              }),
            )
          })
        }}
      >
        <div className="pair">
          <Choice
            label="Agent"
            value={agent}
            onChange={setAgent}
            options={[['', 'Choose one'], ...(agents.data ?? []).map((a) => [a.id, a.spec.name] as const)]}
          />
          <Choice
            label="Uses"
            value={target}
            onChange={setTarget}
            options={[
              ['', 'Choose a tool or a model'],
              ...tools.map((t) => [`tool:${t.public}`, t.public] as const),
              ...models.map((m) => [`model:${m}`, m] as const),
            ]}
          />
        </div>
        {kind === 'tool' && <Text label="Arguments" mono lines={3} value={args} onChange={setArgs} />}
        <div className="row wide-gap">
          <Check label="The session has read content from outside" value={untrusted} onChange={setUntrusted} />
          <Check label="The session has read sensitive data" value={sensitive} onChange={setSensitive} />
          <Check label="A person has approved the call" value={approved} onChange={setApproved} />
        </div>
        <Problem>{error}</Problem>
        <div className="row">
          <Button type="submit" disabled={busy || !agent || !target}>
            Ask the policy
          </Button>
          {answer && (
            <>
              <OutcomeBadge value={answer.outcome} />
              <span>
                {answer.reason}
                {answer.rules?.length > 0 && <small> ({answer.rules.join(', ')})</small>}
              </span>
            </>
          )}
        </div>
      </form>
    </Card>
  )
}
