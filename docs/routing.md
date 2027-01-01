# Model choice, context, and token use

This page explains how the platform decides which open model does a task, how it learns from results, how a task keeps its context when the model changes, and where tokens are saved. The research behind these choices is in [research.md](research.md).

## Ask for a model

Agents name a model in the usual `model` field.

| Name | Meaning |
|---|---|
| `auto` | The platform chooses. Quality counts most, then price, then speed. |
| `auto:cost` | The cheapest model that is expected to be good enough (`routing.quality_floor`). |
| `auto:quality` | Price hardly counts. |
| `auto:code_debug` | The platform chooses for this kind of task. All names are listed below. |
| `alibaba/qwen4-35b-a3b` | Exactly this model. Names of model servers, such as `qwen3.5:4b`, are recognised too. |

Agents with a built-in model name need no change. An alias sends them somewhere else:

```yaml
routing:
  aliases:
    "gpt-*": auto
    "claude-*": auto:quality
```

Every answer says what happened, in the headers `X-Agentgov-Model`, `X-Agentgov-Task`, `X-Agentgov-Decision`, and `X-Agentgov-Session`.

## How a model is chosen

**1. Which models may do it.** Lifecycle (approved or in trial), the agent's registration, the [rules](security.md#rules), the needs of the request (tools, images, context window), and the health of the servers decide which models are candidates. Nothing below can bring back a model that was ruled out here.

**2. What kind of task it is.** The kinds are `code_edit`, `code_debug`, `code_review`, `tool_action`, `web_research`, `data_analysis`, `documents`, `writing`, `question`, `planning`, and `unknown`. The platform takes the first of these that is known:

1. the name in `auto:<task>` or in the header `X-AgentGov-Task`,
2. the usual task in the agent's registration,
3. a guess from the wording, the tools, and the structure of the first message.

> [!IMPORTANT]
> Declare the task where you can. The guess uses keywords, costs microseconds, and works for English only. It recognised 25 of 46 requests of a fresh sample before we widened its word lists for them, and all 46 afterwards, so its accuracy on wording it has not seen lies somewhere in between. A wrong guess never breaks a request. It files the evidence under the wrong kind of task.

**3. How likely each model is to succeed.** Two sources are combined:

- *Published results.* The catalogue holds benchmark scores of open models. Every model publishes a different set of benchmarks, so the scores cannot be compared directly. The platform separates how hard each benchmark is from how able each model is, and groups benchmarks by the skill they measure: coding, agentic work, reasoning, and general knowledge. Models without results get a cautious guess from their release date and price, and very small models a lower one.
- *Your own results.* Every [reported outcome](#report-outcomes) counts for the model that finished the session. If that model had to take over from one that was stuck, the task counts as a failure of the first model instead. Solving a hard task counts more than solving an easy one, and failing at an easy one counts more than failing at a hard one, so a model does not look good just because it gets the easy work. Published results are worth 20 outcomes and a guess is worth 5, so your own evidence soon decides. Old outcomes fade: after about 230 newer ones, an outcome counts half.

**4. What it costs.** The expected cost of the whole session is compared on a logarithmic scale: ten times the price of the cheapest candidate costs 0.15 of utility at the default weight, and a hundred times costs 0.3. When a budget gets close to its limit, price counts more. Waiting time counts a little, and so does a model that its server has to load first. A model on your own servers without a price is free. When nobody knows what a provider charges, the model counts as expensive, and budgets in dollars do not notice its use, until you state `price_in` and `price_out` in the [configuration](operations.md#configuration).

**5. The best value wins.** Among models within 0.02 of the best, the cheapest one is taken. One in twenty new sessions tries another approved model that has a real chance of being best. One in twenty sessions of low-risk agents, and of medium-risk agents outside production, goes to a model on trial. High-risk agents never take part in either.

The choice, all scores, and the probability of the choice are stored with the session. The page *Routing* of the dashboard shows them.

## Report outcomes

Routing can only learn what it is told. An outcome is one request:

```sh
curl https://agents.example.org/v1/outcomes \
  -H "Authorization: Bearer $AGENTGOV_KEY" -H "Content-Type: application/json" \
  -d '{"session": "ses_…", "tier": "verified", "source": "ci", "passed": true}'
```

`session` is the value of the header `X-Agentgov-Session`, or the name that the client gave the session itself. The platform takes the tier at its word, so let the check report its own result, and not the model its opinion about its work.

| Tier | Example | Weight |
|---|---|---|
| `verified` | the tests pass, the record exists, the numbers add up | 1 |
| `delayed` | the change was merged, the ticket stayed closed | 0.8 |
| `human` | a person's rating | 0.5 |
| `judge` | another model's rating | 0.3 |
| `behaviour` | how the session ended (derived by the platform) | 0.1 |

The weights are our judgement, guided by [published findings](research.md#which-model-for-which-task): checks that do not depend on opinion are worth the most, and models that rate the work of models are often wrong. A judge can break a tie. It cannot outvote a test.

### Which model is best for each task

The page *Routing* compares models per kind of task over 7 to 90 days. It shows the success rate with its 95 % interval, the cost per solved task (failures included), and advice in plain words, such as "does as well as … and costs 60 % less per solved task". The comparison

- needs at least 30 checked outcomes per model before it says anything,
- corrects for difficulty, so that a model that gets only the hard work does not look worse than it is,
- leaves out sessions that a model took over from another one that was stuck, because only hard work is handed over like that, and
- uses intervals that stay valid when somebody looks at them every day.

## When a running task changes its model

A move costs the prompt cache and always carries some risk, so a session stays with its model unless there is a reason:

| Reason | What happens |
|---|---|
| `failover` | The server does not answer. Another server or model takes the same request, and the agent does not notice. |
| `escalation` | The model is stuck: it ran into the same failure three times within its last six steps. The router now treats the task as hard, however easy it looked at first, and a clearly stronger model takes over. If that one gets stuck as well, an even stronger one follows. |
| `return` | The server of that stronger model failed, and another model stood in. The stronger one gets the work back as soon as it answers again. |
| `context_overflow` | The conversation no longer fits. It is shortened, or moves to a model with a larger window. |
| `idle_session` | The prompt cache has expired, so a better model costs nothing extra. |
| `budget_pressure` | The budget is more than half used, and a cheaper model saves more over the rest of the session than the move costs. |
| `rollback` | The first three answers after a move are watched. If they are worse, such as empty or with broken tool calls, the session goes back. |

## How the context survives

A new model gets the whole conversation if it fits comfortably. If not, the platform shortens it, with as little as possible in this order:

1. **Masked.** Old tool output is replaced by a pointer that names what it mentioned. All messages stay.
2. **Compact.** The older part becomes a *task state*: the original request and all later user messages word for word, the constraints, what the agent has found out and decided, the open steps of the plan, files read and changed, the last result of every test and build command, failures that are still open, and the exact spelling of names, paths, ticket numbers, and amounts. The last steps stay as they are.
3. **Trimmed.** The same, but older long messages of the user keep only their beginning and end. This is for texts that somebody has pasted, it happens only when the agent would get an error otherwise, and the model is told where something is missing.

No model writes this summary. Fixed rules collect it, for two reasons. Studies find that constraints a user stated once are the first thing a written summary loses, and a rule gives the same text every time, so that the prompt cache of the new model stays warm.

Before the hand-over, a separate check compares what the new model will see with the original conversation. If the goal, a constraint, an open step, or more than 5 % of the names in use would be missing, the hand-over does not happen, and the next option is tried.

Ollama cuts the beginning off a prompt that is too long and does not say so. The platform can only estimate the size of a prompt, so it always leaves at least a fifth of the window free for models on Ollama.

A model that takes over from one that got stuck receives the task state with only the last two steps. Otherwise it tends to copy the failed attempts.

Differences between models are handled on the way: reasoning blocks that another model cannot read are removed, call IDs are adapted for models with strict formats, and images are left out for models that cannot see.

With `guard.store_task_state`, the task state is also kept encrypted, so that another agent of the team can continue: `GET /v1/sessions/{id}/state`.

> [!NOTE]
> The Anthropic Messages and OpenAI Responses formats are passed through unchanged. Sessions in these formats get failover and the first choice of a model, but no shortening. When such a conversation gets too long, the agent receives an error and can shorten it itself. A Responses conversation that continues with `previous_response_id` stays on the server that holds it.

## Where tokens are saved

| Measure | Setting | Effect |
|---|---|---|
| Stable prompts | always on | Tools are sorted and rewritten history is always rewritten the same way, so the server's prompt cache keeps working. Cached input costs a fraction. |
| Compact JSON | `tokens.compact_json` | Removes white space from JSON results of tools. |
| Shorter logs | `tokens.collapse_logs` | Removes colour codes, overwritten progress bars, and runs of routine lines. Lines that mention trouble always stay. Files stay untouched, because edit tools need their exact text. |
| Limit for tool results | `tokens.max_tool_result_tokens` | Keeps the beginning and the end of a result that is far too long. |
| Shortening | `tokens.compact_at_percent` | Shortens a conversation before it reaches the end of the context window. |
| Small tool lists | connect to `/mcp/search` | Two tools, `find_tools` and `call_tool`, replace hundreds of tool descriptions. |
| Memory for equal requests | `tokens.cache_identical_requests` | Answers the same request again without asking a model. Off by default. |
| Loop protection | `limits.repeated_calls` | Stops an agent that makes the same call five times in a row. |

The dashboard shows how much each measure saved, valued at the price that the tokens would have had: full price for new text, and the cached price for text that the server already knew.

## New models

The catalogue of open models comes from [models.dev](https://models.dev) (MIT licence). A running platform refreshes it every six hours. The copy inside the program, which is used without internet access, is refreshed every week by [a workflow](../.github/workflows/catalogue.yml). Models that models.dev no longer lists stay in both.

- A model with an open source licence is offered for approval. Licences that restrict use are labelled, and the default rules refuse them.
- When a newer model of the same family has better expected results, the page *Models* suggests the upgrade.
- A model that appears on a server starts *on trial*. It gets a small share of the sessions named above until it has about 20 outcomes. Somebody then approves or blocks it.

A model that you trained yourself is added on the page *Models* with its licence and context window.

## Settings

All weights are in the section `routing` of the [configuration file](operations.md#configuration). `explore: 0` and `trial_share: 0` switch learning by trial off, for example for a comparison that has to be repeatable.
