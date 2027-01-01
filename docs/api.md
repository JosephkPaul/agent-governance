# API

There are two addresses. **Agents** use the gateway (port 8080). **People** and their scripts use the admin API (port 8081), which also serves the dashboard. The dashboard has no private endpoints, so everything it does can be scripted.

- [For agents](#for-agents): model requests, tools, results, traces, tokens
- [For people](#for-people): agents, models, tools, rules, budgets, reports, audit log

## For agents

Every request carries the agent's key as `Authorization: Bearer agk_…` or `X-Api-Key: agk_…`.

### Models

| Endpoint | Format |
|---|---|
| `POST /v1/chat/completions` | OpenAI Chat Completions, also streamed |
| `POST /v1/responses` | OpenAI Responses, also streamed |
| `POST /v1/messages`, `POST /v1/messages/count_tokens` | Anthropic Messages, also streamed |
| `POST /v1/embeddings` | OpenAI Embeddings |
| `GET /v1/models` | the models that this agent may use, and the names below |

**The field `model`** takes one of these:

| Value | Meaning |
|---|---|
| `auto` | the best value for the task, the same as `auto:balanced` |
| `auto:cost` | the cheapest model that is good enough |
| `auto:quality` | the best model, with price as a minor point |
| `auto:code_review`, `auto:documents`, … | the best value for this [kind of task](routing.md#how-a-model-is-chosen) |
| `alibaba/qwen3.6-27b` or `qwen3.6-27b` | exactly this model |

**Request headers** are optional:

| Header | Meaning |
|---|---|
| `X-AgentGov-Session` | your own name for the session, or the ID that the gateway sent with an answer. Without it, the gateway recognises a conversation by its beginning. |
| `X-AgentGov-Task` | the kind of task |
| `traceparent` | continues a trace of your own |

**Response headers:**

| Header | Meaning |
|---|---|
| `X-Agentgov-Session` | ID of the session, for results and for the dashboard |
| `X-Agentgov-Model` | the model that answered |
| `X-Agentgov-Task` | the kind of task |
| `X-Agentgov-Decision` | why this model answers, if that was decided for this request |
| `X-Agentgov-Cache` | `hit` if the answer came from memory |

### Tools

`POST /mcp` is an MCP server with all tools that the agent may use. The name of a tool is the name of its server, two underscores, and its own name: `helpdesk__search_tickets`. `POST /mcp/search` offers the same tools through only two, `find_tools` and `call_tool`, which saves tokens when there are many.

Both speak the revisions 2026-07-28, 2025-11-25, 2025-06-18, and 2025-03-26 of the Model Context Protocol, without sessions on the server. The header `X-AgentGov-Session` joins tool calls to a session. Without it, the gateway finds the model answer that asked for the call.

A refused call is a normal result with `isError: true` and a sentence that the model can understand.

### Results and task state

`POST /v1/outcomes` says how a task went, so that [the router can learn](routing.md#report-outcomes):

```json
{"session": "ses_…", "tier": "verified", "source": "ci", "passed": true, "note": "412 tests"}
```

`session` takes the ID or your own name. Instead of `passed`, `value` takes a number from 0 to 1. `tier` is `verified` unless you say otherwise. A second report from the same `source` replaces the first.

`GET /v1/sessions/{id}/state` returns the task state of a session, so that another agent of the same team can continue. It needs `guard.store_task_state: true`.

### Traces

`POST /v1/traces` takes OpenTelemetry spans (OTLP over HTTP, Protobuf or JSON) with an agent's key, or with an API token of an operator for a collector that sends for many agents. Spans of services that are not registered show up as unregistered agents.

### Short-lived tokens

`POST /oauth/token` exchanges the key for a token that lasts 15 minutes (OAuth 2.0 client credentials). The agent then sends the token instead of its key.

```sh
curl https://agents.example.org/oauth/token \
  -d grant_type=client_credentials -d client_secret="$AGENTGOV_KEY" -d on_behalf_of=ana@example.org
```

`on_behalf_of` is optional and appears in the audit log. It is what the agent says, not a proof. The endpoint is described at `/.well-known/oauth-authorization-server`.

### Errors

Errors have the format of the API that was called. In the OpenAI format:

```json
{"error": {"message": "The request was not sent: the team support budget of $120.00 per month is used up.", "type": "rate_limit_error", "param": null, "code": "budget_exceeded"}}
```

| Code | Status | What to do |
|---|---|---|
| `invalid_api_key` | 401 | Check the key. It may have expired. |
| `agent_blocked` | 403 | The agent is not approved, or somebody stopped it. The message says why. |
| `policy_denied` | 403 | A rule or the registration forbids it. Repeating does not help. |
| `approval_required` | 403 | A person has been asked. Repeat the request later. |
| `model_not_found` | 404 | No server offers this model. |
| `context_length_exceeded` | 400 | The conversation fits into no allowed model, even when it is shortened. Mostly the latest message alone is too long. |
| `invalid_request`, `request_too_large` | 400, 413 | Correct the request. |
| `loop_detected`, `step_limit_reached` | 403 | The agent repeats itself, or its session is too long. A person should look at it. |
| `budget_exceeded` | 429 | Wait for the next period, or ask for a higher limit. The answer carries `X-Should-Retry: false`, so the official libraries do not repeat it. |
| `rate_limit_exceeded` | 429 | Wait as long as `Retry-After` says. |
| `model_unavailable` | 503 | No model server answers. |
| `platform_unavailable` | 503 | The platform cannot reach its database. Repeat the request in a few seconds. |
| `answer_interrupted` | 502, or in the stream | The answer broke off. |
| `internal_error` | 500 | The log of the platform has the details. |

## For people

Make a token on the page *Settings*, and send it as `Authorization: Bearer agu_…`. A token has the role of the person who made it.

```sh
curl https://agents-admin.example.org/api/v1/agents -H "Authorization: Bearer $AGENTGOV_TOKEN"
```

- Paths below start with `/api/v1`. Requests and answers are JSON.
- A member that the API does not know is refused, so that a spelling mistake cannot pass for a setting.
- Changes are in force when the answer arrives.
- Changes without a result answer with 204. Errors look like `{"error": {"message": "…"}}`.
- Every change is recorded in the audit log under the name of the person.

The last column names the role that is needed at least.

### Agents

| Endpoint | Purpose | Role |
|---|---|---|
| `GET /agents` | all agents with their state, findings, and usage of 30 days | viewer |
| `GET /agents/{id}` | one agent with revisions, keys, permissions, and sessions. The short name works as well. | viewer |
| `POST /agents` | register an agent | operator |
| `POST /agents/similar` | registered agents that do nearly the same. Takes a registration. | viewer |
| `PUT /agents/{id}` | propose a changed registration | operator |
| `POST /agents/{id}/approve`, `/reject` | `{"note"}` decide about a registration or a change | approver |
| `POST /agents/{id}/confirm` | `{"note"}` confirm in the regular review that the agent is still needed | approver |
| `POST /agents/{id}/contain` | `{"state", "reason"}` with `active`, `quarantined`, `suspended`, or `retired` | operator, administrator to lift a stop |
| `POST /agents/{id}/keys` | `{"label"}` make a key. `secret` is shown only in this answer. | operator |
| `DELETE /agents/{id}/keys/{key}` | revoke a key | operator |
| `POST /halt` | `{"halted", "reason"}` stop all agents, or let them run again | operator, administrator to lift it |

A registration:

```json
{
  "name": "Invoice reader",
  "purpose": "Reads incoming invoices and posts them to the ledger.",
  "sponsor": "mira@example.org",
  "owner": "tom@example.org",
  "team": "finance",
  "environment": "production",
  "risk_tier": "high",
  "data_classes": ["confidential"],
  "models": [],
  "tools": ["ledger__*"],
  "default_task": "documents"
}
```

`environment` is `development`, `staging`, or `production`. `risk_tier` is `low`, `medium`, or `high`. `data_classes` takes `public`, `internal`, `confidential`, and `restricted`. `models` and `tools` are patterns with `*`: no models means every approved one, and no tools means none.

### Findings

| Endpoint | Purpose | Role |
|---|---|---|
| `GET /findings?status=` | `open` (default), `dismissed`, or `closed` | viewer |
| `POST /findings/check` | look for findings now | operator |
| `POST /findings/{id}/dismiss`, `/reopen` | `{"reason"}` accept a risk, or take that back | approver |
| `GET /discoveries?status=` | agents that nobody registered | viewer |
| `POST /discoveries` | `{"sightings": […]}` report agents, as `agentgov scan` does | operator |
| `POST /discoveries/{id}/resolve` | `{"status", "agent_id"}` with `registered`, `ignored`, or `open` | operator |

### Models

| Endpoint | Purpose | Role |
|---|---|---|
| `GET /models` | the catalogue with licences, expected quality, servers, and usage, and possible upgrades | viewer |
| `POST /models/decide` | `{"id", "state", "note"}` with `approved`, `trial`, `deprecated`, `blocked`, or `available` | approver |
| `POST /models/custom` | add a model of your own, with at least `id` (publisher/name), `kind` (`chat` or `embedding`), `license`, and `context` | administrator |
| `POST /models/sync` | refresh the catalogue now | operator |
| `GET /backends` | model servers and what they offer | viewer |
| `POST /backends`, `PUT /backends/{id}` | `{"name", "kind", "base_url", "api_key", "self_hosted", "enabled", "max_concurrency", "apis"}` | administrator |
| `DELETE /backends/{id}` | remove a server | administrator |
| `POST /backends/refresh` | ask all servers for their models now | operator |

`kind` is `openai` or `ollama`. Without `api_key`, the stored key stays. Servers from the configuration file cannot be changed here.

### Tools

| Endpoint | Purpose | Role |
|---|---|---|
| `GET /servers` | tool servers with their tools | viewer |
| `POST /servers`, `PUT /servers/{id}` | `{"name", "url", "token", "internal", "enabled"}`; the address may contain `{token}` | administrator |
| `DELETE /servers/{id}` | remove a server | administrator |
| `POST /servers/refresh` | ask all servers for their tools now | operator |
| `POST /tools/{id}/decide` | `{"status", "effect", "open_world", "sensitive", "hash"}` review a tool | approver |

`status` is `approved` or `blocked`, and `effect` is `read`, `write`, or `destructive`. `hash` is the definition that the reviewer has seen. If it changed in the meantime, the review is refused.

### Approvals, rules, and budgets

| Endpoint | Purpose | Role |
|---|---|---|
| `GET /approvals?status=&limit=` | requests for approval, `pending` ones or all | viewer |
| `GET /approvals/{id}` | one request with the exact arguments | viewer |
| `POST /approvals/{id}` | `{"approve", "note"}` | approver |
| `GET /policies` | all versions of the rules, the schema, and the default | viewer |
| `POST /policies/check` | `{"source"}` mistakes in a draft, and which permissions it would change | viewer |
| `POST /policies/simulate` | what would happen if an agent used a model or a tool | viewer |
| `POST /policies` | `{"source", "note"}` put new rules into force | administrator |
| `GET /budgets` | limits and what is used | viewer |
| `POST /budgets` | `{"scope", "scope_id", "period", "limit_usd", "limit_tokens"}` | administrator |
| `DELETE /budgets/{id}` | remove a limit | administrator |

A simulation takes `agent_id`, then `model` or `tool` with `arguments`, and the state of the session: `untrusted`, `sensitive`, `approved`. With `source`, it uses a draft instead of the rules in force.

The `scope` of a budget is `organisation`, `team`, `agent`, or `session`, and `scope_id` names the team or agent. `period` is `day`, `month`, or `total`, and is left out for sessions.

### Reports

| Endpoint | Purpose | Role |
|---|---|---|
| `GET /overview?days=` | the numbers of the first page | viewer |
| `GET /usage?days=&agent=` | calls, tokens, cost, and savings per day, agent, team, model, and task | viewer |
| `GET /routing?days=` | comparison of the models per task with advice, and the latest decisions | viewer |
| `GET /sessions?agent=&task=&model=&before=&limit=` | sessions, newest first. A part of the ID of a model is enough. `before` takes the `last_at` of the last row. | viewer |
| `GET /sessions/{id}` | all calls, decisions, and results of a session | viewer |
| `POST /sessions/{id}/outcome` | `{"value", "note"}` rate a session, from 0 to 1 | operator |
| `GET /metrics` | counters for Prometheus, without `/api/v1` | viewer |

### Audit log

| Endpoint | Purpose | Role |
|---|---|---|
| `GET /audit?kind=&agent=&session=&decision=&since=&before=&limit=` | events, newest first. `kind=tool.` finds all kinds that start with it, and `before` takes the `seq` of the last row. | viewer |
| `POST /audit/verify` | check the whole log | viewer |
| `GET /audit/export?since=` | all events as one JSON object per line | viewer |

### People and settings

| Endpoint | Purpose | Role |
|---|---|---|
| `GET /me` | who you are | viewer |
| `POST /me/password` | `{"current", "new"}` | viewer |
| `GET /me/tokens`, `POST /me/tokens`, `DELETE /me/tokens/{id}` | your API tokens. A new one takes `{"name", "days"}` with up to 366 days. | viewer |
| `GET /people`, `POST /people`, `PUT /people/{id}` | `{"email", "name", "password", "role"}`, or `{"role", "disabled"}` for a change | administrator |
| `POST /people/{id}/password` | `{"password"}` set a new password | administrator |
| `GET /settings` | the configuration, without secrets | viewer |
| `GET /status`, `POST /setup`, `POST /login`, `POST /logout` | used by the sign-in page | none |

## Example

Register an agent, approve it, and make a key. Approval needs a token of somebody with the role *approver*.

```sh
api() { curl -fsS "$AGENTGOV_SERVER/api/v1$1" -H "Authorization: Bearer $AGENTGOV_TOKEN" "${@:2}"; }

api /agents -d '{"name": "Ticket sorter", "purpose": "Sorts new tickets by topic and urgency.",
  "sponsor": "ana@example.org", "owner": "ben@example.org", "team": "support", "environment": "staging",
  "risk_tier": "low", "data_classes": ["internal"], "models": [], "tools": ["helpdesk__*"]}'
api /agents/ticket-sorter/approve -d '{"note": "Reviewed with the support team"}'
api /agents/ticket-sorter/keys -d '{"label": "staging"}'
```
