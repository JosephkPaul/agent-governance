# Getting started

You need about ten minutes and one place where an open model runs, such as [Ollama](https://ollama.com) on your own machine.

## 1. Look around first (optional)

The demo runs the complete platform with an invented organisation: nine agents, seven tool servers, six models, two months of history, and live traffic. It needs no model and keeps its data in a temporary folder.

```sh
docker run --rm -p 127.0.0.1:8080:8080 -p 127.0.0.1:8081:8081 ghcr.io/josephkpaul/agent-governance demo
```

It prints an address and a password. Without Docker, run `./agentgov demo` with the program from the next step.

Six things to look at:

1. *Findings* lists what goes wrong when agents spread: two that nobody registered, one whose owner has left, two that do the same work.
2. *Approvals*: the invoice reader waits for you before it posts an entry. Approve it and see how the agent goes on.
3. *Tools*: a tool of the server *translator* has changed since its review and now asks for passwords. *Review* shows the difference.
4. *Sessions* with the task *Code debug*: a model gets stuck, and a stronger one takes over with everything it needs to know.
5. *Routing* shows which model solves which kind of task, and what a solved task costs.
6. *Stop all agents*, on the left, ends every running answer within a second.

## 2. Install

**With Docker.** Download [compose.yaml](../compose.yaml) and start it. It uses the Ollama on your machine.

```sh
docker compose up -d
docker compose logs agentgov
```

**As a program.** Download the archive for your system from the [releases](https://github.com/JosephkPaul/agent-governance/releases) and unpack it. The program is one file and needs nothing else. Open a terminal in its folder (on Windows, PowerShell):

```sh
./agentgov init      # writes agentgov.yaml with every setting explained
./agentgov serve
```

On Windows, a double click works too: it starts the platform if there is an `agentgov.yaml` beside the program, and the demo if not.

> [!NOTE]
> The program is not signed, so your system may refuse it after a download with the browser. On Windows, choose *More info* and *Run anyway*. On macOS, run `xattr -d com.apple.quarantine agentgov` once. To make sure that an archive comes from this repository, use the command in [SECURITY.md](../SECURITY.md).

**From source.** With Go 1.27 and Node 24 or newer: `make build` creates `bin/agentgov`.

> [!TIP]
> Ollama in its standard setup answers only programs on the same machine. On Linux, a container reaches it after you set `OLLAMA_HOST=0.0.0.0` for Ollama. Docker Desktop for Windows and macOS needs no change.

> [!IMPORTANT]
> With less than 24 GB of graphics memory, Ollama gives models [a window of only 4,096 tokens](https://docs.ollama.com/context-length) and silently drops the beginning of longer conversations. The platform finds out the window and shortens a conversation with care, but coding tools start with more than 4,096 tokens. Set `OLLAMA_CONTEXT_LENGTH` to 32768 or more if your memory allows it.

## 3. Create your account

The first start prints a link that ends in `/setup#…`. Open it and choose a password. The link stops working as soon as the first account exists.

## 4. Choose models

The page *Models* lists what runs on your servers and the catalogue of open models with licence, price, and expected quality. The models that the platform finds on the first start are approved, so that you can begin at once. Later ones wait for a decision.

## 5. Register an agent

On the page *Agents*, choose *Register agent*. State what the agent is for, who answers for it, and which models and tools it may use. After the approval, create a key. It is shown once.

Tools come from MCP servers, which you connect on the page *Tools*. A person reviews every tool before agents can see it.

## 6. Connect the agent

An agent needs two things: the address of the gateway and its key. Everything that speaks the OpenAI or Anthropic format works.

```sh
export AGENTGOV_KEY=agk_…
```

### OpenAI library

```python
import os
from openai import OpenAI

client = OpenAI(base_url="http://localhost:8080/v1", api_key=os.environ["AGENTGOV_KEY"])
answer = client.chat.completions.create(
    model="auto",
    messages=[{"role": "user", "content": "Summarise the ticket in two sentences: …"}],
)
print(answer.choices[0].message.content)
```

### Anthropic library

```python
import os
from anthropic import Anthropic

client = Anthropic(base_url="http://localhost:8080", api_key=os.environ["AGENTGOV_KEY"])
answer = client.messages.create(model="auto", max_tokens=500, messages=[{"role": "user", "content": "Hello"}])
```

Your model server has to support this format. Ollama, vLLM, SGLang, and llama.cpp do. The gateway passes this format and the Responses format on unchanged, so it chooses the model but cannot shorten such a conversation. [More about the difference](routing.md).

### OpenAI Agents SDK, with tools

```python
import asyncio, os
from agents import Agent, OpenAIChatCompletionsModel, Runner
from agents.mcp import MCPServerStreamableHttp
from openai import AsyncOpenAI

key = os.environ["AGENTGOV_KEY"]
model = OpenAIChatCompletionsModel(model="auto", openai_client=AsyncOpenAI(base_url="http://localhost:8080/v1", api_key=key))

async def main():
    tools = {"url": "http://localhost:8080/mcp", "headers": {"Authorization": f"Bearer {key}"}}
    async with MCPServerStreamableHttp(params=tools, client_session_timeout_seconds=60) as server:
        agent = Agent(name="Bug fixer", instructions="You repair bugs. Run the tests before you finish.", model=model, mcp_servers=[server])
        result = await Runner.run(agent, "The tests fail. Find the bug and repair it.")
        print(result.final_output)

asyncio.run(main())
```

### LangChain and LangGraph

```python
import os
from langchain.agents import create_agent
from langchain_openai import ChatOpenAI

model = ChatOpenAI(model="auto", base_url="http://localhost:8080/v1", api_key=os.environ["AGENTGOV_KEY"])
agent = create_agent(model, tools=[...])
```

### OpenCode

`~/.config/opencode/opencode.json`:

```json
{
  "$schema": "https://opencode.ai/config.json",
  "provider": {
    "agentgov": {
      "npm": "@ai-sdk/openai-compatible",
      "name": "Agent Governance",
      "options": { "baseURL": "http://localhost:8080/v1", "apiKey": "{env:AGENTGOV_KEY}" },
      "models": { "auto": { "name": "Best open model", "limit": { "context": 32768, "output": 8192 } } }
    }
  },
  "model": "agentgov/auto",
  "mcp": {
    "company": { "type": "remote", "url": "http://localhost:8080/mcp", "headers": { "Authorization": "Bearer {env:AGENTGOV_KEY}" } }
  }
}
```

### Codex CLI

`~/.codex/config.toml`:

```toml
model = "auto"
model_provider = "agentgov"
model_context_window = 32768   # tokens; the window of your models

[model_providers.agentgov]
name = "Agent Governance"
base_url = "http://localhost:8080/v1"
env_key = "AGENTGOV_KEY"
wire_api = "responses"

[mcp_servers.company]
url = "http://localhost:8080/mcp"
bearer_token_env_var = "AGENTGOV_KEY"
```

### Any other MCP client

Connect to `http://localhost:8080/mcp` with the header `Authorization: Bearer <key>`. With very many tools, use `/mcp/search` instead: it offers one tool that finds tools and one that calls them, so that the model does not have to read every description.

## 7. Watch it

Send a few requests, and open the *Overview*. *Sessions* shows every step of an agent, which model did it, why that model was chosen, and what it cost.

To let the platform learn which model is best, [report outcomes](routing.md#report-outcomes), for example from your test pipeline:

```sh
curl http://localhost:8080/v1/outcomes -H "Authorization: Bearer $AGENTGOV_KEY" -H "Content-Type: application/json" \
  -d '{"session": "ses_…", "tier": "verified", "source": "tests", "passed": true}'
```

## 8. Find the agents you do not know about

The scanner looks for agents, model calls, and tool servers in source code. With a token from *Settings*, it reports them, and the platform lists the ones that nobody registered:

```sh
agentgov scan ~/code
AGENTGOV_TOKEN=agu_… agentgov scan -server http://localhost:8081 ~/code
```

## Next

- [How models are chosen, and how context survives a change](routing.md)
- [Security, rules, and approvals](security.md)
- [Running it for a team](operations.md)
- [All requests](api.md)
