import type { Agent, Approval, LicenceClass, Lifecycle, Outcome, Severity, Tool } from './lib/types'
import { Badge, type Tone } from './ui'

type Label = [tone: Tone, text: string, title?: string]

// StateBadge shows a state with the color, the shape, and the words for it.
function StateBadge<K extends string>({ labels, value }: { labels: Record<K, Label>; value: K }) {
  const [tone, text, title] = labels[value] ?? ['neutral', value]
  return (
    <Badge tone={tone} title={title}>
      {text}
    </Badge>
  )
}

const severities: Record<Severity, Label> = { high: ['critical', 'High'], medium: ['warning', 'Medium'], low: ['info', 'Low'] }
export const SeverityBadge = ({ value }: { value: Severity }) => <StateBadge labels={severities} value={value} />

// The audit log also says how a tool call ended.
type Ending = Outcome | 'ok' | 'error'

const outcomes: Record<Ending, Label> = {
  allow: ['good', 'Allowed'],
  ok: ['good', 'Done'],
  error: ['critical', 'Failed'],
  deny: ['critical', 'Refused'],
  needs_approval: ['warning', 'Needs approval'],
}
export const OutcomeBadge = ({ value }: { value: Ending }) => <StateBadge labels={outcomes} value={value} />

const lifecycles: Record<Lifecycle, Label> = {
  approved: ['good', 'Approved'],
  trial: ['info', 'Trial', 'Receives a small share of the requests until enough is known about it'],
  available: ['neutral', 'Not decided'],
  deprecated: ['warning', 'Being replaced', 'Running sessions may finish with it, new ones do not start with it'],
  blocked: ['critical', 'Blocked'],
}
export const LifecycleBadge = ({ value }: { value: Lifecycle }) => <StateBadge labels={lifecycles} value={value} />

const licences: Record<LicenceClass, Label> = {
  open_source: ['good', 'Open source', 'A licence approved by the Open Source Initiative'],
  permissive: ['info', 'Permissive', 'Free to use, change, and share, but not approved by the Open Source Initiative'],
  restricted: ['critical', 'Restricted', 'The licence limits who may use the model or for what'],
  unknown: ['warning', 'Unknown licence'],
}
export const LicenceBadge = ({ value }: { value: LicenceClass }) => <StateBadge labels={licences} value={value} />

const approvals: Record<Approval['status'], Label> = {
  pending: ['warning', 'Waiting'],
  approved: ['good', 'Approved'],
  used: ['good', 'Approved and done'],
  rejected: ['critical', 'Rejected'],
  expired: ['neutral', 'Expired'],
}
export const ApprovalBadge = ({ value }: { value: Approval['status'] }) => <StateBadge labels={approvals} value={value} />

const toolStates: Record<Tool['status'], Label> = {
  approved: ['good', 'Approved'],
  new: ['info', 'Not reviewed'],
  changed: ['critical', 'Changed since its review'],
  blocked: ['neutral', 'Blocked'],
}
export const ToolBadge = ({ value }: { value: Tool['status'] }) => <StateBadge labels={toolStates} value={value} />

const effects: Record<string, Label> = {
  read: ['neutral', 'Reads'],
  write: ['info', 'Changes data'],
  destructive: ['serious', 'Can destroy data'],
}
export const EffectBadge = ({ value }: { value: string }) => <StateBadge labels={effects} value={value} />

export const HealthBadge = ({ healthy, enabled = true, detail }: { healthy: boolean; enabled?: boolean; detail: string }) => (
  <Badge tone={!enabled ? 'neutral' : healthy ? 'good' : 'critical'} title={detail}>
    {!enabled ? 'Switched off' : healthy ? 'Answers' : 'Does not answer'}
  </Badge>
)

const agentStates: Record<string, Label> = {
  pending: ['info', 'Waits for approval'],
  rejected: ['neutral', 'Rejected'],
  active: ['good', 'Active'],
  quarantined: ['serious', 'Quarantined', 'May finish thinking, but cannot use tools'],
  suspended: ['critical', 'Suspended', 'Cannot use models or tools'],
  retired: ['neutral', 'Retired'],
}

export const stateOf = (a: Agent) => (a.approval === 'approved' ? a.containment : a.approval)
export const AgentBadge = ({ agent }: { agent: Agent }) => <StateBadge labels={agentStates} value={stateOf(agent)} />

const risks: Record<string, Label> = { high: ['serious', 'High risk'], medium: ['warning', 'Medium risk'], low: ['neutral', 'Low risk'] }
export const RiskBadge = ({ value }: { value: string }) => <StateBadge labels={risks} value={value} />

// Why the router chose a model.
export const reasons: Record<string, string> = {
  best_value: 'Best value for the task',
  cheapest_good_enough: 'Cheapest that is good enough',
  exploration: 'Tried to learn more about it',
  trial: 'On trial',
  requested: 'The agent asked for it',
  failover: 'The other server failed',
  escalation: 'The work was stuck',
  return: 'The stronger model answers again',
  context_overflow: 'The conversation became too long',
  idle_session: 'Chosen again after a long pause',
  budget_pressure: 'The budget is nearly used',
  rollback: 'The new model had problems',
  only_choice: 'The only one allowed',
}

// Where a result comes from, the most reliable first.
export const tiers: Record<string, string> = {
  verified: 'Checked by a test',
  delayed: 'What became of the work',
  human: 'Rated by a person',
  judge: 'Rated by another model',
  behaviour: 'Read from the trace',
}
