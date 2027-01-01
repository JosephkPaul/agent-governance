-- Portable schema for SQLite and PostgreSQL. Times are Unix milliseconds with
-- 0 meaning "never". Columns described as JSON hold JSON text.

-- One row. The version is bumped by every change that the gateway must notice;
-- "halted" is the emergency stop for all agents.
CREATE TABLE control (
  id            BIGINT PRIMARY KEY,
  version       BIGINT NOT NULL,
  halted        BOOLEAN NOT NULL,
  halted_by     TEXT NOT NULL,
  halted_reason TEXT NOT NULL,
  halted_at     BIGINT NOT NULL,
  key_check     TEXT NOT NULL
);
INSERT INTO control (id, version, halted, halted_by, halted_reason, halted_at, key_check) VALUES (1, 1, FALSE, '', '', 0, '');

-- People who use the dashboard and the admin API.
CREATE TABLE users (
  id            TEXT PRIMARY KEY,
  email         TEXT NOT NULL UNIQUE,
  name          TEXT NOT NULL,
  role          TEXT NOT NULL,
  password_hash TEXT NOT NULL,
  disabled      BOOLEAN NOT NULL,
  created_at    BIGINT NOT NULL,
  last_login_at BIGINT NOT NULL
);

-- Browser sessions and personal API tokens. Only keyed hashes are stored.
CREATE TABLE user_credentials (
  id           TEXT PRIMARY KEY,
  user_id      TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  kind         TEXT NOT NULL,
  name         TEXT NOT NULL,
  hash         TEXT NOT NULL,
  created_at   BIGINT NOT NULL,
  expires_at   BIGINT NOT NULL,
  last_used_at BIGINT NOT NULL
);
CREATE INDEX user_credentials_user ON user_credentials (user_id);

-- The agent inventory. "spec" is what the gateway enforces; "proposed" is a
-- change that waits for approval while the approved spec stays in force.
CREATE TABLE agents (
  id                 TEXT PRIMARY KEY,
  slug               TEXT NOT NULL UNIQUE,
  origin             TEXT NOT NULL,
  approval           TEXT NOT NULL,
  containment        TEXT NOT NULL,
  containment_reason TEXT NOT NULL,
  spec               TEXT NOT NULL,
  proposed           TEXT NOT NULL,
  requested_by       TEXT NOT NULL,
  revision           BIGINT NOT NULL,
  approved_by        TEXT NOT NULL,
  approved_at        BIGINT NOT NULL,
  review_due         BIGINT NOT NULL,
  tokens_valid_from  BIGINT NOT NULL,
  last_seen_at       BIGINT NOT NULL,
  created_by         TEXT NOT NULL,
  created_at         BIGINT NOT NULL,
  updated_at         BIGINT NOT NULL
);
CREATE TABLE agent_revisions (
  agent_id    TEXT NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
  revision    BIGINT NOT NULL,
  spec        TEXT NOT NULL,
  note        TEXT NOT NULL,
  approved_by TEXT NOT NULL,
  approved_at BIGINT NOT NULL,
  PRIMARY KEY (agent_id, revision)
);
CREATE TABLE agent_keys (
  id           TEXT PRIMARY KEY,
  agent_id     TEXT NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
  label        TEXT NOT NULL,
  hash         TEXT NOT NULL,
  created_by   TEXT NOT NULL,
  created_at   BIGINT NOT NULL,
  expires_at   BIGINT NOT NULL,
  revoked_at   BIGINT NOT NULL,
  last_used_at BIGINT NOT NULL
);
CREATE INDEX agent_keys_agent ON agent_keys (agent_id);

-- Agents seen in telemetry or in a repository scan that nobody registered.
CREATE TABLE discoveries (
  id          TEXT PRIMARY KEY,
  fingerprint TEXT NOT NULL UNIQUE,
  source      TEXT NOT NULL,
  name        TEXT NOT NULL,
  location    TEXT NOT NULL,
  framework   TEXT NOT NULL,
  evidence    TEXT NOT NULL,
  status      TEXT NOT NULL,
  agent_id    TEXT NOT NULL,
  sightings   BIGINT NOT NULL,
  first_seen  BIGINT NOT NULL,
  last_seen   BIGINT NOT NULL
);

-- Governance problems found by the background checks.
CREATE TABLE findings (
  id         TEXT PRIMARY KEY,
  kind       TEXT NOT NULL,
  subject    TEXT NOT NULL,
  agent_id   TEXT NOT NULL,
  severity   TEXT NOT NULL,
  title      TEXT NOT NULL,
  detail     TEXT NOT NULL,
  status     TEXT NOT NULL,
  note       TEXT NOT NULL,
  closed_by  TEXT NOT NULL,
  first_seen BIGINT NOT NULL,
  last_seen  BIGINT NOT NULL,
  UNIQUE (kind, subject)
);
CREATE INDEX findings_status ON findings (status, severity);

-- Model catalogue, the servers that run models, and what each server offers.
CREATE TABLE models (
  id         TEXT PRIMARY KEY,
  lifecycle  TEXT NOT NULL,
  note       TEXT NOT NULL,
  decided_by TEXT NOT NULL,
  card       TEXT NOT NULL,
  added_at   BIGINT NOT NULL,
  updated_at BIGINT NOT NULL
);
CREATE TABLE backends (
  id              TEXT PRIMARY KEY,
  name            TEXT NOT NULL UNIQUE,
  kind            TEXT NOT NULL,
  base_url        TEXT NOT NULL,
  credential      TEXT NOT NULL,
  managed_by      TEXT NOT NULL,
  self_hosted     BOOLEAN NOT NULL,
  enabled         BOOLEAN NOT NULL,
  max_concurrency BIGINT NOT NULL,
  apis            TEXT NOT NULL,
  overrides       TEXT NOT NULL,
  healthy         BOOLEAN NOT NULL,
  status_detail   TEXT NOT NULL,
  checked_at      BIGINT NOT NULL,
  created_at      BIGINT NOT NULL
);
CREATE TABLE deployments (
  id             TEXT PRIMARY KEY,
  backend_id     TEXT NOT NULL REFERENCES backends(id) ON DELETE CASCADE,
  upstream_name  TEXT NOT NULL,
  model_id       TEXT NOT NULL,
  context_window BIGINT NOT NULL,
  no_tools       BOOLEAN NOT NULL,
  no_images      BOOLEAN NOT NULL,
  price          TEXT NOT NULL,
  price_source   TEXT NOT NULL,
  present        BOOLEAN NOT NULL,
  loaded         BOOLEAN NOT NULL,
  created_at     BIGINT NOT NULL,
  updated_at     BIGINT NOT NULL,
  UNIQUE (backend_id, upstream_name)
);

-- Cedar policy versions. Exactly one is active.
CREATE TABLE policy_sets (
  version    BIGINT PRIMARY KEY,
  source     TEXT NOT NULL,
  hash       TEXT NOT NULL,
  note       TEXT NOT NULL,
  active     BOOLEAN NOT NULL,
  created_by TEXT NOT NULL,
  created_at BIGINT NOT NULL
);

-- Decisions that wait for a person. "digest" binds an approval to the exact
-- arguments that were shown to the approver.
CREATE TABLE approvals (
  id           TEXT PRIMARY KEY,
  kind         TEXT NOT NULL,
  agent_id     TEXT NOT NULL,
  session_id   TEXT NOT NULL,
  subject      TEXT NOT NULL,
  digest       TEXT NOT NULL,
  reason       TEXT NOT NULL,
  detail       TEXT NOT NULL,
  status       TEXT NOT NULL,
  requested_at BIGINT NOT NULL,
  expires_at   BIGINT NOT NULL,
  decided_by   TEXT NOT NULL,
  decided_at   BIGINT NOT NULL,
  note         TEXT NOT NULL
);
CREATE INDEX approvals_status ON approvals (status, requested_at);
CREATE INDEX approvals_match ON approvals (agent_id, subject, digest);

-- MCP servers and their pinned tool definitions.
CREATE TABLE mcp_servers (
  id            TEXT PRIMARY KEY,
  name          TEXT NOT NULL UNIQUE,
  transport     TEXT NOT NULL,
  url           TEXT NOT NULL,
  credential    TEXT NOT NULL,
  managed_by    TEXT NOT NULL,
  internal      BOOLEAN NOT NULL,
  enabled       BOOLEAN NOT NULL,
  healthy       BOOLEAN NOT NULL,
  status_detail TEXT NOT NULL,
  checked_at    BIGINT NOT NULL,
  created_at    BIGINT NOT NULL
);
CREATE TABLE mcp_tools (
  id            TEXT PRIMARY KEY,
  server_id     TEXT NOT NULL REFERENCES mcp_servers(id) ON DELETE CASCADE,
  name          TEXT NOT NULL,
  status        TEXT NOT NULL,
  effect        TEXT NOT NULL,
  open_world    BOOLEAN NOT NULL,
  sensitive     BOOLEAN NOT NULL,
  definition    TEXT NOT NULL,
  hash          TEXT NOT NULL,
  proposed      TEXT NOT NULL,
  proposed_hash TEXT NOT NULL,
  warnings      TEXT NOT NULL,
  present       BOOLEAN NOT NULL,
  decided_by    TEXT NOT NULL,
  decided_at    BIGINT NOT NULL,
  first_seen    BIGINT NOT NULL,
  last_seen     BIGINT NOT NULL,
  UNIQUE (server_id, name)
);

-- One row per task an agent works on. "state" says how its history is presented
-- to the model; "capsule" is the encrypted task state for a hand-over to
-- another agent. Neither holds readable conversation content.
CREATE TABLE sessions (
  id            TEXT PRIMARY KEY,
  agent_id      TEXT NOT NULL,
  external_id   TEXT NOT NULL,
  task          TEXT NOT NULL,
  complexity    TEXT NOT NULL,
  model_id      TEXT NOT NULL,
  deployment_id TEXT NOT NULL,
  state         TEXT NOT NULL,
  capsule       TEXT NOT NULL,
  steps         BIGINT NOT NULL,
  errors        BIGINT NOT NULL,
  switches      BIGINT NOT NULL,
  tokens_in     BIGINT NOT NULL,
  tokens_cached BIGINT NOT NULL,
  tokens_out    BIGINT NOT NULL,
  tokens_saved  BIGINT NOT NULL,
  cost_usd      DOUBLE PRECISION NOT NULL,
  saved_usd     DOUBLE PRECISION NOT NULL,
  untrusted     BOOLEAN NOT NULL,
  sensitive     BOOLEAN NOT NULL,
  outcome       DOUBLE PRECISION NOT NULL,
  outcome_tier  TEXT NOT NULL,
  started_at    BIGINT NOT NULL,
  last_at       BIGINT NOT NULL
);
CREATE INDEX sessions_agent ON sessions (agent_id, last_at);
CREATE INDEX sessions_name ON sessions (agent_id, external_id, last_at);
CREATE INDEX sessions_recent ON sessions (last_at);

CREATE TABLE spans (
  trace_id      TEXT NOT NULL,
  span_id       TEXT NOT NULL,
  parent_id     TEXT NOT NULL,
  session_id    TEXT NOT NULL,
  agent_id      TEXT NOT NULL,
  source        TEXT NOT NULL,
  kind          TEXT NOT NULL,
  name          TEXT NOT NULL,
  model_id      TEXT NOT NULL,
  tool          TEXT NOT NULL,
  status        TEXT NOT NULL,
  message       TEXT NOT NULL,
  started_at    BIGINT NOT NULL,
  duration_ms   BIGINT NOT NULL,
  first_ms      BIGINT NOT NULL,
  tokens_in     BIGINT NOT NULL,
  tokens_cached BIGINT NOT NULL,
  tokens_out    BIGINT NOT NULL,
  cost_usd      DOUBLE PRECISION NOT NULL,
  attributes    TEXT NOT NULL,
  PRIMARY KEY (trace_id, span_id)
);
CREATE INDEX spans_session ON spans (session_id, started_at);
CREATE INDEX spans_started ON spans (started_at);

-- Every routing decision with the probability of the chosen arm, so that the
-- logs can be used to evaluate other routing rules later.
CREATE TABLE decisions (
  id            TEXT PRIMARY KEY,
  at            BIGINT NOT NULL,
  session_id    TEXT NOT NULL,
  agent_id      TEXT NOT NULL,
  task          TEXT NOT NULL,
  complexity    TEXT NOT NULL,
  requested     TEXT NOT NULL,
  model_id      TEXT NOT NULL,
  deployment_id TEXT NOT NULL,
  previous      TEXT NOT NULL,
  reason        TEXT NOT NULL,
  propensity    DOUBLE PRECISION NOT NULL,
  candidates    TEXT NOT NULL,
  handoff       TEXT NOT NULL
);
CREATE INDEX decisions_session ON decisions (session_id, at);
CREATE INDEX decisions_at ON decisions (at);

CREATE TABLE outcomes (
  id         TEXT PRIMARY KEY,
  at         BIGINT NOT NULL,
  session_id TEXT NOT NULL,
  agent_id   TEXT NOT NULL,
  task       TEXT NOT NULL,
  complexity TEXT NOT NULL,
  model_id   TEXT NOT NULL,
  tier       TEXT NOT NULL,
  source     TEXT NOT NULL,
  value      DOUBLE PRECISION NOT NULL,
  propensity DOUBLE PRECISION NOT NULL,
  cost_usd   DOUBLE PRECISION NOT NULL,
  steps      BIGINT NOT NULL,
  duration_ms BIGINT NOT NULL,
  taken_over BOOLEAN NOT NULL,
  note       TEXT NOT NULL,
  UNIQUE (session_id, source)
);
CREATE INDEX outcomes_task ON outcomes (task, model_id, at);

-- Discounted evidence per task type and model (see package router).
CREATE TABLE arms (
  task       TEXT NOT NULL,
  model_id   TEXT NOT NULL,
  weight     DOUBLE PRECISION NOT NULL,
  total      DOUBLE PRECISION NOT NULL,
  updated_at BIGINT NOT NULL,
  PRIMARY KEY (task, model_id)
);
CREATE TABLE estimators (
  model_id   TEXT PRIMARY KEY,
  state      TEXT NOT NULL,
  updated_at BIGINT NOT NULL
);

CREATE TABLE usage_daily (
  day           TEXT NOT NULL,
  agent_id      TEXT NOT NULL,
  model_id      TEXT NOT NULL,
  task          TEXT NOT NULL,
  calls         BIGINT NOT NULL,
  errors        BIGINT NOT NULL,
  denied        BIGINT NOT NULL,
  tool_calls    BIGINT NOT NULL,
  tokens_in     BIGINT NOT NULL,
  tokens_cached BIGINT NOT NULL,
  tokens_out    BIGINT NOT NULL,
  tokens_saved  BIGINT NOT NULL,
  cost_usd      DOUBLE PRECISION NOT NULL,
  saved_usd     DOUBLE PRECISION NOT NULL,
  PRIMARY KEY (day, agent_id, model_id, task)
);

-- Spending limits, usage per period, and holds for calls in flight.
CREATE TABLE budgets (
  id           TEXT PRIMARY KEY,
  scope        TEXT NOT NULL,
  scope_id     TEXT NOT NULL,
  period       TEXT NOT NULL,
  limit_usd    DOUBLE PRECISION NOT NULL,
  limit_tokens BIGINT NOT NULL,
  created_by   TEXT NOT NULL,
  created_at   BIGINT NOT NULL,
  UNIQUE (scope, scope_id, period)
);
-- "usage_key" is the budget ID or, for budgets that limit every single session,
-- the budget ID and the session ID.
CREATE TABLE budget_usage (
  budget_id    TEXT NOT NULL REFERENCES budgets(id) ON DELETE CASCADE,
  usage_key    TEXT NOT NULL,
  period_start BIGINT NOT NULL,
  used_usd     DOUBLE PRECISION NOT NULL,
  used_tokens  BIGINT NOT NULL,
  held_usd     DOUBLE PRECISION NOT NULL,
  held_tokens  BIGINT NOT NULL,
  PRIMARY KEY (usage_key, period_start)
);
CREATE TABLE budget_holds (
  id           TEXT NOT NULL,
  budget_id    TEXT NOT NULL REFERENCES budgets(id) ON DELETE CASCADE,
  usage_key    TEXT NOT NULL,
  period_start BIGINT NOT NULL,
  usd          DOUBLE PRECISION NOT NULL,
  tokens       BIGINT NOT NULL,
  expires_at   BIGINT NOT NULL,
  PRIMARY KEY (id, usage_key)
);
CREATE INDEX budget_holds_expiry ON budget_holds (expires_at);

-- Tamper-evident audit log: canonical records, the stored hashes of the Merkle
-- tree over them, and signed checkpoints.
CREATE TABLE audit_events (
  seq        BIGINT PRIMARY KEY,
  at         BIGINT NOT NULL,
  kind       TEXT NOT NULL,
  actor      TEXT NOT NULL,
  agent_id   TEXT NOT NULL,
  session_id TEXT NOT NULL,
  resource   TEXT NOT NULL,
  decision   TEXT NOT NULL,
  record     TEXT NOT NULL
);
CREATE INDEX audit_events_at ON audit_events (at);
CREATE INDEX audit_events_agent ON audit_events (agent_id, seq);
CREATE INDEX audit_events_kind ON audit_events (kind, seq);
CREATE TABLE audit_hashes (
  idx  BIGINT PRIMARY KEY,
  hash TEXT NOT NULL
);
CREATE TABLE audit_head (
  id   BIGINT PRIMARY KEY,
  size BIGINT NOT NULL
);
INSERT INTO audit_head (id, size) VALUES (1, 0);
CREATE TABLE audit_checkpoints (
  size       BIGINT PRIMARY KEY,
  root       TEXT NOT NULL,
  note       TEXT NOT NULL,
  created_at BIGINT NOT NULL
);

-- Background jobs run on one replica at a time.
CREATE TABLE jobs (
  name        TEXT PRIMARY KEY,
  holder      TEXT NOT NULL,
  lease_until BIGINT NOT NULL,
  last_run_at BIGINT NOT NULL,
  last_error  TEXT NOT NULL
);
