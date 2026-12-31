# Security and governance

This page explains which controls the platform has, where they apply, how they map to common frameworks, and what they do **not** protect against. To report a vulnerability, see [SECURITY.md](../SECURITY.md).

## The idea

An agent is a program that decides by itself what to do next, and its decisions can be influenced by whatever it reads. No filter recognises every attack in a text. So the platform does not try to make agents trustworthy. It limits what an agent can do, whatever the agent has read:

- Every agent has its own identity and a registration that a person approved.
- Every call to a model or a tool passes the gateway, which is a separate process that the agent cannot change.
- Decisions follow fixed rules. No model decides whether a call is allowed.
- Calls that can do harm wait for a person.
- Everything is recorded in a log that shows if somebody changes it later.
- One switch stops an agent, or all of them.

```mermaid
flowchart LR
  A[Agent] -- "own key" --> G{Gateway}
  G -- "identity, registration,<br>rules, limits, budget" --> G
  G --> M[Models]
  G --> T[Tools over MCP]
  G -. "needs approval" .-> P[Person]
  G --> L[(Audit log)]
```

> [!IMPORTANT]
> The gateway controls what passes through it. Give agents no other way to models and tools: keep provider keys and tool credentials in the platform only, and close direct network access from the machines where agents run.

## Agents

**Registration.** An agent is registered with its purpose, a sponsor (the person who answers for it), an owner (the technical contact), a team, an environment, a risk level, the kinds of data it handles, and patterns for the models and tools it may use. Somebody with the role *approver* has to approve it. With `lifecycle.require_second_person`, that must be someone other than the person who asked.

A change to a registration waits for approval too. The approved version stays in force until then.

**Keys.** A key belongs to one agent, is shown once, and expires after 90 days. The database holds only a digest. An agent can exchange its key for a token that lasts 15 minutes (`POST /oauth/token`), so that the key itself does not travel with every request.

**Stopping.** Containment is separate from approval, so ending an incident never approves anything by accident.

| State | Models | Tools | Who can lift it |
|---|---|---|---|
| Active | yes | yes | |
| Quarantined | yes | no | administrator |
| Suspended | no | no | administrator |
| Retired | no | no | nobody, it is final and revokes all keys |

Every operator can stop an agent, or all agents with the emergency stop. Only administrators can start them again. A stop also ends answers that are already being written: in our end-to-end test the stream broke off 76 ms after the emergency stop. With several copies of the platform on PostgreSQL, all copies learn about it within milliseconds.

## Tools

The tool gateway speaks the Model Context Protocol (MCP) on both sides. For every call it checks, in this order: the agent's state, its registration, the review of the tool, the rules, and the approval of a person where a rule asks for one.

- **Tools are reviewed before use.** A person sees the description and the schema of a new tool, and states what it does: read, write, or destructive. A tool whose definition changes is blocked until somebody has looked at the difference. This stops servers that show harmless descriptions first and change them later.
- **Agents see only what they may use.** A tool that is not granted does not appear in the list.
- **The agent's credentials end at the gateway.** The gateway uses its own credentials for the tool server. An agent never sees them, and its own key is never passed on. Where a server expects its key in the address, write `{token}` in its place: the key is stored encrypted, and nobody can read it in an address, an error message, or the log.
- **Approvals fit one call.** A person approves a call with exactly these arguments, for one use. Before the call runs, the rules and the tool are checked again. If the tool server cannot be reached, the approval stays valid.
- **Results are cleaned**, error messages of the server too. Characters that people cannot see but models read are removed. Signs of injected instructions mark the session as untrusted.
- **A call never runs twice by itself.** After a restart of a tool server, agents get a new connection. The gateway repeats a call only if the server has refused it without running it. Otherwise the agent learns that the call may have taken effect.
- **Outgoing connections are checked** when they are dialled, after name resolution. Cloud metadata addresses are always refused, private addresses unless an administrator marked the server as internal, and redirects are not followed.

If the audit log cannot store a call, the call does not happen.

## Rules

Rules are written in [Cedar](https://www.cedarpolicy.com), an open source policy language whose decisions do not depend on the order of the rules. A `forbid` always wins. The default rules are:

| Rule | Effect |
|---|---|
| `open-licences-only` | Only models with an open source or permissive licence. |
| `sensitive-data-stays-on-own-hardware` | Agents that handle confidential or restricted data use only models on your own machines. |
| `destructive-tools-need-approval` | A person approves calls that can delete or overwrite. |
| `high-risk-agents-need-approval-to-write` | A person approves every change that a high-risk agent makes. |
| `rule-of-two` | A session that has read untrusted content *and* sensitive data needs approval to change something or to reach the outside. |

A rule that needs approval says so with `unless { context.approved }`:

```cedar
@id("large-refunds-need-approval")
@reason("Refunds above 500 need a person.")
forbid (principal, action == Gov::Action::"shop__refund", resource)
when { context.input.amount.greaterThan(decimal("500.0")) }
unless { context.approved };
```

The page *Policy* checks the text while you write, against the real tools and their arguments. Before new rules take effect, it shows which of the current permissions would change. From a pipeline:

```sh
export AGENTGOV_TOKEN=agu_…
agentgov policy check rules.cedar
agentgov policy apply -note "Refund limit" rules.cedar
```

Every version is kept, with its author and note.

## Content

- **Secrets.** Passwords, keys, and tokens are replaced by placeholders before a request leaves for a model, and put back into the answer. Agents can edit a file that contains a password, and the model never sees it. On by default (`guard.redact_secrets`).
- **Personal data.** The same for email addresses, phone numbers, card numbers, bank accounts, and social security numbers. Off by default (`guard.redact_personal_data`), because many agents need them for their work.
- **Prompts and answers are not stored** unless you switch it on (`guard.capture_content`). Traces are read by more people than the data was meant for.
- **Injections.** Known wording of prompt injections is recognised in tool results. This is unreliable by nature, so it never decides alone: it marks the session as untrusted, which makes the rules stricter.

> [!IMPORTANT]
> Placeholders work for the Chat Completions format. The Anthropic Messages and OpenAI Responses formats are passed on unchanged, because signatures and state on the server depend on the exact content. Secrets in them are noticed and mark the session as sensitive, but they do reach the model.

## Audit log

Every decision is an event: who asked for what, which rule decided, who approved it, and how it ended. Arguments of tool calls are stored as a keyed digest, not in clear text.

The log is a [transparency log](https://research.swtch.com/tlog), the same construction that protects the checksum database of Go. All events form a hash tree, and the platform signs its root regularly. Changing, removing, or inserting an old event no longer fits the signed roots:

```sh
agentgov audit verify                                # check the whole log
agentgov audit key                                   # the public key: note it somewhere else
agentgov audit export > audit.ndjson                 # for a SIEM or an auditor
```

Somebody who controls both the database *and* the master key could write a new history. To rule that out, let `retention.checkpoint_file` point to storage that cannot be changed, and check against it with `agentgov audit verify -checkpoints <file>`.

Events are kept for 190 days by default. The EU AI Act asks for at least six months for high-risk systems, and six months can have 184 days.

## People

| Role | May |
|---|---|
| viewer | see everything except secrets |
| operator | also register agents, make keys, stop agents, connect scans |
| approver | also approve agents, tool calls, tools, and models |
| administrator | also change rules, servers, budgets, and people, and lift stops |

Passwords are stored with Argon2id. After ten failures within 15 minutes, sign-in is blocked for this account from this network, and there are further limits per network and per account. Changes in the dashboard are protected against cross-site requests, and the page loads nothing from other servers.

Single sign-on is not built in yet. Until then, put a proxy with your identity provider in front of the dashboard.

## The platform itself

- One program without a shell or an interpreter in its container, which runs as an unprivileged user on a read-only file system.
- Few dependencies. Every change is checked with `govulncheck`, a linter with security rules, and the race detector.
- Actions in the build pipeline are pinned to exact versions, and releases carry [attestations](https://docs.github.com/en/actions/concepts/security/artifact-attestations) of where they were built.
- Credentials of model and tool servers are encrypted with the master key. **Keep a copy of this key**: without it the credentials are lost, and the log cannot be continued.
- Tool servers that start a command can only be set in the configuration file. A stolen session in the dashboard cannot start programs.

## What is not covered

- **Agents that bypass the gateway.** The scanner and the discovery of unregistered agents find some of them. Only your network can stop them.
- **What an agent does on its own machine.** Shell commands and file changes that do not go through a tool server are invisible to the gateway until the agent reports them to a model. Run agents in a sandbox.
- **Wrong answers.** The platform measures which model succeeds more often. It does not check whether one answer is right.
- **A harmful call that the rules allow.** Rules see the arguments of a call, not the intention behind it.
- **Tool servers that need a person to sign in.** The gateway uses one fixed token for each server. It cannot go through the sign-in page that some hosted servers require.
- **Agents that talk to each other directly.** The Agent2Agent protocol (A2A) is not supported yet.
- **Several organisations in one installation.** Teams share one platform, and all people with an account can see all agents.
- **An independent review.** Nobody outside the project has audited the code yet.

## Frameworks

The tables show which feature helps with which requirement. They are our own reading, not a certification, and no software makes an organisation compliant by itself.

### OWASP Top 10 for Agentic Applications (2026)

| Risk | What the platform does |
|---|---|
| ASI01 Agent Goal Hijack | Marks sessions that read untrusted content, removes hidden characters, and applies stricter rules (`rule-of-two`). |
| ASI02 Tool Misuse and Exploitation | Checks every call against registration and rules, asks a person before destructive calls, stops repeated calls. |
| ASI03 Identity and Privilege Abuse | One identity per agent, keys that expire, short-lived tokens, no credentials passed on. |
| ASI04 Agentic Supply Chain Vulnerabilities | Reviews every tool, pins its definition, blocks it on change, and checks model licences. |
| ASI05 Unexpected Code Execution | Outside its reach, except that tools which run code can be classified, restricted, and approved. |
| ASI06 Memory and Context Poisoning | Carries only the user's own words as instructions when a model takes over, and marks notes of earlier models as unverified. Does not inspect an agent's memory store. |
| ASI07 Insecure Inter-Agent Communication | Not covered yet. |
| ASI08 Cascading Failures | Limits for requests, steps, and spending, failover between servers, emergency stop. |
| ASI09 Human-Agent Trust Exploitation | Shows the exact arguments of a call and the rule behind it to the person who approves. |
| ASI10 Rogue Agents | Quarantine, suspension, retirement, tamper-evident log, findings about unusual behaviour. |

### Other frameworks

| Feature | NIST AI RMF 1.0 | ISO/IEC 42001 Annex A | EU AI Act |
|---|---|---|---|
| Inventory of agents, models, and tools | GOVERN 1.6 | A.4.2 to A.4.5 | |
| Sponsor and owner for every agent | GOVERN 2.1 | A.3.2 | Art. 26(2) |
| Purpose and risk level | GOVERN 1.3, MAP 1.1, MAP 5.1 | A.5.2 to A.5.5, A.9.4 | Art. 26(1) |
| Approval of risky calls by a person | MAP 3.5 | A.9.2 | Art. 14 |
| Emergency stop and quarantine | MANAGE 2.4 | A.6.2.6 | Art. 14(4)(e), 26(5) |
| Audit log, kept for 190 days | MEASURE 2.4 | A.6.2.8 | Art. 12, 19, 26(6) |
| Findings about idle agents, and retirement | GOVERN 1.7 | A.6.2.6 | |
| Reviewed tools and checked licences | GOVERN 6.1 | A.10.2 to A.10.4 | |

The duties for high-risk systems of the EU AI Act apply [from 2 December 2027](https://ai-act-service-desk.ec.europa.eu/en/ai-act/article-113) (Annex III) and 2 August 2028 (Annex I), after [Regulation (EU) 2026/1744](https://eur-lex.europa.eu/eli/reg/2026/1744/oj) moved the dates. The references to ISO/IEC 42001 rest on published secondary sources, because the standard itself is not free. Sources are in [research.md](research.md).
