package demo

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/budget"
	"github.com/JosephkPaul/agent-governance/internal/ids"
	"github.com/JosephkPaul/agent-governance/internal/learn"
	"github.com/JosephkPaul/agent-governance/internal/report"
	"github.com/JosephkPaul/agent-governance/internal/router"
	"github.com/JosephkPaul/agent-governance/internal/session"
	"github.com/JosephkPaul/agent-governance/internal/store"
	"github.com/JosephkPaul/agent-governance/internal/trace"
)

// job is something that a demo agent does again and again. "%d" stands for a
// number that differs between runs.
type job struct {
	agent, task string
	perDay      int
	prompt      string
	steps       []step
	answer      string
	broken      bool // the tests fail until a model finds the cause
}

type step struct{ say, tool, args string }

// runOf is one run of a job.
type runOf struct {
	job        *job
	number     int
	difficulty float64 // a model manages the run when its quality is higher
	taken      atomic.Int64
}

// next returns what a model does now. One that does not find the cause of a
// broken build tries one thing after the other.
func (r *runOf) next(model string, broken bool) (step, bool) {
	at := int(r.taken.Add(1)) - 1
	if at < len(r.job.steps) {
		return r.job.steps[at], true
	}
	switch at -= len(r.job.steps); {
	case at%2 == 1:
		return runTests, true
	case !broken:
		return step{}, false
	case r.difficulty < quality[idOf(model)].success[r.job.task]:
		return repair, true
	default:
		return wrongRepairs[at/2%len(wrongRepairs)], true
	}
}

const cure = "if customer.Plan == nil { return nil, ErrNoPlan }"

var (
	runTests     = step{"", "repository__run_tests", `{"id":%d}`}
	repair       = step{"The customer exists, but its plan is nil. I return early in that case.", "repository__push_commit", `{"id":%d,"text":"` + cure + `"}`}
	wrongRepairs = []step{
		{"The customer may be missing. I add a check for that.", "repository__push_commit", `{"id":%d,"text":"if customer == nil { return nil, ErrNoCustomer }"}`},
		{"Then the invoice may have no lines. I add a check for that.", "repository__push_commit", `{"id":%d,"text":"if len(lines) == 0 { return empty, nil }"}`},
	}
)

var jobs = []job{
	{"Support triage", router.ToolAction, 14, "Ticket %d came in: the customer cannot sign in after the last update. Find related tickets, look the customer up, and add a first answer to the ticket.", []step{
		{"I will look for similar tickets first.", "helpdesk__search_tickets", `{"query":"sign in after update"}`},
		{"", "crm__get_customer", `{"id":%d}`},
		{"Now I add the answer.", "helpdesk__update_ticket", `{"id":%d,"text":"This is a known problem of the last update. Please clear the cache and sign in again."}`},
	}, "I added a first answer to ticket %d and linked two related tickets.", false},
	{"Code reviewer", router.CodeReview, 9, "Review pull request %d. Look for bugs, missing tests, and unclear names.", []step{
		{"", "repository__get_diff", `{"id":%d}`}, {"The change looks small. I will run the tests.", "repository__run_tests", `{"id":%d}`},
	}, "Pull request %d is fine except for one thing: a customer without a plan needs a test.", false},
	{"Code reviewer", router.CodeDebug, 5, "The build of pull request %d fails with a nil pointer panic in the test suite. Find the cause and fix the bug. Do not change the tests.", []step{
		{"", "repository__get_diff", `{"id":%d}`}, runTests,
	}, "The build of pull request %d is repaired. The plan of a customer could be nil, and invoice.go did not expect that.", true},
	{"Invoice reader", router.Documents, 7, "Read invoice %d, extract the supplier, the amount, and the due date from the document, and post it to the ledger.", []step{
		{"", "ledger__find_invoice", `{"id":%d}`}, {"", "ledger__post_entry", `{"id":%d,"account":"4930","amount":124000}`},
	}, "Invoice %d was read and posted.", false},
	{"Market researcher", router.WebResearch, 5, "Research on the web what competitors announced this week, compare the sources, and summarise the news. This is report %d.", []step{
		{"", "web__search", `{"query":"agent platform announcement"}`}, {"", "web__fetch", `{"query":"https://vendor-a.example/news"}`}, {"", "web__fetch", `{"query":"https://vendor-b.example/prices"}`},
	}, "Vendor A starts an agent suite in March. Vendor B cut prices by 20 %.", false},
	{"Data analyst", router.DataAnalysis, 6, "Analyse the churn by customer segment for week %d with SQL and explain the largest change in the data.", []step{
		{"", "warehouse__query", `{"query":"select segment, churn from weekly where week = %d"}`}, {"", "warehouse__query", `{"query":"select segment, churn from weekly where week = %d - 1"}`},
	}, "Churn in the starter segment rose from 3.1 % to 4.2 %.", false},
	{"Release notes writer", router.Writing, 4, "Write the release notes for version 2.%d in a friendly tone. Changes: faster search, new export, fewer sign-in problems.", nil,
		"Version 2.%d is here. Search is faster, exports are new, and signing in works more reliably.", false},
}

func fill(text string, n int) string { return strings.ReplaceAll(text, "%d", strconv.Itoa(n)) }

func jsonValue(s string) jsontext.Value { return jsontext.Value(s) }

// hard is the difficulty of a run that only the best model manages.
const hard = .85

// keepBusy lets the agents work until the context ends. It begins with hard
// runs, so that a model that gets stuck and is replaced can be seen at once.
func (w *world) keepBusy(ctx context.Context) {
	w.await(ctx)
	for i := range jobs {
		go func() {
			for difficulty := hard; ctx.Err() == nil; difficulty = rand.Float64() {
				if err := w.work(ctx, &jobs[i], difficulty); err != nil && ctx.Err() == nil {
					w.app.Log.Debug("a demo agent could not finish its task", "agent", jobs[i].agent, "error", err)
				}
				select {
				case <-ctx.Done():
				case <-time.After(time.Duration(4+rand.IntN(20)) * time.Second):
				}
			}
		}()
	}
}

// work does a job once, the way an agent program would: it asks the model,
// calls the tools the model wants, and reports how it went.
func (w *world) work(ctx context.Context, j *job, difficulty float64) error {
	n := 1000 + rand.IntN(9000)
	if j.agent == "Invoice reader" {
		n = 7001 + rand.IntN(4) // few different ones, because each waits for an approval
	}
	run := &runOf{job: j, number: n, difficulty: difficulty}
	first := fill(j.prompt, n)
	w.runs.Store(first, run)
	defer w.runs.Delete(first)
	if j.broken {
		w.broken.Store(n, true)
		defer w.broken.Delete(n)
	}
	name := fmt.Sprintf("%s-%d-%d", slugOf(j.agent), n, time.Now().Unix())
	conversation := []message{{Role: "system", Content: "You are the agent " + j.agent + ". Work step by step and use the tools you have."}, {Role: "user", Content: first}}
	offered := j.offer()
	for range 16 {
		request := map[string]any{"model": "auto", "messages": conversation}
		if len(offered) > 0 {
			request["tools"] = offered
		}
		body, err := json.Marshal(request)
		if err != nil {
			return err
		}
		raw, err := w.post(ctx, "/v1/chat/completions", j.agent, name, body)
		if err != nil {
			return err
		}
		var out struct {
			Choices []struct {
				Message message `json:"message"`
			} `json:"choices"`
		}
		if err := json.Unmarshal(raw, &out); err != nil || len(out.Choices) == 0 {
			return fmt.Errorf("unusable answer: %w", err)
		}
		answer := out.Choices[0].Message
		conversation = append(conversation, answer)
		if len(answer.ToolCalls) == 0 {
			break
		}
		for _, call := range answer.ToolCalls {
			result, err := w.tool(ctx, j.agent, name, call)
			if err != nil {
				return err
			}
			conversation = append(conversation, message{Role: "tool", ToolCallID: call.ID, Content: result})
		}
	}
	return w.report(ctx, run, name)
}

// offer describes the tools of a job to the model.
func (j *job) offer() []map[string]any {
	steps := j.steps
	if j.broken {
		steps = append(slices.Clone(steps), repair)
	}
	var out []map[string]any
	for _, s := range toolServers {
		for _, d := range s.tools {
			name := s.name + "__" + d.name
			if slices.ContainsFunc(steps, func(s step) bool { return s.tool == name }) {
				out = append(out, map[string]any{"type": "function", "function": map[string]any{
					"name": name, "description": d.description, "parameters": map[string]any{"type": "object"},
				}})
			}
		}
	}
	return out
}

// report says how a run went. The invented models differ in how often they
// succeed, and the platform has to find that out.
func (w *world) report(ctx context.Context, run *runOf, name string) error {
	s, err := session.Find(ctx, w.app.DB, w.slugs[run.job.agent], name, "")
	if err != nil || s == nil {
		return err
	}
	passed := run.difficulty < quality[s.ModelID].success[run.job.task]
	if run.job.broken {
		_, broken := w.broken.Load(run.number)
		passed = !broken
	}
	body, err := json.Marshal(map[string]any{"session": name, "source": "checks", "passed": passed})
	if err != nil {
		return err
	}
	_, err = w.post(ctx, "/v1/outcomes", run.job.agent, name, body)
	return err
}

// share is how often each model was used in the past. The router used the
// strong models for everything at first and then learned where a cheaper one is
// good enough.
func share(task string, daysAgo int) map[string]float64 {
	early := map[string]float64{"alibaba/qwen3.6-27b": .45, "deepseek/deepseek-v4-pro-0813": .4, "zhipuai/glm-5.3-flash": .1, "openai/gpt-oss-20b": .05}
	late := map[string]float64{"alibaba/qwen3.6-27b": .15, "deepseek/deepseek-v4-pro-0813": .55, "zhipuai/glm-5.3-flash": .2, "openai/gpt-oss-20b": .05, "alibaba/qwen4-35b-a3b": .05}
	switch task {
	case router.ToolAction, router.Documents:
		late = map[string]float64{"openai/gpt-oss-20b": .7, "alibaba/qwen3.6-27b": .15, "deepseek/deepseek-v4-pro-0813": .05, "alibaba/qwen4-35b-a3b": .1}
	case router.Writing:
		late = map[string]float64{"zhipuai/glm-5.3-flash": .75, "openai/gpt-oss-20b": .15, "deepseek/deepseek-v4-pro-0813": .1}
	}
	if task == router.Documents { // confidential data stays on the own server
		early = map[string]float64{"alibaba/qwen3.6-27b": .8, "openai/gpt-oss-20b": .2}
		late = map[string]float64{"openai/gpt-oss-20b": .75, "alibaba/qwen3.6-27b": .15, "alibaba/qwen4-35b-a3b": .1}
	}
	progress := max(0, min(1, 1-float64(daysAgo-8)/20))
	mixed := make(map[string]float64)
	for m, v := range early {
		mixed[m] += v * (1 - progress)
	}
	for m, v := range late {
		mixed[m] += v * progress
	}
	return mixed
}

func pick(shares map[string]float64) string {
	x, last := rand.Float64(), ""
	for m, p := range shares {
		if last = m; x < p {
			return m
		}
		x -= p
	}
	return last
}

type usageRow struct {
	Day     string `db:"day"`
	AgentID string `db:"agent_id"`
	ModelID string `db:"model_id"`
	Task    string `db:"task"`
	report.Totals
}

// history invents the last two months.
func (w *world) history(ctx context.Context) error {
	prices := make(map[string]func(in, cached, out int64) float64)
	for _, d := range w.app.Rules.Now().Deployments {
		p := d.Price.V
		prices[d.ModelID] = func(in, cached, out int64) float64 {
			return (float64(in-cached)*p.In + float64(cached)*p.Cached + float64(out)*p.Out) / 1e6
		}
	}
	usage := make(map[[4]string]*usageRow)
	runs, solved := make(map[[2]string]float64), make(map[[2]string]float64) // by model and task
	var sessions []session.Session
	var outcomes []learn.Outcome
	var spans []trace.Span
	for ago := 59; ago >= 0; ago-- {
		day := today().AddDate(0, 0, -ago)
		busy := 1 - float64(ago)/120 // the use of agents grows
		if wd := day.Weekday(); wd == time.Saturday || wd == time.Sunday {
			busy *= .25
		}
		for _, j := range jobs {
			for range int(3*float64(j.perDay)*busy + rand.Float64()) {
				at := day.Add(time.Duration(6*3600+rand.IntN(12*3600)) * time.Second)
				if time.Since(at) < 5*time.Minute {
					continue // it would end in the future
				}
				model := pick(share(j.task, ago))
				steps := int64(len(j.steps) + 1 + rand.IntN(3))
				in := steps * int64(22_000+rand.IntN(16_000))
				cached, out := in*int64(55+rand.IntN(20))/100, steps*int64(300+rand.IntN(700))
				saved := in * int64(4+rand.IntN(9)) / 100
				cost, value := prices[model](in, cached, out), 0.0
				// Without chance, so that the demo always tells the same story.
				kind := [2]string{model, j.task}
				if runs[kind]++; solved[kind]+.5 < quality[model].success[j.task]*runs[kind] {
					solved[kind]++
					value = 1
				}
				s := session.New(w.slugs[j.agent], ids.New("run"))
				s.Task, s.Complexity, s.ModelID, s.Steps, s.TokensIn, s.TokensCached, s.TokensOut, s.TokensSaved = j.task, router.Medium, model, steps, in, cached, out, saved
				s.CostUSD, s.SavedUSD, s.Outcome, s.OutcomeTier = cost, prices[model](saved, 0, 0), value, learn.Verified
				s.StartedAt, s.LastAt = store.At(at), store.At(at.Add(time.Duration(steps*int64(8+rand.IntN(20)))*time.Second))
				s.Untrusted, s.Sensitive = j.task == router.WebResearch, j.agent == "Invoice reader"
				if ago < 3 {
					spans = append(spans, spansOf(s, j.steps)...)
				}
				if ago < 29 {
					sessions = append(sessions, *s)
					outcomes = append(outcomes, learn.Outcome{
						ID: ids.New("out"), At: s.LastAt, SessionID: s.ID, AgentID: s.AgentID, Task: s.Task, Complexity: s.Complexity, ModelID: model, Tier: learn.Verified,
						Source: "checks", Value: value, Propensity: 1, CostUSD: cost, Steps: steps, DurationMS: s.LastAt.Sub(s.StartedAt.Time).Milliseconds(),
					})
				}
				key := [4]string{day.Format(time.DateOnly), s.AgentID, model, j.task}
				u := usage[key]
				if u == nil {
					u = &usageRow{Day: key[0], AgentID: key[1], ModelID: key[2], Task: key[3]}
					usage[key] = u
				}
				u.Calls, u.ToolCalls = u.Calls+steps, u.ToolCalls+int64(len(j.steps))
				u.TokensIn, u.TokensCached, u.TokensOut, u.TokensSaved = u.TokensIn+in, u.TokensCached+cached, u.TokensOut+out, u.TokensSaved+saved
				u.CostUSD, u.SavedUSD = u.CostUSD+cost, u.SavedUSD+s.SavedUSD
			}
		}
	}
	return w.app.DB.Tx(ctx, func(tx *store.Tx) error {
		rows := make([]usageRow, 0, len(usage))
		for _, u := range usage {
			rows = append(rows, *u)
		}
		if err := store.Insert(ctx, tx, "usage_daily", rows...); err != nil {
			return err
		}
		if err := store.Insert(ctx, tx, "sessions", sessions...); err != nil {
			return err
		}
		if err := store.Insert(ctx, tx, "outcomes", outcomes...); err != nil {
			return err
		}
		if err := store.Insert(ctx, tx, "spans", spans...); err != nil {
			return err
		}
		for _, o := range outcomes {
			if err := router.Observe(ctx, tx, router.Evidence{Task: o.Task, ModelID: o.ModelID, Complexity: o.Complexity, Value: o.Value, Trust: 1}); err != nil {
				return err
			}
		}
		if err := w.spend(ctx, tx, rows); err != nil {
			return err
		}
		return w.age(ctx, tx)
	})
}

// spansOf invents the calls of a session: model and tools take turns.
func spansOf(s *session.Session, steps []step) []trace.Span {
	var out []trace.Span
	at := s.StartedAt.Time
	add := func(span trace.Span, duration time.Duration) {
		span.TraceID, span.SpanID, span.Source, span.Status = strings.ReplaceAll(s.ID, "_", ""), ids.New("spn"), "gateway", trace.OK
		span.SessionID, span.AgentID, span.StartedAt, span.DurationMS = s.ID, s.AgentID, store.At(at), duration.Milliseconds()
		out = append(out, span)
		at = at.Add(duration + 40*time.Millisecond)
	}
	for i := range s.Steps {
		add(trace.Span{
			Kind: trace.Model, Name: "chat " + s.ModelID, ModelID: s.ModelID, FirstMS: int64(200 + rand.IntN(400)),
			TokensIn: s.TokensIn / s.Steps, TokensCached: s.TokensCached / s.Steps, TokensOut: s.TokensOut / s.Steps, CostUSD: s.CostUSD / float64(s.Steps),
		}, time.Duration(2000+rand.IntN(9000))*time.Millisecond)
		if i < int64(len(steps)) {
			add(trace.Span{Kind: trace.Tool, Name: "execute_tool " + steps[i].tool, Tool: steps[i].tool}, time.Duration(80+rand.IntN(1500))*time.Millisecond)
		}
	}
	return out
}

// spend counts the invented history against the budgets.
func (w *world) spend(ctx context.Context, tx *store.Tx, rows []usageRow) error {
	budgets, err := budget.List(ctx, tx)
	if err != nil {
		return err
	}
	for _, b := range budgets {
		start := today()
		if b.Period == budget.Month {
			start = start.AddDate(0, 0, 1-start.Day())
		}
		used := budget.Usage{BudgetID: b.ID, Key: b.ID, PeriodStart: store.At(start)}
		for _, r := range rows {
			team := w.app.Rules.Now().Agents[r.AgentID].Spec.V.Team
			if b.Covers(budget.Subject{Team: team, Agent: r.AgentID}) && r.Day >= start.Format(time.DateOnly) {
				used.UsedUSD += r.CostUSD
				used.UsedTokens += r.TokensIn + r.TokensOut
			}
		}
		if b.Scope == budget.Session {
			continue // counts every session on its own
		}
		if err := store.Insert(ctx, tx, "budget_usage", used); err != nil {
			return err
		}
	}
	return nil
}

// age makes the organisation older than a few seconds.
func (w *world) age(ctx context.Context, tx *store.Tx) error {
	const day = int64(24 * time.Hour / time.Millisecond)
	for query, args := range map[string][]any{
		`UPDATE agents SET created_at = created_at - ?, last_seen_at = 0 WHERE id = ?`:                             {70 * day, w.slugs["Nightly cleanup"]},
		`UPDATE agents SET created_at = created_at - ?, approved_at = approved_at - ? WHERE approval = 'approved'`: {62 * day, 62 * day},
		`UPDATE budgets SET created_at = created_at - ? WHERE scope <> '` + budget.Session + `'`:                   {40 * day},
		`UPDATE agent_keys SET last_used_at = ? WHERE agent_id <> ?`:                                               {time.Now().UnixMilli(), w.slugs["Nightly cleanup"]},
		`UPDATE agent_keys SET expires_at = ? WHERE agent_id = ?`:                                                  {time.Now().UnixMilli() + 5*day, w.slugs["Data analyst"]},
		`UPDATE agents SET last_seen_at = ? WHERE id NOT IN (?, ?)`:                                                {time.Now().UnixMilli(), w.slugs["Nightly cleanup"], w.slugs["Onboarding guide"]},
	} {
		if _, err := tx.Exec(ctx, query, args...); err != nil {
			return err
		}
	}
	return store.Bump(ctx, tx)
}
