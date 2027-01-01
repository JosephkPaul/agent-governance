// The shapes of the admin API. They mirror the Go structs in internal/api.

export type Role = 'viewer' | 'operator' | 'approver' | 'admin'
export type Outcome = 'allow' | 'deny' | 'needs_approval'

export interface User {
  id: string
  email: string
  name: string
  role: Role
  disabled: boolean
  last_login_at?: string
}

export interface Totals {
  calls: number
  errors: number
  denied: number
  tool_calls: number
  tokens_in: number
  tokens_cached: number
  tokens_out: number
  tokens_saved: number
  cost_usd: number
  saved_usd: number
}

export interface Group extends Totals {
  key: string
  name?: string
}

export interface Usage {
  days: number
  total: Totals
  previous: Totals
  daily: Group[]
  agents: Group[]
  models: Group[]
  tasks: Group[]
  savings: { shortened_usd: number; cached_usd: number; routed_usd: number; reference: string; without_usd: number }
}

export type Severity = 'high' | 'medium' | 'low'

export interface Finding {
  id: string
  kind: string
  agent_id: string
  severity: Severity
  title: string
  detail: Record<string, unknown>
  status: 'open' | 'closed' | 'dismissed'
  note: string
  closed_by: string
  first_seen: string
  last_seen: string
}

export interface Discovery {
  id: string
  source: 'telemetry' | 'repository'
  name: string
  location: string
  framework: string
  evidence: Record<string, unknown>
  status: 'open' | 'registered' | 'ignored'
  agent_id: string
  sightings: number
  first_seen: string
  last_seen: string
}

export interface Backend {
  id: string
  name: string
  kind: 'ollama' | 'openai'
  base_url: string
  managed_by: string
  self_hosted: boolean
  enabled: boolean
  max_concurrency: number
  apis: string[]
  healthy: boolean
  status_detail: string
  checked_at?: string
}

export interface Deployment {
  id: string
  backend_id: string
  upstream_name: string
  model_id: string
  context_window: number
  no_tools: boolean
  no_images: boolean
  price: Price
  price_source: 'configured' | 'reference' | 'none'
  loaded: boolean
}

export interface BackendRow extends Backend {
  deployments: Deployment[]
  has_key: boolean
}

export interface Overview {
  control: { halted: boolean; halted_by?: string; halted_reason?: string; halted_at?: string }
  coverage: { known: number; governed: number; unregistered: number; pending: number; needs_work: number; share: number }
  usage: Usage
  findings: Partial<Record<Severity, number>>
  urgent: Finding[]
  approvals: number
  reviews: number
  requests: number
  running: number
  models: Partial<Record<Lifecycle, number>>
  deployed: number
  backends: Backend[]
}

export interface Spec {
  name: string
  purpose: string
  sponsor: string
  owner: string
  team: string
  environment: string
  risk_tier: string
  data_classes: string[]
  models: string[]
  tools: string[]
  default_task: string
  framework: string
  repository: string
}

export type Containment = 'active' | 'quarantined' | 'suspended' | 'retired'

export interface Agent {
  id: string
  slug: string
  origin: string
  approval: 'pending' | 'approved' | 'rejected'
  containment: Containment
  containment_reason: string
  spec: Spec
  proposed: Spec | null
  requested_by: string
  revision: number
  approved_by: string
  approved_at?: string
  review_due?: string
  last_seen_at?: string
  created_by: string
  created_at: string
}

export interface AgentRow extends Agent {
  stopped: string
  running: number
  findings: number
  usage: Totals
}

export interface Key {
  id: string
  label: string
  created_by: string
  created_at: string
  expires_at: string
  revoked_at?: string
  last_used_at?: string
}

export interface Permission {
  name: string
  outcome: Outcome
  reason: string
  effect?: string
}

export interface Session {
  id: string
  agent_id: string
  agent: string
  external_id: string
  task: string
  complexity: string
  model_id: string
  steps: number
  errors: number
  switches: number
  tokens_in: number
  tokens_cached: number
  tokens_out: number
  tokens_saved: number
  cost_usd: number
  saved_usd: number
  untrusted: boolean
  sensitive: boolean
  outcome: number
  outcome_tier: string
  started_at: string
  last_at: string
}

export interface AgentPage extends AgentRow {
  revisions: { revision: number; spec: Spec; note: string; approved_by: string; approved_at: string }[]
  keys: Key[]
  sessions: Session[]
  issues: Finding[]
  models: Permission[]
  tools: Permission[]
  report: Usage
}

export interface Span {
  span_id: string
  parent_id?: string
  source: string
  kind: 'model' | 'tool' | 'agent' | 'step' | 'other'
  name: string
  model_id?: string
  tool?: string
  status: 'ok' | 'error' | 'refused'
  message?: string
  started_at: string
  duration_ms: number
  first_ms?: number
  tokens_in?: number
  tokens_cached?: number
  tokens_out?: number
  cost_usd?: number
  attributes?: Record<string, unknown>
}

export interface Decision {
  id: string
  at: string
  session_id: string
  agent_id: string
  agent?: string
  task: string
  complexity: string
  requested: string
  model_id: string
  previous: string
  reason: string
  propensity: number
  candidates: unknown
  handoff: unknown
}

export interface SessionPage extends Session {
  spans: Span[]
  decisions: Decision[]
  outcomes: {
    id: string
    at: string
    model_id: string
    tier: string
    source: string
    value: number
    taken_over: boolean
    note: string
  }[]
}

export type Lifecycle = 'available' | 'trial' | 'approved' | 'deprecated' | 'blocked'
export type LicenceClass = 'open_source' | 'permissive' | 'restricted' | 'unknown'
export interface Price {
  in: number
  cached: number
  out: number
}

export interface Card {
  id: string
  name: string
  family?: string
  kind: 'chat' | 'embedding'
  license?: string
  released?: string
  context?: number
  max_output?: number
  inputs?: string[]
  tools?: boolean
  reasoning?: boolean
  weights?: string
  price?: Price
  benchmarks?: { name: string; score: number; source?: string }[]
  custom?: boolean
}

export interface Model {
  id: string
  lifecycle: Lifecycle
  note: string
  decided_by: string
  card: Card
  added_at: string
  class: LicenceClass
  lab: string
  skill: Record<string, number>
  servers: string[]
  usage: Totals
}

export interface Cell {
  task: string
  model_id: string
  expected: number
  sessions: number
  success: number
  low: number
  high: number
  adjusted: number
  cost_per_task: number
  cost_per_solved: number
  steps: number
  minutes: number
  signals: number
  enough: boolean
}

export interface Advice {
  task: string
  kind: 'better' | 'cheaper' | 'promising' | 'wait'
  model_id: string
  instead_of?: string
  difference: number
  margin: number
  saving: number
  text: string
}

export interface Routing {
  analysis: { days: number; cells: Cell[]; advice: Advice[] }
  decisions: Decision[]
}

export interface ToolDefinition {
  name: string
  title?: string
  description?: string
  inputSchema: unknown
  outputSchema?: unknown
  annotations?: Record<string, unknown>
}

export interface Tool {
  id: string
  name: string
  public: string
  status: 'new' | 'approved' | 'changed' | 'blocked'
  effect: string
  open_world: boolean
  sensitive: boolean
  definition: ToolDefinition
  hash: string
  proposed?: ToolDefinition
  proposed_hash?: string
  warnings: string[]
  present: boolean
  decided_by: string
  decided_at?: string
}

export interface ToolServer {
  id: string
  name: string
  transport: 'http' | 'stdio'
  url?: string
  managed_by: string
  internal: boolean
  enabled: boolean
  healthy: boolean
  status_detail: string
  checked_at?: string
  tools: Tool[]
  has_token: boolean
}

export interface Approval {
  id: string
  kind: 'tool_call' | 'model_use'
  agent_id: string
  agent: string
  session_id: string
  subject: string
  reason: string
  detail: Record<string, unknown>
  status: 'pending' | 'approved' | 'rejected' | 'used' | 'expired'
  requested_at: string
  expires_at: string
  decided_by: string
  decided_at?: string
  note: string
}

export interface PolicyVersion {
  version: number
  source: string
  hash: string
  note: string
  active: boolean
  created_by: string
  created_at: string
}

export interface PolicyCheck {
  errors: string[]
  changes: { agent: string; kind: string; name: string; before: Outcome; after: Outcome; reason: string }[]
  compared: number
}

export interface PolicyDecision {
  outcome: Outcome
  rules: string[]
  reason: string
}

export interface Budget {
  id: string
  scope: 'organisation' | 'team' | 'agent' | 'session'
  scope_id: string
  period: string
  limit_usd: number
  limit_tokens: number
  name: string
  usage: { used_usd: number; used_tokens: number; held_usd: number; held_tokens: number }
  resets_at?: string
}

export interface AuditEvent {
  seq: number
  at: string
  kind: string
  actor: string
  agent_id: string
  agent: string
  session_id: string
  resource: string
  decision: '' | Outcome | 'ok' | 'error'
  record: Record<string, unknown>
}
