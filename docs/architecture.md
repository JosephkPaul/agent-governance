# Architecture

For people who want to change the platform, or to know how it works before they trust it.

## Overview

```mermaid
flowchart TB
  subgraph agents [Agents]
    A1[Coding tool]
    A2[Service built with a framework]
    A3[Any MCP client]
  end
  subgraph platform [agentgov: one program]
    direction TB
    MG[Model gateway<br>/v1/*]
    TG[Tool gateway<br>/mcp]
    SN[(Snapshot<br>in memory)]
    API[Admin API and dashboard<br>/api/v1]
    JOBS[Background jobs]
  end
  DB[(SQLite or<br>PostgreSQL)]
  MS[Model servers<br>Ollama, vLLM, SGLang, llama.cpp]
  TS[MCP servers]
  P([People])

  A1 & A2 --> MG
  A2 & A3 --> TG
  MG & TG --- SN
  MG --> MS
  TG --> TS
  P --> API
  API & JOBS --> DB
  MG & TG -- "sessions, spans, audit" --> DB
  DB -. "announces changes" .-> SN
```

The platform is one Go program without a runtime, a message broker, or a cache server beside it. The dashboard is built into it. SQLite is enough for one copy. Several copies share a PostgreSQL database.

Three decisions shape everything else:

**Enforcement needs no database read.** Agents, keys, rules, models, tools, and limits are held in memory as one immutable snapshot (`internal/control`). A request is checked against exactly one snapshot, so it never sees half of a change. Every change raises a version number in the same transaction. PostgreSQL then announces it, and every copy loads a new snapshot. A check every second covers SQLite and lost announcements.

**Without a working database nothing goes on for long.** A copy that cannot read its rules could miss an emergency stop, and one that cannot write could not show later what its agents did. After ten seconds of either, it ends all running requests and refuses new ones with `platform_unavailable`, until the database works again. Tool calls do not get even these ten seconds: each one has to be on record before it is made.

**The gateway decides, the agent does not.** Controls run in another process than the agent, use fixed rules, and need nothing from the agent but its key. Anything that agents report about themselves is extra information, never the control.

## What happens to a model request

1. **Admission** (`access`): the key, the state of the agent, the emergency stop, requests per minute, and requests at the same time. The request gets a context that ends when the agent is stopped.
2. **Session** (`session`): the request is joined to its task. The client can name the session, and otherwise the gateway recognises a conversation by how it begins or by the answer it continues.
3. **Inspection** (`guard`): secrets are replaced by placeholders, and tool results are searched for signs of injected instructions.
4. **Plan** (`gateway/route.go`, `router`, `continuity`): which deployments may answer according to lifecycle, registration, and policy. A running session stays with its model unless there is a reason to move. If the conversation has to be shortened, a check makes sure that nothing important is lost.
5. **Optimisation** (`optimize`): white space, repeated log lines, and tool order.
6. **Reservation** (`budget`): the expected cost is reserved, so that many requests at once cannot overrun a limit.
7. **Forwarding** (`backend`): with a limit per server and a circuit breaker. If a server fails before it has answered, the next one is asked.
8. **Answer**: placeholders are replaced by the original values while the answer streams.
9. **Record** (`gateway/record.go`): session, span, decision, usage, budget, and audit event, in one transaction.

## What happens to a tool call

`mcpgw` checks admission, finds the tool in the snapshot (reviewed, present, granted), validates the arguments against the reviewed schema, and asks the policy. The answer is *allow*, *deny*, or *ask a person*. For the last one, a request for approval is stored with the exact arguments, and the call waits for up to 25 seconds before it tells the agent to come back later. When the approval arrives, the rules and the definition of the tool are checked again.

The audit event is stored durably *before* the call is forwarded. If that fails, the call does not happen. A second event records how it ended.

## Packages

| Area | Packages |
|---|---|
| Start and assembly | `cmd/agentgov`, `app`, `config`, `demo` |
| Requests from agents | `gateway` (models), `mcpgw` (tools), `access`, `llm` (wire formats) |
| Decisions | `control` (snapshot), `policy` (Cedar), `approval`, `budget`, `guard` |
| Model choice | `catalog`, `backend`, `router`, `learn`, `continuity`, `optimize`, `tokens` |
| Agents and tools | `registry`, `sprawl`, `tools` |
| Records | `session`, `trace`, `audit`, `report`, `metrics` |
| People | `api`, `identity`, `web` (dashboard) |
| Foundations | `store`, `secrets`, `netguard`, `ids`, `match`, `stats` |

Packages in *Requests from agents* and `api` use the others, never the other way round. Every package starts with a comment that says what it is for and why it works the way it does.

## Data

Tables are created by the files in [internal/store/migrations](../internal/store/migrations). SQL lives next to the code that needs it, in a subset that SQLite and PostgreSQL both understand, and tests run against both.

- **Governance**: `agents`, `agent_revisions`, `agent_keys`, `policy_sets`, `approvals`, `mcp_servers`, `mcp_tools`, `models`, `backends`, `deployments`, `budgets`, `users`.
- **Observation**: `sessions`, `spans`, `decisions`, `outcomes`, `usage_daily`, `discoveries`, `findings`.
- **Evidence**: `audit_events`, `audit_hashes`, `audit_checkpoints`.
- **Coordination**: `control` (version and emergency stop), `jobs` (which copy runs a job), `arms` and `estimators` (what was learned).

Sessions, not requests, are the unit for routing and reports, because a task takes many requests, and the choice of a model only makes sense for the whole of it.

### The audit log

Each event is stored as canonical JSON that contains the hash of the event before it. The hashes are also the leaves of a Merkle tree. Every five minutes, one copy signs the root of the tree in the [note format](https://pkg.go.dev/golang.org/x/mod/sumdb/note) that Go's checksum database uses. Events that arrive together share one transaction, so a durable write costs little even under load.

## Background jobs

| Job | Interval |
|---|---|
| Check model servers, and which models they offer | 30 seconds |
| Check tool servers, and whether a tool has changed | 1 minute |
| Judge sessions by how they went | 1 minute |
| Release forgotten budget reservations, close expired requests for approval | 1 minute |
| Look for sprawl: idle, ownerless, overlapping agents and others | 5 minutes |
| Sign the audit log | 5 minutes |
| Suspend agents that nobody has used for 90 days | 1 hour |
| Refresh the catalogue of open models | 6 hours |
| Remove data that is older than its retention time | daily |

With several copies, a lease in the database makes sure that only one of them does each job.

## Dashboard

React and TypeScript, built by Vite, without a component library or a state library. It uses only the public [admin API](api.md), so everything it can do is available to scripts. The content security policy allows nothing from other servers.

## Dependencies

The list is short on purpose: every dependency is code that you have to trust.

| Library | Why not our own |
|---|---|
| `cedar-policy/cedar-go` | A policy language with a proven design and a formal model. |
| `modelcontextprotocol/go-sdk` | The client side towards tool servers. Our server side checks more strictly than a general library does, so it is our own. |
| `jackc/pgx`, `modernc.org/sqlite` | Databases. The SQLite driver needs no C compiler, which keeps the program static. |
| `golang-jwt/jwt`, `golang.org/x/crypto`, `golang.org/x/mod` | Cryptography is not a place for own ideas. |
| `prometheus/client_golang`, OpenTelemetry's `otlp` | Standard formats for monitoring. |
| `google/jsonschema-go`, `yaml` | Schemas of tools, and the configuration file. |

HTTP, routing, logging, JSON, and templates come from Go's standard library.

## Tests

```sh
make test                                                    # with SQLite
AGENTGOV_TEST_POSTGRES=postgres://… make test                # with PostgreSQL as well
cd web && npm run e2e && npm run e2e:flows                   # in a real browser, against the demo
```

The tests start the real gateway with invented model and tool servers, and speak to it over HTTP. The most important ones check properties: what a hand-over carries, that a changed audit event is noticed, that a budget holds with many requests at once, that a stopped agent stops in the middle of an answer.

Every push runs them on Linux, Windows, and macOS, with PostgreSQL and the race detector.
