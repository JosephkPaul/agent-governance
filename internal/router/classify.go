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

// signal is a pattern that speaks for a task type. Some patterns mean much more
// when the request is about code: "review" can be about a hotel.
type signal struct {
	task         string
	weight, code float64 // without and with a context of code
	pattern      *regexp.Regexp
}

func words(task string, weight, code float64, alternatives string) signal {
	return signal{task, weight, code, regexp.MustCompile(`(?i)\b(?:` + alternatives + `)\b`)}
}

// orders matches verbs only where they give an order, such as at the start of
// a sentence.
func orders(task string, weight, code float64, verbs string) signal {
	return signal{task, weight, code, regexp.MustCompile(`(?im)(?:^|[.!?:;,]\s+|\b(?:please|and|then|you|to|must|should|let's)\s+)(?:` + verbs + `)\b`)}
}

var userSignals = []signal{
	words(CodeDebug, 0.75, 2.25, `fail(?:s|ed|ing|ures?)?|crash\w*|broken?|errors?|exceptions?|panics?|hangs?|time[sd]? ?outs?|bugs?|buggy|regressions?|segfaults?|oom|memory leaks?|stack ?traces?|(?:not|never) work(?:s|ing)?|doesn't work|stopped working|is red|slow|deadlocks?|flaky|root cause|debug\w*|reproduce|(?:returns?|is|are) (?:null|nil|undefined|empty|wrong)|blank|unexpected\w*|nothing happens|no output|permission denied|not found|cannot|can\'t|unable to|exits? with|already (?:allocated|in use|exists)|going on|goes wrong`),
	{CodeDebug, 2.5, 2.5, regexp.MustCompile(`\b[A-Z]\w+(?:Error|Exception)\b|\bE[A-Z]{5,}\b|(?i)nil pointer|null pointer|undefined is not`)},
	orders(CodeDebug, 0.5, 1.5, `fix(?:es|ing)?|repair|investigate|track down|find (?:out why|the (?:cause|bug|problem))`),
	words(CodeReview, 0.25, 2.75, `(?:code )?reviews?|reviewing|audit|assess|evaluate|quality|correct|cleaner|better|improvements?|problems|feedback|look (?:at|over)|check|point out|walk me through|explain\w*|understand|how .{0,60} works?|what .{0,40} does`),
	orders(CodeReview, 0, 1, `review|audit|assess|check|look (?:at|over)|explain`),
	orders(CodeEdit, 0.25, 2, `add|implement|create|write|make|update|convert|build|extend|refactor|rename|migrate|replace|remove|port|change|support|integrate|upgrade|introduce|fix|generate|let users|move|split|store|rewrite`),
	words(CodeEdit, 0.5, 1.5, `implement|refactor|endpoint|web ?page|website|script|--[a-z][\w-]+ flag`),
	words(WebResearch, 1.75, 0.75, `research|(?:on|search|check|browse) (?:the )?(?:web|internet)|online|sources|articles|papers|latest|recent|news|today|look up|look for|vendors?|competitors?|links|background on|gather|recommend|what (?:happened|are people)`),
	words(DataAnalysis, 1.75, 0.75, `sql|query|dataset|data ?frame|csv|spreadsheet|pivot|aggregate\w*|correlat\w+|outliers?|median|averages?|percentiles?|histogram|charts?|plot|metrics?|rates?|revenue|churn|kpis?|per (?:country|region|month|week|day|customer|segment|user|product|endpoint)|how many|trends?|seasonal\w*|analy[sz]e|calculate|compute|the numbers`),
	words(Documents, 1.75, 0.75, `extract\w*|transcribe|handwrit\w+|ocr|scanned|agreement|which of (?:these|the following)|receipts?|invoices?|contracts?|pdfs?|forms?|fill (?:in|out)|classify|categori[sz]e|category|tag|label|redact|clauses?|structured (?:data|output)|(?:pull|get) .{0,60} (?:out of|from)|attached (?:document|file)|json`),
	words(Writing, 2, 1.5, `summari[sz]e|summary|proofread|rewrite|rephrase|paraphrase|translate|shorten|grammar|compose|draft|condense|rework|easier to read|subject lines?|stor(?:y|ies)|blog ?post|newsletter|release notes|cover letter|press release|speech|essay|headline|slogan|tone|wording|paragraph|sounds?|tl;?dr`),
	orders(Writing, 1.5, 0, `(?:write|turn .{0,40} into) (?:a |an |the |me |us )?(?:\w+ )?(?:email|letter|post|article|report|story|text|reply|answer|description|poem)`),
	words(Planning, 2, 1.5, `plans?|strategy|roadmap|milestones?|phases|approach|pros and cons|trade-?offs?|architect\w*|design (?:a|an|the)|schema|outline|break .{0,60} down|think (?:about|through)|lay out|risks|propos\w+|concept|(?:how|which .{0,40}|what .{0,40}) should (?:we|i)|prepare for|week by week|day by day|prove|proof|derive`),
	orders(ToolAction, 1.75, 0, `create|send|book|schedule|cancel|refund|reset|move|approve|reject|assign|notify|restart|deploy|close|reopen|invite|order|pay|delete|archive|register|remind|mark|turn (?:on|off)|(?:give|grant|revoke) .{0,40} access|put .{0,40} calendar|add .{0,40} to the (?:ticket|calendar|crm|list)`),
	words(ToolAction, 0.75, 0.25, `tickets?|meeting|calendar|orders?|password|customer|request|reminder|server|user`),
}

// question matches requests that ask instead of ordering something.
var question = regexp.MustCompile(`(?i)^\W*(?:what|who|whom|whose|when|where|which|how|why|is|are|was|were|do|does|did|can|could|should|will|explain|tell me)\b|\?\s*$`)

var structureSignals = []signal{
	{CodeDebug, 2, 2, regexp.MustCompile(`Traceback \(most recent call last\)|(?m)^\s+at [\w.$<>]+\(|panic: |error\[E\d+\]|FAILED|AssertionError|npm ERR!`)},
	{CodeReview, 1, 1, regexp.MustCompile(`(?m)^diff --git |^@@ -\d+`)},
	{CodeEdit, 1, 1, regexp.MustCompile("(?s)```\\w*\\n.*```")},
	{DataAnalysis, 1.5, 1.5, regexp.MustCompile(`(?i)\bselect\b.+\bfrom\b`)},
}

var toolSignals = []signal{
	{CodeEdit, 1.5, 1.5, regexp.MustCompile(`(?i)edit|write_?file|apply_?patch|str_?replace|create_?file`)},
	{CodeDebug, 0.5, 0.5, regexp.MustCompile(`(?i)bash|shell|terminal|run_?(?:tests?|command)|execute|logs?$`)},
	{WebResearch, 2, 2, regexp.MustCompile(`(?i)web|browse|search_?internet|fetch_?(?:url|page)|crawl`)},
	{DataAnalysis, 2, 2, regexp.MustCompile(`(?i)sql|query|dataframe|notebook|python|bigquery|warehouse`)},
	{Documents, 1.5, 1.5, regexp.MustCompile(`(?i)pdf|ocr|document|extract`)},
	{ToolAction, 1.5, 1.5, regexp.MustCompile(`(?i)create|update|send|delete|book|schedule|cancel|deploy|refund|approve|reset|move|restart|post`)},
}

// A request is about code if it says so, contains some, or comes from an agent
// that works on files.
var (
	codeWords = regexp.MustCompile("(?i)\\b(?:code|codebase|function|class|method|module|middleware|component|endpoint|rest api|repo(?:sitory)?|pull requests?|pr ?#?\\d+|merge request|diff|patch|commit|branch|git|scripts?|compil\\w+|unit tests?|test suite|tests|ci|deploy job|npm|pip|cargo|docker\\w*|python|javascript|typescript|golang|react|dependenc\\w+|deprecated|cli|http client|web ?page|website|app returns|button|service)\\b|```|^diff --git")
	codeTools = regexp.MustCompile(`(?i)edit|write_?file|read_?file|apply_?patch|str_?replace|bash|shell|terminal|grep|run_?tests?|diff|git`)
)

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
	code := codeWords.MatchString(user) || slices.ContainsFunc(o.Tools, codeTools.MatchString)
	score := make(map[string]float64)
	vote := func(s signal, times int) {
		weight := s.weight
		if code {
			weight = s.code
		}
		// Repeated words count a little more, but never dominate.
		score[s.task] += weight * (1 + 0.25*float64(times-1))
	}
	for _, s := range userSignals {
		if n := len(s.pattern.FindAllStringIndex(user, 4)); n > 0 {
			vote(s, n)
		}
	}
	for _, s := range structureSignals {
		if s.pattern.MatchString(user) {
			vote(s, 1)
		}
	}
	for _, s := range toolSignals {
		if slices.ContainsFunc(o.Tools, s.pattern.MatchString) {
			vote(s, 1)
		}
	}
	if question.MatchString(user) {
		score[Question]++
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
