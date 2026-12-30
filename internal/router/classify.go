// Package router decides which model works on a task. It classifies the task,
// weighs expected success against cost and latency, learns from outcomes, and
// says when a running session should move to another model.
package router

import (
	"regexp"
	"slices"
	"strings"

	"github.com/JosephkPaul/agent-governance/internal/catalog"
)

// Task types. The list is short on purpose: evidence is collected per type,
// and more types would mean less evidence for each.
const (
	CodeEdit     = "code_edit"
	CodeDebug    = "code_debug"
	CodeReview   = "code_review"
	ToolAction   = "tool_action"
	WebResearch  = "web_research"
	DataAnalysis = "data_analysis"
	Documents    = "documents"
	Writing      = "writing"
	Question     = "question"
	Planning     = "planning"
	Unknown      = "unknown"
)

// Tasks lists every task type.
var Tasks = []string{CodeEdit, CodeDebug, CodeReview, ToolAction, WebResearch, DataAnalysis, Documents, Writing, Question, Planning, Unknown}

// Complexity levels.
const (
	Low    = "low"
	Medium = "medium"
	High   = "high"
)

// skillFor maps a task type to the benchmark group that predicts it best.
var skillFor = map[string]string{
	CodeEdit: catalog.Coding, CodeDebug: catalog.Coding, CodeReview: catalog.Coding, DataAnalysis: catalog.Coding,
	ToolAction: catalog.Agentic, WebResearch: catalog.Agentic, Planning: catalog.Reasoning,
}

// SkillFor returns the benchmark group for a task type.
func SkillFor(task string) string {
	if s := skillFor[task]; s != "" {
		return s
	}
	return catalog.General
}

// Opening is what the classifier sees of a new session.
type Opening struct {
	Declared string // task type named by the client or the agent's registration
	System   string
	User     string
	Tools    []string // names of the tools offered to the model
	JSON     bool     // the client demands structured output
	Tokens   int64    // size of the first prompt
}

// Class is the result of a classification.
type Class struct {
	Task       string `json:"task"`
	Complexity string `json:"complexity"`
	Declared   bool   `json:"declared"`
}

type signal struct {
	task    string
	weight  float64
	pattern *regexp.Regexp
}

func words(task string, weight float64, alternatives string) signal {
	return signal{task, weight, regexp.MustCompile(`(?i)\b(?:` + alternatives + `)`)}
}

var userSignals = []signal{
	words(CodeEdit, 2, `implement|refactor|add (?:a |an |the )?(?:feature|function|method|endpoint|class|component|field|flag)|write (?:a |an |the )?(?:function|class|script|program|unit tests?|component)|rename|migrate|port (?:it|this) to`),
	words(CodeDebug, 2.5, `debug|fix(?:es|ing)? (?:the |this |a |my )?(?:\w+ )?(?:bug|error|test|build|crash|issue|failure)|stack ?trace|traceback|failing tests?|why does (?:it|this) (?:fail|crash)|segfault|exception`),
	words(CodeReview, 2, `review (?:this|the|my) (?:code|pr|pull request|diff|change)|explain (?:this|the) (?:code|function|class|repo|codebase)|code review|what does this (?:code|function|class)`),
	words(WebResearch, 2, `research|search (?:the )?(?:web|internet|online)|find (?:sources|articles|papers|out)|latest news|look up|compare (?:vendors|products|prices)|browse`),
	words(DataAnalysis, 2, `sql|query|dataset|data ?frame|csv|spreadsheet|pivot|aggregate|correlat\w+|regression|chart|plot|metrics?|average|median`),
	words(Documents, 2, `extract|parse|convert|invoice|contract|pdf|receipt|ocr|fill (?:in|out)|classify|label|structured (?:data|output)|redact`),
	words(Writing, 2, `summari[sz]e|summary|draft|rewrite|proofread|translate|write (?:a |an |the )?(?:email|letter|post|article|report|blog|speech|press release|description)|tl;?dr|tone`),
	words(Planning, 2, `plan|design|architect\w*|strategy|roadmap|prove|proof|derive|trade-?offs?|think through|step by step|optimi[sz]e the`),
	words(ToolAction, 1.5, `create (?:a |an |the )?(?:ticket|issue|event|meeting|task|order|record|user)|send (?:a |an |the )?(?:message|email|invite)|schedule|book|update (?:the |a )?(?:ticket|record|status|crm)|deploy|restart|cancel|refund`),
	words(Question, 1, `what|who|when|where|which|how|why|is|are|does|can|explain`),
}

var structureSignals = []signal{
	{CodeDebug, 2, regexp.MustCompile(`Traceback \(most recent call last\)|(?m)^\s+at [\w.$<>]+\(|panic: |error\[E\d+\]|FAILED|AssertionError|npm ERR!`)},
	{CodeReview, 1, regexp.MustCompile(`(?m)^diff --git |^@@ -\d+`)},
	{CodeEdit, 1, regexp.MustCompile("(?s)```\\w*\\n.*```")},
	{DataAnalysis, 1.5, regexp.MustCompile(`(?i)\bselect\b.+\bfrom\b`)},
}

var toolSignals = []signal{
	{CodeEdit, 1.5, regexp.MustCompile(`(?i)edit|write_?file|apply_?patch|str_?replace|create_?file|multi_?edit`)},
	{CodeDebug, 0.5, regexp.MustCompile(`(?i)bash|shell|terminal|run_?(?:tests?|command)|execute`)},
	{WebResearch, 1.5, regexp.MustCompile(`(?i)web|browse|search_?(?:web|internet)|fetch_?(?:url|page)|crawl`)},
	{DataAnalysis, 1.5, regexp.MustCompile(`(?i)sql|query|dataframe|notebook|python|bigquery|warehouse`)},
	{Documents, 1, regexp.MustCompile(`(?i)pdf|ocr|document|extract`)},
	{ToolAction, 1, regexp.MustCompile(`(?i)create|update|send|delete|book|schedule|cancel|deploy|refund|approve`)},
}

var hardWords = regexp.MustCompile(`(?i)\b(?:architect\w*|entire|whole (?:repo|codebase|system)|end[- ]to[- ]end|concurren\w+|distributed|race condition|deadlock|security audit|prove|formal\w*|complex|comprehensive|multi[- ]?step|production[- ]ready|migrat\w+|optimi[sz]\w+)\b`)

// Classify returns the task type and complexity of a new session. A declared
// type wins; otherwise the wording, the structure, and the offered tools vote.
func Classify(o Opening) Class {
	user := clip(o.User, 8000)
	c := Class{Task: Unknown, Complexity: complexity(user, o)}
	if slices.Contains(Tasks, o.Declared) && o.Declared != Unknown {
		c.Task, c.Declared = o.Declared, true
		return c
	}
	score := make(map[string]float64)
	for _, s := range userSignals {
		// Repeated words count a little more, but never dominate.
		if n := len(s.pattern.FindAllStringIndex(user, 4)); n > 0 {
			score[s.task] += s.weight * (1 + 0.25*float64(n-1))
		}
	}
	for _, s := range structureSignals {
		if s.pattern.MatchString(user) {
			score[s.task] += s.weight
		}
	}
	for _, s := range toolSignals {
		if slices.ContainsFunc(o.Tools, s.pattern.MatchString) {
			score[s.task] += s.weight
		}
	}
	if o.JSON {
		score[Documents]++
	}
	best, second := "", ""
	for _, task := range Tasks {
		switch {
		case score[task] > score[best]:
			best, second = task, best
		case score[task] > score[second]:
			second = task
		}
	}
	if score[best] >= 1 && score[best]-score[second] >= 0.25 {
		c.Task = best
	}
	return c
}

func complexity(user string, o Opening) string {
	points := 0
	switch n := len(user); {
	case n > 3000:
		points += 2
	case n > 600:
		points++
	}
	if o.Tokens > 20_000 {
		points++
	}
	if len(o.Tools) > 8 {
		points++
	}
	points += min(2, len(hardWords.FindAllStringIndex(user, 2)))
	if strings.Count(user, "\n- ")+strings.Count(user, "\n* ")+strings.Count(user, "\n1.") > 3 {
		points++
	}
	switch {
	case points >= 3:
		return High
	case points >= 1:
		return Medium
	}
	return Low
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "")
}
