# Agent Governance

[![CI](https://github.com/JosephkPaul/agent-governance/actions/workflows/ci.yml/badge.svg)](https://github.com/JosephkPaul/agent-governance/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/JosephkPaul/agent-governance)](https://github.com/JosephkPaul/agent-governance/releases)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue)](LICENSE)

An open source control plane for AI agents. It knows every agent in your organisation, decides which models and tools each one may use, sends every task to the open model that does it best for its price, and records everything in a log that cannot be changed unnoticed.

It is one program that runs on your own machines. Agents connect to it instead of connecting to models and tools directly, and need no other change: it speaks the OpenAI, Anthropic, and MCP formats.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/overview-dark.png">
  <img alt="The overview shows agents under control, cost per day, savings, and what needs attention." src="docs/images/overview-light.png">
</picture>

## Try it

The demo runs the complete platform with an invented organisation and live traffic. It needs no model and no account, and leaves nothing behind.

```sh
docker run --rm -p 127.0.0.1:8080:8080 -p 127.0.0.1:8081:8081 ghcr.io/josephkpaul/agent-governance demo
```

Or download the program for Windows, macOS, or Linux from the [releases](https://github.com/JosephkPaul/agent-governance/releases) and run `./agentgov demo`. On Windows, a double click is enough. To use it with your own agents and models, follow [Getting started](docs/getting-started.md). It takes about ten minutes with [Ollama](https://ollama.com).

## What it does

### Shows every agent, and who answers for it

An agent is registered with its purpose, a person who answers for it, and the models and tools it may use. The platform looks for the ones that nobody registered, in telemetry and in your repositories. It also finds agents that are idle, do the same work twice, have lost their owner, or never use half of their permissions.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/findings-dark.png">
  <img alt="The findings list unregistered agents, an agent without an owner, and a tool that changed after its review." src="docs/images/findings-light.png">
</picture>

### Finds the best open model for each task

Ask for the model `auto`, and the platform chooses. It starts from published benchmarks, learns from the results of your own tasks, and weighs quality against cost. Prompts are kept stable for the cache, long tool results are shortened, and budgets hold per team, agent, and session.

Only models with an open source or permissive licence are allowed unless you decide otherwise. The catalogue of 420 open models updates itself every six hours, and new models start on trial with a small share of the work.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/routing-dark.png">
  <img alt="The routing page compares the success rate of models for every kind of task, and says which change would pay off." src="docs/images/routing-light.png">
</picture>

### Changes the model without losing the thread

When a server fails, a model gets stuck, or the conversation outgrows its window, another model takes over in the middle of the task. It receives the goal, the limits, the findings so far, open steps, changed files, test results, and exact names. A check compares this with the original conversation first, and nothing moves if something important is missing.

In our test on a laptop, Gemma 4 handed a conversation that was longer than its window over to Qwen2.5-VL. Both models knew 7 of 7 facts about the task. Asked directly, without the platform, Gemma 4 knew 1 of 7.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/session-dark.png">
  <img alt="A session in which one model fails three times, and a second one takes over with the full context and solves the task." src="docs/images/session-light.png">
</picture>

### Stands between agents and everything they can break

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/approval-dark.png">
  <img align="right" width="260" alt="A person approves one call of a tool on the phone, with its exact values." src="docs/images/approval-light.png">
</picture>

- **Identity.** Every agent has its own key, and tokens that last 15 minutes.
- **Rules.** Every call to a model or tool is checked against rules in [Cedar](https://www.cedarpolicy.com). No model decides what is allowed.
- **Approvals.** A person approves risky calls, with exactly these values and for one use, also on the phone.
- **Tools.** Each tool is reviewed once. If its description changes later, it is blocked until somebody has seen the difference.
- **Secrets.** Passwords and keys in prompts are replaced before they reach a model, and put back in the answer.
- **Emergency stop.** One button stops an agent, or all of them, in the middle of an answer.
- **Evidence.** The audit log is a signed hash tree. It shows when somebody changes, removes, or adds an entry later.

[Security and governance](docs/security.md) describes all controls, how they relate to the OWASP Top 10 for Agentic Applications, the NIST AI RMF, ISO/IEC 42001, and the EU AI Act, and what the platform does **not** protect against.

<br clear="right">

## How an agent connects

```python
import os
from openai import OpenAI

client = OpenAI(base_url="http://localhost:8080/v1", api_key=os.environ["AGENTGOV_KEY"])
answer = client.chat.completions.create(model="auto", messages=[{"role": "user", "content": "…"}])
```

Tools come from `http://localhost:8080/mcp` with the same key, for every MCP client. [Getting started](docs/getting-started.md#6-connect-the-agent) has examples for the libraries of OpenAI and Anthropic, the OpenAI Agents SDK, LangChain, OpenCode, and Codex CLI.

## What it runs on

| | |
|---|---|
| Models | Ollama, vLLM, SGLang, llama.cpp, and every other server or provider with an OpenAI or Anthropic interface |
| Tools | MCP servers over HTTP, or started as a command |
| Database | SQLite for one copy, PostgreSQL for several |
| Size | one program of 25 MB, or an image of 10 MB to download, without other services |
| Speed | adds about 2.4 ms to a request, and records 730 to 850 requests per second on four processor cores ([how we measured](docs/operations.md#size-and-speed)) |

## Guides

- [Getting started](docs/getting-started.md): install, register an agent, connect it
- [Models, routing, and tokens](docs/routing.md): how a model is chosen, how it learns, what a hand-over carries
- [Security and governance](docs/security.md): controls, rules, audit log, frameworks, limits
- [Operations](docs/operations.md): production setup, backup, monitoring, incidents
- [Architecture](docs/architecture.md) and [API](docs/api.md): for developers
- [Research](docs/research.md): what we read before we built this, with sources

## State of the project

This is a first version. It is tested on Linux, Windows, and macOS, with real open models, and with the common agent libraries. It has not run in a large organisation yet, and nobody outside the project has audited it. [What is not covered](docs/security.md#what-is-not-covered) lists what is missing, such as single sign-on and the Agent2Agent protocol.

Questions and ideas are welcome as [issues](https://github.com/JosephkPaul/agent-governance/issues). See [CONTRIBUTING.md](CONTRIBUTING.md) to work on the code, and [SECURITY.md](SECURITY.md) to report a vulnerability.

## Licence

[Apache License 2.0](LICENSE). Data about models comes from [models.dev](https://github.com/anomalyco/models.dev) under the MIT licence.
