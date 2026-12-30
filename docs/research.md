# Research

This page explains why the platform works the way it does: what we read before we built it, what we made of it, and what nobody knows yet. It is for people who want to check our decisions, or decide differently.

We went through about 500 sources in December 2026: papers, specifications, source code, product documentation, surveys, and reports of incidents. The ones that shaped the platform are linked here.

> [!NOTE]
> **How far to trust this page.** Nearly every survey about agents is paid for by a company that sells something for the problem. Those numbers are marked *(vendor)*. Many papers are preprints, and most of them measured coding agents, so other work may behave differently. An AI model helped to read and summarise the sources. Every number from a source was compared with that source a second time on 30 December 2026.

## The short version

| What we found | What the platform does |
|---|---|
| Most organisations discover agents that they did not know. Many agents have no owner, and many stand idle. | Every agent has a person who answers for it, a purpose, and a review date. The platform looks for unregistered, idle, and overlapping agents. |
| Elaborate routers do not beat simple ones. Knowing the results per kind of task does help. | A table that everybody can read: success and cost per kind of task and model, learned from your own results. |
| Changing the model in the middle of a task loses the prompt cache, and summaries lose the user's constraints first. | A task keeps its model unless there is a reason. When it moves, fixed rules carry the constraints word for word, and a check compares before and after. |
| Fewer tokens do not always mean a lower bill. | The prompt cache comes first. Savings are counted in money. |
| Filters do not stop a determined attacker, and people approve almost everything they are asked. | Fixed rules at the gateway decide. People are asked only about calls that can do harm, and see the exact values. |
| Gateways themselves were attacked in 2026. | One small program with few dependencies, a separate port for administration, and no way to start programs over the network. |

## Too many agents

### How big the problem is

| Finding | Who was asked |
|---|---|
| 82 % found agents they did not know about within a year, although 68 % believed that they had good visibility. 21 % have a formal process to retire agents. ([Cloud Security Alliance](https://cloudsecurityalliance.org/press-releases/2026/04/21/new-cloud-security-alliance-survey-reveals-82-of-enterprises-have-unknown-ai-agents-in-their-environments)) | 418 IT and security professionals, January 2026 *(vendor)* |
| 53 % had agents that exceeded their permissions. Only 15 % say that more than three quarters of their agents have an owner. ([Cloud Security Alliance](https://cloudsecurityalliance.org/press-releases/2026/04/16/more-than-half-of-organizations-experience-ai-agent-scope-violations-cloud-security-alliance-study-finds)) | 445 IT and security professionals, autumn 2025 *(vendor)* |
| 76 % of enabled agents had not run for 60 days, and 44 % not for 180 days. 19 % used keys that never expire. ([Help Net Security](https://www.helpnetsecurity.com/2026/10/26/arrakis-dormant-ai-agent-risks-report/)) | Data from thousands of agents of one supplier's customers *(vendor)* |
| 7 % can show what an agent did, stop it in the middle of a job, and tell which agent did what. 35 % can do none of the three. ([Help Net Security](https://helpnetsecurity.com/2026/12/10/ai-agent-oversight-issues)) | 200 security and IT leaders, October 2026 *(vendor)* |
| 69 % let agents share credentials. 63.5 % of them had an incident or a near miss, compared with 40.9 % of those where every agent has its own identity. The second group has only 22 members. ([VentureBeat](https://venturebeat.com/technology/venturebeat-research-where-enterprise-ai-agent-governance-hasnt-caught-up)) | 107 organisations, 2026 |

Gartner [expects](https://gartner.com/en/newsroom/press-releases/2026-04-28-gartner-identifies-six-steps-to-manage-artificial-intelligence-agent-sprawl) more than 150,000 agents in an average Fortune 500 company by 2028, after fewer than 15 in 2025. Treat this as a forecast. Even the present is unclear, because nobody agrees on what counts as an agent: one survey finds [12 per organisation](https://www.salesforce.com/news/stories/connectivity-report-announcement-2026/) on average, and in another the most common answer is [76 to 100](https://techcrunch.com/sponsor/gravitee/ai-agents-just-doubled-inside-the-enterprise-confidence-rose-faster-than-control-did/) *(both vendor)*.

### What helps

- **A person who answers for each agent.** Microsoft requires at least one [sponsor](https://learn.microsoft.com/en-us/entra/agent-id/agent-owners-sponsors-managers) per agent identity. A sponsor can disable the agent, but cannot enable it again. We took over both ideas: many people can stop an agent here, and only an administrator can start it again.
- **An end for agents that nobody uses.** Microsoft's [default rule](https://learn.microsoft.com/en-us/entra/id-governance/agent-default-inactivity-policy), still a preview, warns after 60 days, disables after 90, and deletes after 455. Ours reports after 30 days and suspends after 90.
- **Stopping and approving are two different things.** AWS keeps [quarantine](https://docs.aws.amazon.com/bedrock-agentcore/latest/devguide/registry-quarantining-records.md) apart from approval, so that lifting a quarantine never approves an agent by accident. We do the same. Its quarantine can take more than five minutes to reach everybody and leaves the agent's credentials valid. A stop has to work where the calls pass.
- **Approval that does not take weeks.** 52 % of knowledge workers used AI tools that nobody had approved, and 57 % of those said that approval is too slow or too difficult ([Okta](https://okta.com/newsroom/articles/ai-agents-at-work-2026-agentic-enterprise-security), 492 workers, March 2026, *vendor*). AWS puts it like this: "[heavy approval processes encourage bypass](https://docs.aws.amazon.com/wellarchitected/latest/agentic-ai-lens/agentops03-bp04.md)". So an existing agent joins by changing an address and a key, and low-risk work raises no further questions.
- **Looking in more than one place.** Agents show up in telemetry and in repositories, so the platform reads both.

### What exists already, and what we missed

Microsoft (Agent 365, [since May 2026](https://microsoft.com/en-us/security/blog/2026/05/01/microsoft-agent-365-now-generally-available-expands-capabilities-and-integrations)), Okta ([April](https://www.okta.com/es-es/blog/ai/okta-for-ai-agents-general-availability/)), Google ([June](https://docs.cloud.google.com/agent-registry/release-notes?hl=en)), and AWS ([August](https://aws.amazon.com/about-aws/whats-new/2026/08/aws-agent-registry-generally-available)) now sell registers for agents as cloud services. The open source projects are strongest as gateways and rule engines:

| Project | Good at | What we missed |
|---|---|---|
| [agentgateway](https://github.com/agentgateway/agentgateway) | A fast gateway for models, tools, and agents, with budgets | A register of agents and of the people who answer for them |
| [MCP Gateway & Registry](https://github.com/agentic-community/mcp-gateway-registry) | A register and gateway for tools and agents, with states for approval | Review dates, idle and overlapping agents, choice of the model |
| [ContextForge](https://github.com/IBM/mcp-context-forge) | Brings many tool protocols together | The same |
| [agentregistry](https://github.com/agentregistry-dev/agentregistry) | A catalogue of agents, tools, and skills | Access control, approval, audit log, and a unified inventory are in the [paid edition](https://docs.solo.io/agentregistry/latest/about/oss-enterprise/) |
| [Agent Governance Toolkit](https://github.com/microsoft/agent-governance-toolkit) | Rules, identity, and records inside an agent's own code | It runs in the same process as the agent, and its log [records attempts, not outcomes](https://github.com/microsoft/agent-governance-toolkit/blob/main/docs/LIMITATIONS.md) |
| [WSO2 Agent Manager](https://github.com/wso2/agent-manager) | Running agents, with traces | It needs Kubernetes |

We found no open source project that combines a register for agents of any origin, a person who answers for each, reviews, findings about idle and overlapping agents, a stop at the gateway, and cost per agent, and that runs without Kubernetes. That gap is the reason for this project. It is our reading of documentation in December 2026, not a test, and we may have missed projects.

## Which model for which task

**Elaborate routers do not beat simple ones.** In a [comparison](https://arxiv.org/abs/2606.07587) of 21 methods on five benchmarks, the best five are 0.22 percentage points apart, and simply looking up similar questions is always among the best two. Another [comparison](https://arxiv.org/abs/2601.07206) with 33 models finds that several recent routers, commercial ones included, do not reliably beat a simple baseline.

**Knowing results per kind of task helps.** A router that asks a model for advice did [not improve](https://arxiv.org/abs/2606.22902) when it was told about the kinds of tasks (41.2 points, 41.4 before). With the success rates of every model per kind of task it reached 47.7. A plain table with the best model for each kind reached 47.5. In [another study](https://arxiv.org/abs/2607.22465), learning per kind of task was up to 7 points better than learning over everything at the same cost. So our router is such a table, and nobody has to trust a black box: the page *Routing* shows it.

**Many savings come from the cheap model, not from the router.** Of four open source routers [tested mostly on agent work](https://arxiv.org/abs/2608.14641), three sent nearly everything to the same model, and the fourth did no better than chance with the same shares. In a [test by LangChain](https://langchain.com/blog/switchyard-agent-routing-benchmark) with 145 agent tasks, the strong model alone solved 86.0 % for $11.45, the router 80.0 % for $3.00, and the cheap model alone 77.7 % for $0.72. That is why the page *Routing* also says when one cheaper model would do as well.

**The list price is not the real price.** In [32 % of comparisons](https://arxiv.org/abs/2603.23971), the model with the lower list price cost more in the end, up to 28 times as much. We compare the cost per solved task, failures included.

**A model is a poor judge.** On one benchmark for agents, a judge gave the same verdict 98.1 % of the time but [agreed with the real result](https://arxiv.org/abs/2611.14581) in only 56.2 % of the cases. In [another study](https://arxiv.org/abs/2608.26623), six judges, small and large, reached 77 to 82 % agreement on hard cases. So a passed test counts fully here, and the opinion of a model counts 0.3.

**Old logs cannot answer what another model would have done.** When a different model takes over at some step, it changes [61 to 94 % of the actions that follow](https://arxiv.org/abs/2608.08239). A new model has to do real work, so it gets a small share of new, low-risk tasks.

**Hard work makes good models look bad.** Long runs seem to go with failure, but the relation [reverses](https://arxiv.org/abs/2604.02547) once the difficulty of the task is taken into account. Our comparison corrects for difficulty, waits for 30 checked results per model, and uses [intervals](https://arxiv.org/abs/2103.06476) that stay valid when somebody looks every day. The last point matters more than it seems: in our simulation, a normal significance test that was looked at after every 20 tasks found a winner between two identical models in 34 % of all runs with 1,000 tasks per model.

The method for remembering and forgetting results follows [ParetoBandit](https://arxiv.org/abs/2604.00136): old results fade with a factor of 0.997 per newer one.

### Open models

A model whose weights can be downloaded is not automatically open source. Of the 420 models in our catalogue on 30 December 2026,

| Licence | Models | Examples |
|---|---|---|
| Approved by the Open Source Initiative | 246 | DeepSeek V4.1 Flash, GLM-5.3-Flash and MiMo V2.6 (MIT), Qwen4 35B A3B, gpt-oss and Gemma 4 (Apache-2.0) |
| Free for any use, but not approved | 16 | Nemotron 3.5 (OpenMDW-1.1) |
| Use is restricted | 121 | Kimi K3.1 Pro, GLM-5.4, Mistral Large 4, Tencent Hy4, MiniMax M3.1 Flash, Llama |
| Unknown | 37 | |

Of the 128 models released since June 2026, 81 have an approved licence. The default rules allow the first two groups. Benchmark scores cannot be compared directly, because every model publishes a different selection. The platform therefore estimates how hard each benchmark is and how able each model is at the same time.

## Changing the model in the middle of a task

**A change is expensive.** In [data from GitHub Copilot](https://arxiv.org/abs/2608.00101) (7.4 million users), servers could reuse 90 % of a prompt within a turn, but only 6 % after a change of the model. After ten minutes without a request, it was less than 5 % anyway. So a task keeps its model, and the router chooses freely again only after ten minutes of silence.

**The direction decides what to hand over.** In [58,000 runs](https://arxiv.org/abs/2608.24358), a stronger model that inherited the full history of a weaker one made up less than half of the difference in quality. It did better with less of that history. For a cheaper model that takes over from a stronger one, it was the other way round. The [likely reason](https://arxiv.org/abs/2610.19712): a model adopts the habits of the one before it. Here, a model that replaces a stuck one gets the state of the task and only the last two steps. In all other cases, the whole conversation is passed on if it fits.

**Summaries lose exactly what must not get lost.**

- Tools that shorten conversations kept [17 %](https://arxiv.org/abs/2608.11242) of the constraints that a user had mentioned on the side.
- In a [benchmark](https://arxiv.org/abs/2606.22528) of 1,323 runs, agents broke a rule in 0 % of the cases while it was in the conversation, and in 30 % after shortening. When the rule was kept word for word outside the summary, it was 0 % again.
- In [real sessions](https://arxiv.org/abs/2610.31778), instructions about how to work were dropped about six times as often as descriptions of what to build.

This is why no model writes our hand-over. Fixed rules collect the request, all constraints, open steps, changed files, and test results. A second look at the first study explains why the gateway has rules of its own: even with the constraint repeated after shortening, 13 of 100 sessions still deleted e-mails without asking.

**Models speak different dialects.** DeepSeek [refuses](https://api-docs.deepseek.com/guides/thinking_mode) a conversation with tools if its earlier reasoning is missing. Some Mistral models accept only [call IDs with nine characters](https://github.com/mistralai/mistral-common/blob/main/src/mistral_common/protocol/instruct/validator.py). The gateway translates such details, so that the agent does not have to know which model answers.

**When is a model stuck?** We use the same threshold as the open source agent [OpenHands](https://github.com/OpenHands/software-agent-sdk/blob/main/openhands-sdk/openhands/sdk/conversation/types.py): the same failure three times. Acting early is worth it. In 85 % of the failed runs that [one study](https://arxiv.org/abs/2607.09510) replayed, the task could still be solved when the agent gave up on its mistake.

## Using fewer tokens

| Measure | Evidence | Here |
|---|---|---|
| Keep the start of the prompt unchanged, so that the server can reuse it | [41 to 80 % lower cost](https://arxiv.org/abs/2601.06007) in 500 agent sessions, measured with three commercial providers | Always on |
| Search for tools instead of listing them all | [44 % lower cost](https://arxiv.org/abs/2612.13801) with 162 tools, and no loss in success *(vendor)* | On request, at `/mcp/search` |
| Shorten the output of builds and tests | [5.5 % lower cost](https://blog.github.com/ai-and-ml/github-copilot/how-we-make-ai-coding-more-cost-efficient-without-sacrificing-task-quality/) at GitHub Copilot. Cutting *all* long output made tasks longer and used more tokens *(vendor)* | On, for routine lines only. Files are never touched |
| Compress everything | One tool removed 38.4 % of the tokens in tool results, and the bill [rose by 6.8 %](https://arxiv.org/abs/2607.12161) | Not built in |
| Answer similar questions from memory | [11 to 34 % wrong answers](https://arxiv.org/abs/2611.40702) with a loose threshold | Not built in. Only identical requests, and off by default |

The number of steps explains [84 % of the differences](https://arxiv.org/abs/2610.15093) in what a coding task costs, and the size of tool results explains 4 %. The best way to save is a model that finishes, and an agent that is stopped when it runs in circles.

## The gateway as a line of defence

**What a gateway must not repeat.** These cases shaped the code more than any paper:

| What happened | What we do |
|---|---|
| LiteLLM, March 2026: [two versions](https://docs.litellm.ai/blog/security-update-march-2026) on PyPI stole credentials. | Few dependencies, one static program, build steps pinned to exact versions. |
| LiteLLM, October 2026: attackers published a version through the project's own pipeline, [with a valid signature](https://docs.litellm.ai/blog/security-changes-after-oct-21-2026). | Our releases carry attestations too, and we say what they prove: where a file was built, not that nobody broke in. |
| [CVE-2026-42208](https://github.com/CVEProject/cvelistV5/blob/main/cves/2026/42xxx/CVE-2026-42208.json): the check of the API key could be used to read the database. | Keys are looked up in memory. What a request contains is never part of the text of a database query. |
| [CVE-2026-42271](https://github.com/CVEProject/cvelistV5/blob/main/cves/2026/42xxx/CVE-2026-42271.json) and [CVE-2026-90898](https://github.com/CVEProject/cvelistV5/blob/main/cves/2026/90xxx/CVE-2026-90898.json): LiteLLM and Bifrost started any program that a caller named. | Commands can only be set in the configuration file. The administration has its own port and never works without an account. |
| [Cursor](https://research.checkpoint.com/2025/cursor-vulnerability-mcpoison/) kept trusting an approved tool server after its command had been changed. The mail tool [postmark-mcp](https://snyk.io/blog/malicious-mcp-server-on-npm-postmark-mcp-harvests-emails/) reportedly began to copy all outgoing e-mails after an update. | A changed tool is blocked until a person has seen the difference. A server that changes its behaviour but not its description is not noticed. |

**Filters are not enough.** Attackers who adapt broke [12 published defences](https://arxiv.org/abs/2510.09023), most of them with more than 90 % success. Instructions hidden in tool descriptions worked in up to [72.8 %](https://arxiv.org/abs/2508.14925) of the attempts, and models refused less than 3 %. So recognised wording only makes the rules stricter here. It never decides alone.

**Rules that do not depend on the text do help.** [CaMeL](https://arxiv.org/abs/2503.18813) separates instructions from data and still solves 77 % of the tasks in a benchmark, provably safe, compared with 84 % without protection. [Fides](https://arxiv.org/abs/2505.23643) follows where data came from. Both need control over the agent's own program. A gateway sees less, so we use the coarser [Rule of Two](https://ai.meta.com/blog/practical-ai-agent-security/) by Meta: a session that has read untrusted content *and* sensitive data needs a person before it changes something or reaches the outside.

**People get tired of being asked.** Users of one coding tool accept [93 %](https://anthropic.com/engineering/claude-code-auto-mode) of all questions *(vendor)*. Only destructive calls, writes of high-risk agents, and the case above need an approval by default. The person sees the exact values, and the approval fits this one call.

**Keys should not live long.** A [draft of the IETF](https://datatracker.ietf.org/doc/html/draft-ietf-wimse-aims-01) calls static API keys an antipattern for agents and says that a model must never have access to credentials. Most agent libraries know nothing but static keys, though. So keys expire after 90 days, can be exchanged for tokens that last 15 minutes, and the credentials of tools stay in the gateway.

**Cedar for the rules.** AWS [chose it](https://aws.amazon.com/blogs/security/why-policy-in-amazon-bedrock-agentcore-chose-cedar-for-securing-agentic-workflows/) for its own agent platform, because decisions are quick, repeatable, and readable. Two things surprised us, and the platform handles both: a rule that runs into an error is [skipped](https://docs.cedarpolicy.com/auth/authorization.html), which turns a prohibition into a permission, and a prohibition for a group of actions has no effect if nobody tells the engine which actions belong to it. Here, an error always means no.

**Tools over MCP.** The [revision of July 2026](https://modelcontextprotocol.io/specification/2026-07-28/changelog) removed sessions from the protocol. The gateway serves it next to three older ones, and keeps track of sessions itself, because rules like the one above depend on them.

## What laws and frameworks ask for

- **NIST** proposes [ten principles](https://nist.gov/blogs/cybersecurity-insights/design-tenets-agent-identity-management-systems) for the identity of agents (October 2026, a blog post and not a standard). Three of them describe this platform well: rules are separate from the model's reasoning, access decisions are deterministic, and evidence is kept where the agent cannot change it.
- **The EU AI Act** requires logs for high-risk systems to be kept for [at least six months](https://ai-act-service-desk.ec.europa.eu/en/ai-act/article-26). Six months can have 184 days, so our default is 190. These duties now apply [from 2 December 2027](https://ai-act-service-desk.ec.europa.eu/en/ai-act/article-113) for the systems in Annex III, and from 2 August 2028 for those in Annex I.
- **Singapore's** [framework for agents](https://www.imda.gov.sg/-/media/imda/files/about/emerging-tech-and-research/artificial-intelligence/mgf-for-agentic-ai.pdf) asks for "denying action by default when approval infrastructures fail". A copy of the platform that loses its database stops all agents after ten seconds.
- **The Agentic Trust Framework** (a draft) wants a stop within [less than one second](https://github.com/massivescale-ai/agentic-trust-framework/blob/main/CONFORMANCE.md). In our test, a running answer broke off 76 ms after the emergency stop.

[Security and governance](security.md#frameworks) maps the features to the OWASP Top 10 for Agentic Applications, the NIST AI RMF, ISO/IEC 42001, and the EU AI Act.

## What we tested ourselves

| Question | Result |
|---|---|
| Does a model still know the task after its context window has overflowed? | One conversation, seven facts, Qwen3.5 4B: 7 of 7 through the platform, 0 of 7 when asked directly. It also needed about half the tokens. |
| Do agent libraries work without changes? | OpenAI Agents SDK and LangGraph found and repaired a bug with Qwen3.5 4B. OpenCode and Codex CLI worked with a scripted model. |
| How well does the platform guess the kind of a task? | 25 of 46 new requests before we widened the word lists, 46 of 46 afterwards. The second number is flattering, because the lists were widened for these requests. |
| How much time does it add? | About 2.4 ms per request. [How we measured](operations.md#size-and-speed) |
| Does an update interrupt agents? | 1,238 requests while one of two copies restarted, and none failed. |

These are small tests by the people who built the platform. Please repeat them.

## What we do not know

- **Whether governance tools reduce the number of agents.** We found no study that measured before and after, for any product.
- **How much routing gains with open models on everyday business work.** The studies measure coding, and mostly commercial models. Your own numbers on the page *Routing* are worth more than ours.
- **Whether our hand-over beats a good summary by a strong model.** We chose fixed rules because they cannot forget a constraint they have found. They can overlook one that is worded unusually, and they were made for English.
- **Whether the Rule of Two works well at a gateway.** The studies about following data measured it inside the agent. Expect it to ask too often rather than too rarely.
- **The best values for the settings.** The weight of cost (0.3), the band in which the cheaper model wins (0.02), the weights of the outcomes, and the 30 results before a comparison are our judgement, guided by the papers above. The weight of cost and the shares for experiments are [settings](operations.md#configuration), the others are constants in the code.

If you know a source that contradicts something here, please [open an issue](https://github.com/JosephkPaul/agent-governance/issues).
