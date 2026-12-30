package sprawl

import (
	"bytes"
	"cmp"
	json "encoding/json/v2"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// frameworks maps the names of packages to what they are used for. Agent
// frameworks come before plain client libraries, because the first one that is
// found names the project.
var frameworks = []struct {
	label    string
	packages []string
}{
	{"LangGraph", []string{"langgraph", "@langchain/langgraph"}},
	{"CrewAI", []string{"crewai"}},
	{"AutoGen", []string{"autogen", "pyautogen", "ag2", "autogen_agentchat", "autogen-agentchat", "AutoGen.Core"}},
	{"Microsoft Agent Framework", []string{"agent_framework", "agent-framework", "Microsoft.Agents.AI"}},
	{"Semantic Kernel", []string{"semantic_kernel", "semantic-kernel", "Microsoft.SemanticKernel"}},
	{"OpenAI Agents SDK", []string{"openai-agents", "@openai/agents"}},
	{"Claude Agent SDK", []string{"claude_agent_sdk", "claude-agent-sdk", "@anthropic-ai/claude-agent-sdk"}},
	{"Google ADK", []string{"google.adk", "google-adk", "@google/adk", "google.golang.org/adk", "com.google.adk"}},
	{"Strands Agents", []string{"strands", "strands-agents", "@strands-agents/sdk"}},
	{"Pydantic AI", []string{"pydantic_ai", "pydantic-ai", "pydantic-ai-slim"}},
	{"smolagents", []string{"smolagents"}},
	{"Agno", []string{"agno"}},
	{"Mastra", []string{"@mastra/core"}},
	{"LlamaIndex", []string{"llama_index", "llama-index", "llama-index-core", "llamaindex"}},
	{"Haystack", []string{"haystack", "haystack-ai"}},
	{"DSPy", []string{"dspy", "dspy-ai"}},
	{"Letta", []string{"letta", "letta-client"}},
	{"CAMEL", []string{"camel-ai"}},
	{"Browser Use", []string{"browser_use", "browser-use"}},
	{"LangChain", []string{"langchain", "langchain-core", "langchain_core", "@langchain/core", "github.com/tmc/langchaingo", "dev.langchain4j"}},
	{"Spring AI", []string{"org.springframework.ai"}},
	{"Eino", []string{"github.com/cloudwego/eino"}},
	{"Rig", []string{"rig-core"}},
	{"Vercel AI SDK", []string{"ai", "@ai-sdk/openai", "@ai-sdk/anthropic", "@ai-sdk/openai-compatible"}},
	{"MCP server or client", []string{"mcp", "fastmcp", "@modelcontextprotocol/sdk", "@modelcontextprotocol/server", "@modelcontextprotocol/client", "github.com/modelcontextprotocol/go-sdk", "github.com/mark3labs/mcp-go"}},
	{"LiteLLM", []string{"litellm"}},
	{"OpenAI client", []string{"openai", "github.com/openai/openai-go", "github.com/sashabaranov/go-openai", "com.openai"}},
	{"Anthropic client", []string{"anthropic", "@anthropic-ai/sdk", "github.com/anthropics/anthropic-sdk-go", "com.anthropic"}},
	{"Ollama client", []string{"ollama"}},
}

// hosted are the addresses of model services. A program that contains one can
// reach a model without passing through the gateway.
var hosted = regexp.MustCompile(`\b(?:api\.openai\.com|api\.anthropic\.com|generativelanguage\.googleapis\.com|openrouter\.ai/api|api\.mistral\.ai|api\.groq\.com|api\.together\.xyz|` +
	`api\.fireworks\.ai|api\.deepseek\.com|api\.x\.ai|api\.cohere\.com|[\w-]+\.openai\.azure\.com|bedrock-runtime\.[\w-]+\.amazonaws\.com|router\.huggingface\.co)\b`)

// configurations are files that define an agent or give one tools.
var configurations = []struct{ pattern, what string }{
	{".mcp.json", "MCP servers"},
	{"mcp.json", "MCP servers"},
	{"claude_desktop_config.json", "MCP servers"},
	{"langgraph.json", "LangGraph deployment"},
	{"agent-card.json", "A2A agent card"},
	{"agent.json", "A2A agent card"},
	{".claude/agents/*.md", "Claude Code agent"},
	{".github/agents/*.md", "Copilot agent"},
	{".opencode/agent/*.md", "OpenCode agent"},
	{".codex/config.toml", "Codex configuration"},
}

var (
	manifests    = []string{"pyproject.toml", "requirements.txt", "setup.py", "Pipfile", "environment.yml", "package.json", "go.mod", "pom.xml", "build.gradle", "build.gradle.kts", "Cargo.toml"}
	sourceSuffix = []string{".py", ".ipynb", ".js", ".mjs", ".ts", ".tsx", ".jsx", ".go", ".java", ".kt", ".cs", ".csproj", ".rs", ".rb", ".php", ".yaml", ".yml", ".toml", ".json", ".sh", ".cfg", ".ini"}
	skipped      = []string{"node_modules", "vendor", "venv", "dist", "build", "target", "__pycache__", "site-packages", "testdata"}
	importRE     = regexp.MustCompile(`(?m)^(?:\s|")*(?:from|import)\s+([A-Za-z_][\w.]*)`)
	packageRE    = regexp.MustCompile(`[@A-Za-z][\w@./-]*`)
)

const maxScanned = 1 << 20

type project struct {
	labels, files, services, servers, settings []string
}

// Scan searches a directory for programs that use models or tools, one
// sighting for each project in it. It reports names and places only, never the
// content of a file.
func Scan(root string) ([]Sighting, error) {
	dir, err := os.OpenRoot(root) // a link in a repository cannot lead outside
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	files := dir.FS()
	projects := make(map[string]*project) // by directory
	homes := make(map[string]bool)        // directories with a manifest
	type hit struct{ dir, file, kind, value string }
	var hits []hit
	err = fs.WalkDir(files, ".", func(rel string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // unreadable, for example another user's directory
		}
		base := d.Name()
		if d.IsDir() {
			hidden := strings.HasPrefix(base, ".") && !slices.Contains([]string{".claude", ".github", ".cursor", ".vscode", ".opencode", ".codex", ".well-known"}, base)
			if rel != "." && (hidden || slices.Contains(skipped, base)) {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		dir := path.Dir(rel)
		manifest := slices.Contains(manifests, base) || strings.HasSuffix(base, ".csproj") || strings.HasPrefix(base, "requirements") && strings.HasSuffix(base, ".txt")
		if manifest {
			homes[dir] = true
		}
		isConfig := false
		for _, c := range configurations {
			if ok, _ := path.Match(c.pattern, rel); ok || base == c.pattern || strings.Contains(c.pattern, "/") && matchEnd(c.pattern, rel) {
				hits, isConfig = append(hits, hit{dir, rel, "setting", c.what}), true
				break
			}
		}
		if !manifest && !isConfig && !strings.HasPrefix(base, ".env") && !slices.Contains(sourceSuffix, path.Ext(base)) {
			return nil
		}
		if info, err := d.Info(); err != nil || info.Size() > maxScanned {
			return nil //nolint:nilerr // a file that cannot be read tells nothing
		}
		text, err := fs.ReadFile(files, rel)
		if err != nil || bytes.IndexByte(text[:min(len(text), 1000)], 0) >= 0 {
			return nil //nolint:nilerr // the same, or a binary file
		}
		for _, label := range labelsIn(base, text, manifest) {
			hits = append(hits, hit{dir, rel, "framework", label})
		}
		for _, service := range hosted.FindAll(text, 20) {
			hits = append(hits, hit{dir, rel, "service", string(service)})
		}
		if isConfig {
			for _, server := range serversIn(text) {
				hits = append(hits, hit{dir, rel, "server", server})
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, h := range hits {
		home := h.dir
		for home != "." && !homes[home] {
			home = path.Dir(home)
		}
		p := projects[home]
		if p == nil {
			p = new(project)
			projects[home] = p
		}
		add := func(list *[]string, v string) {
			if !slices.Contains(*list, v) && len(*list) < 50 {
				*list = append(*list, v)
			}
		}
		add(&p.files, h.file)
		switch h.kind {
		case "framework":
			add(&p.labels, h.value)
		case "service":
			add(&p.services, h.value)
		case "server":
			add(&p.servers, h.value)
		case "setting":
			add(&p.settings, h.value)
		}
	}
	name, origin := repository(root, files)
	out := []Sighting{}
	for home, p := range projects {
		s := Sighting{Source: Repository, Name: path.Base(home), Location: path.Join(origin, home)}
		if home == "." {
			s.Name, s.Location = name, origin
		}
		slices.SortStableFunc(p.labels, func(a, b string) int { return cmp.Compare(rank(a), rank(b)) })
		if len(p.labels) > 0 {
			s.Framework = p.labels[0]
		} else if len(p.settings) > 0 {
			s.Framework = p.settings[0]
		}
		s.Evidence = map[string]any{"files": p.files}
		for key, list := range map[string][]string{"frameworks": p.labels, "hosted_services": p.services, "mcp_servers": p.servers, "settings": p.settings} {
			if len(list) > 0 {
				s.Evidence[key] = list
			}
		}
		out = append(out, s)
	}
	slices.SortFunc(out, func(a, b Sighting) int { return cmp.Compare(a.Location, b.Location) })
	return out, nil
}

// matchEnd reports whether the end of a path matches a pattern of the same
// depth.
func matchEnd(pattern, name string) bool {
	parts, depth := strings.Split(name, "/"), strings.Count(pattern, "/")+1
	if len(parts) < depth {
		return false
	}
	ok, _ := path.Match(pattern, strings.Join(parts[len(parts)-depth:], "/"))
	return ok
}

func rank(label string) int {
	for i, f := range frameworks {
		if f.label == label {
			return i
		}
	}
	return len(frameworks)
}

var labelOf = func() map[string]string {
	m := make(map[string]string)
	for _, f := range frameworks {
		for _, p := range f.packages {
			m[p] = f.label
		}
	}
	return m
}()

// labelsIn returns the frameworks that a file uses: the dependencies in a
// manifest, and the imports in Python code, which often has no manifest.
func labelsIn(base string, text []byte, manifest bool) []string {
	var out []string
	add := func(name string) {
		if label := labelOf[name]; label != "" && !slices.Contains(out, label) {
			out = append(out, label)
		}
	}
	switch {
	case base == "package.json":
		var p struct {
			Dependencies map[string]string `json:"dependencies"`
			Dev          map[string]string `json:"devDependencies"`
		}
		_ = json.Unmarshal(text, &p)
		for _, list := range []map[string]string{p.Dependencies, p.Dev} {
			for name := range list {
				add(name)
			}
		}
		slices.Sort(out)
	case manifest:
		for _, word := range packageRE.FindAll(text, -1) {
			if name := strings.Trim(string(word), ".-/"); name != "ai" && name != "mcp" || strings.HasPrefix(base, "requirements") {
				add(name)
				// A Go module may be imported by the path of a package or with
				// a major version at its end.
				for name != "." && strings.Count(name, "/") > 1 {
					name = path.Dir(name)
					add(name)
				}
			}
		}
		if bytes.Contains(text, []byte(`"mcp`)) {
			add("mcp")
		}
	case strings.HasSuffix(base, ".py") || strings.HasSuffix(base, ".ipynb"):
		for _, m := range importRE.FindAllSubmatch(text, -1) {
			module := string(m[1])
			top, _, _ := strings.Cut(module, ".")
			if add(top); strings.HasPrefix(module, "google.adk") {
				add("google.adk")
			}
		}
	}
	return out
}

// serversIn returns the names of the MCP servers in a configuration file.
func serversIn(text []byte) []string {
	var c struct {
		Servers map[string]any `json:"mcpServers"`
		Other   map[string]any `json:"servers"`
	}
	if json.Unmarshal(text, &c) != nil {
		return nil
	}
	var out []string
	for _, list := range []map[string]any{c.Servers, c.Other} {
		for name := range list {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

var originRE = regexp.MustCompile(`(?s)\[remote "origin"\][^\[]*?url\s*=\s*(\S+)`)

// repository returns the name of a directory and where it comes from. The
// address of a Git remote can contain a password, which is left out.
func repository(root string, files fs.FS) (name, origin string) {
	abs, err := filepath.Abs(root)
	if err != nil {
		abs = root
	}
	name = filepath.Base(abs)
	origin = name
	config, err := fs.ReadFile(files, ".git/config")
	if err != nil {
		return name, origin
	}
	m := originRE.FindSubmatch(config)
	if m == nil {
		return name, origin
	}
	remote := strings.TrimSuffix(string(m[1]), ".git")
	if u, err := url.Parse(remote); err == nil && u.Host != "" {
		origin = u.Host + u.Path
	} else if _, after, ok := strings.Cut(remote, "@"); ok { // git@host:owner/name
		origin = strings.Replace(after, ":", "/", 1)
	}
	return path.Base(origin), origin
}
