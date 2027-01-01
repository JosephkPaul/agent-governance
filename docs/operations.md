# Operations

How to run the platform for a team: deployment, configuration, backups, monitoring, and what to do when something goes wrong.

## Deployment

The platform is one program with two addresses:

| Address | For | Default |
|---|---|---|
| Gateway | agents: `/v1/*`, `/mcp`, `/oauth/token` | `localhost:8080` |
| Admin | people and pipelines: the dashboard, `/api/v1/*`, `/metrics` | `localhost:8081` |

Keep them apart in your network. Agents need the first address only.

### One machine

[compose.yaml](../compose.yaml), or the program as a service. SQLite is enough for one copy of the platform: it records far more requests than the models of one machine can answer (see [Size and speed](#size-and-speed)).

### Several copies, HTTPS, PostgreSQL

[deploy/production](../deploy/production) starts two copies behind [Caddy](https://caddyserver.com), which gets certificates by itself, and PostgreSQL.

```sh
cd deploy/production
cp .env.example .env     # two domain names, a database password, and the master key
docker compose up -d
docker compose logs agentgov
```

What makes this setup work:

- All copies share the database and the master key. They hold nothing else that must survive.
- A stopping copy finishes the answers it is writing (up to 25 seconds) and reports "not ready" meanwhile. In our test, 1,238 requests went through without one failure while a copy was stopped and started again.
- Changes such as the emergency stop or new rules reach the other copies through PostgreSQL's `LISTEN`/`NOTIFY`, with a check every second as a fallback. A connection pool in *transaction* mode, such as PgBouncer, does not support `LISTEN`; the platform then relies on the check every second.
- `admin.trusted_proxies` names the networks of the proxy, so that the limits for sign-in attempts and the audit log see the client's address.
- Limits for requests per minute are counted by every copy for itself. With two copies, an agent can reach twice the number.

The same parts work on Kubernetes: a Deployment, a Secret for the master key and the database address, `/healthz` as the liveness probe, `/readyz` as the readiness probe, and a grace period of at least 30 seconds.

### Without a proxy

Both addresses can speak HTTPS themselves:

```yaml
gateway:
  listen: :8443
  public_url: https://gateway.example.com:8443
  tls: {cert_file: /etc/agentgov/tls.crt, key_file: /etc/agentgov/tls.key}
```

A renewed certificate needs a restart.

### Size and speed

Measured with a model server that answers at once, so that only the work of the platform counts. The platform, its database, the model server, and the program that sent the requests shared four virtual processor cores with 2.1 GHz.

| | SQLite | PostgreSQL |
|---|---|---|
| Time that the platform adds to a request | 2.4 ms | 2.9 ms |
| The same with 8 requests at once | 9 ms | 9 ms |
| Most requests per second | 730 | 850 |
| Storage per request | 2.5 KB | 3.5 KB |
| Memory of the platform | 85 MB | 85 MB |

Most of this time goes into recording: a request is complete for the agent only when its audit event is stored. The audit log is one chain, so more copies make an installation more available, not faster. With 600 requests at once, all of them were answered, only later.

## Configuration

`agentgov init` writes a file with every setting, its default, and a comment ([the same file](../internal/config/example.yaml) in this repository). A misspelt setting stops the start, so that a security setting is never ignored by accident.

Servers for models and tools can be set in the file or in the dashboard. Those from the file cannot be changed in the dashboard. A tool server that starts a command can only be set in the file.

These variables override the file, which is practical for containers:

| Variable | Setting |
|---|---|
| `AGENTGOV_CONFIG` | path of the configuration file |
| `AGENTGOV_DATABASE` | `sqlite:<file>` or `postgres://…` |
| `AGENTGOV_MASTER_KEY` | the master key itself: 32 bytes in Base64 (`openssl rand -base64 32`) |
| `AGENTGOV_KEY_FILE` | file with the master key, created on the first start |
| `AGENTGOV_GATEWAY_LISTEN`, `AGENTGOV_GATEWAY_URL` | address of the gateway, and how agents reach it |
| `AGENTGOV_ADMIN_LISTEN`, `AGENTGOV_ADMIN_URL` | the same for the dashboard |
| `AGENTGOV_LOG_LEVEL` | `debug`, `info`, `warn`, or `error` |

Keys of model and tool servers are named in the file (`api_key_env`, `token_env`) and read from these variables.

> [!NOTE]
> The addresses matter. Browsers get a cookie that only works on the dashboard's `public_url`, and MCP clients learn from the gateway's `public_url` where to sign in. Without these settings, the platform uses `localhost` or the address in `listen`.

## Backup

Two things belong together:

1. **The database.** With SQLite, stop the platform and copy the file, or use `sqlite3 data/agentgov.db ".backup copy.db"` while it runs. With PostgreSQL, use `pg_dump` or your usual backup.
2. **The master key** (`data/master.key` or `AGENTGOV_MASTER_KEY`). It decrypts stored credentials and signs the audit log. Keep it in another place than the database. Without it, the platform refuses to start with this database.

To restore, put both back and start the platform. Run `agentgov audit verify` afterwards.

## Updates

Stop, replace the program or the image, start. The database is adapted at the start. Make a backup first, because an older version cannot open a newer database. With several copies, replace one after the other.

The list of open models is refreshed every six hours from models.dev. `catalog.interval: 0s` switches that off, for networks without internet access.

## Monitoring

**Health.** `/healthz` says that the program runs. `/readyz` says that it can do its work: the database answers, and it is not stopping.

**Metrics.** `GET /metrics` on the dashboard's address, in the Prometheus format, with an API token from *Settings*:

```yaml
scrape_configs:
  - job_name: agentgov
    authorization: {credentials_file: /etc/prometheus/agentgov-token}
    static_configs: [{targets: ["agents.example.com"]}]
    scheme: https
```

| Metric | Meaning |
|---|---|
| `agentgov_model_calls_total{agent,model,status}` | model calls |
| `agentgov_model_call_seconds{model}` | how long they take |
| `agentgov_first_token_seconds{model}` | time until an answer starts |
| `agentgov_tokens_total{model,kind}` | tokens: `input`, `cached`, `output`, `saved` |
| `agentgov_cost_usd_total{agent,model}` | cost |
| `agentgov_model_switches_total{reason}` | sessions that changed their model |
| `agentgov_tool_calls_total{agent,tool,status}` | tool calls |
| `agentgov_refusals_total{code}` | refused requests |
| `agentgov_halted` | 1 while all agents are stopped |

Worth an alert: `agentgov_halted == 1`, a rising `agentgov_refusals_total{code="model_unavailable"}`, and any copy that is not ready.

**Traces.** The platform writes a span for every model and tool call, following the OpenTelemetry conventions for generative AI. `gateway.otlp_export` sends them to your collector as well. In the other direction, agents can send their own spans to `/v1/traces`, and the platform shows them in the same session.

**Logs** are lines of JSON on the standard error output. They contain no prompts and no keys.

## Stored data

| Data | Kept for | Setting |
|---|---|---|
| Audit log | 190 days | `retention.audit_days` (0 keeps everything) |
| Sessions with their spans and routing decisions | 30 days | `retention.trace_days` |
| Prompts and answers | not stored | `guard.capture_content` |
| State of tasks | not stored | `guard.store_task_state` (encrypted) |
| Usage per day, outcomes, registrations | until you delete the database | |

When old audit events are removed, the signed roots of the log stay, so the rest can still be verified.

## Emergencies

| Situation | What to do |
|---|---|
| An agent misbehaves | *Agents* → the agent → *Quarantine* (no tools) or *Suspend* (nothing). |
| Several agents misbehave, or you do not know which | *Stop all agents*, in the menu of every page. |
| A key leaked | Revoke it on the page of the agent. Tokens that were made from it stop working at once. |
| Nobody can sign in | `agentgov user reset -email you@example.com` on the server prints a new password. |
| A tool server was compromised | Disable it on the page *Tools*, and look at its calls under *Audit log*. |

Over the API, for scripts:

```sh
curl -X POST https://agents.example.com/api/v1/halt -H "Authorization: Bearer $AGENTGOV_TOKEN" \
  -H "Content-Type: application/json" -d '{"halted": true, "reason": "Incident 42"}'
```

## Troubleshooting

| Message or symptom | Cause |
|---|---|
| `invalid_api_key` | The key is wrong, revoked, or expired. |
| `agent_blocked` | The agent is not approved, or it was stopped. The message says which. |
| `platform_unavailable` | The platform cannot read or write its database, so it has stopped all agents. The log says why. They go on by themselves when the database works again. |
| `policy_denied` | A rule or the registration forbids it. The message names the rule, and *Audit log* has the details. |
| `approval_required` | A person has to decide on the page *Approvals*. Then repeat the request. |
| `model_unavailable` | No server that may answer is reachable. Look at *Models*. |
| `context_length_exceeded` | Even the shortened conversation does not fit any allowed model. Mostly the latest message alone is too long. |
| `budget_exceeded` | A limit on the page *Budgets* is reached. The official libraries do not retry this error. |
| `loop_detected`, `step_limit_reached` | The agent repeats itself, or took more steps than `limits` allows. |
| Agents forget the beginning of a task | The model server cuts long prompts without an error. Connect Ollama as the kind `ollama`, so that the platform knows the window, and see the note about `OLLAMA_CONTEXT_LENGTH` in [Getting started](getting-started.md#2-install). |
| Tools do not appear | They have not been reviewed, the registration does not include them, or a rule forbids them. |
| The first answer takes very long | The model server has to load the model first. |
