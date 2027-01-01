# Changelog

All notable changes are listed here. The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow [Semantic Versioning](https://semver.org). Until version 1.0, a minor version may change the configuration or the API.

## Unreleased

- A tool call is no longer logged as an error when its agent has gone away
- A model whose provider states no price counts as expensive in the routing. Before, it looked free and won every tie
- The weekly update of the built-in model list keeps models that models.dev no longer lists, as a running platform already did
- When only the copy on a server lacks an ability, such as reading images, the message to the agent says so

## 0.1.0 (2027-01-01)

The first version.

### Agents and sprawl

- Registry with purpose, sponsor, owner, risk level, permissions, approval, regular review, and keys that expire
- Quarantine, suspension, retirement, and an emergency stop that ends running answers
- Findings about unregistered, ownerless, idle, overlapping, and over-permitted agents, and a scanner for repositories

### Models

- Gateway for the OpenAI Chat Completions, OpenAI Responses, Anthropic Messages, and Embeddings formats
- Catalogue of open models with licence classes, benchmarks, and prices that updates itself
- Routing per kind of task that learns from reported results, with failover, trials of new models, and escalation when a model is stuck
- Hand-over between models that keeps goals, limits, findings, open steps, and exact names, and is checked before it is used
- Shortening of long conversations and tool results, stable prompts for the cache, and budgets per organisation, team, agent, and session

### Tools

- MCP gateway with review of every tool, detection of changed definitions, approval of single calls, and search in large tool lists

### Governance

- Rules in Cedar with a check of drafts against the agents and tools that exist
- Replacement of secrets and personal data in requests, and stricter rules after untrusted content was read
- Audit log as a signed hash tree, with export and verification
- Dashboard for desktop and phone, admin API, roles, traces over OpenTelemetry, and metrics for Prometheus

### Running it

- One program for Linux, Windows, and macOS, or a container image, with SQLite or PostgreSQL
- Several copies behind a load balancer, with an example for production
- Demo with invented data
