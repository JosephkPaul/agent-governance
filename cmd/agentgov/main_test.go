package main

import (
	"bytes"
	json "encoding/json/v2"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/freeport"
)

// TestMain lets the test binary stand in for the program.
func TestMain(m *testing.M) {
	if os.Getenv("AGENTGOV_TEST_AS_PROGRAM") != "" {
		main()
		return
	}
	os.Exit(m.Run())
}

// program runs the commands in a directory of its own.
type program struct {
	t   *testing.T
	dir string
	env []string
}

func (p *program) command(args ...string) *exec.Cmd {
	c := exec.CommandContext(p.t.Context(), os.Args[0], args...)
	c.Dir, c.Env = p.dir, append(append(os.Environ(), "AGENTGOV_TEST_AS_PROGRAM=1"), p.env...)
	return c
}

// run returns what a command printed. It fails the test when the command does.
func (p *program) run(args ...string) string {
	p.t.Helper()
	var out, errs bytes.Buffer
	c := p.command(args...)
	c.Stdout, c.Stderr = &out, &errs
	if err := c.Run(); err != nil {
		p.t.Fatalf("agentgov %s: %v\n%s%s", strings.Join(args, " "), err, out.String(), errs.String())
	}
	return out.String()
}

// refuse returns what a command that must fail wrote.
func (p *program) refuse(args ...string) string {
	p.t.Helper()
	out, err := p.command(args...).CombinedOutput()
	if err == nil {
		p.t.Fatalf("agentgov %s succeeded: %s", strings.Join(args, " "), out)
	}
	return string(out)
}

func (p *program) write(name, content string) {
	p.t.Helper()
	path := filepath.Join(p.dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		p.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		p.t.Fatal(err)
	}
}

func contains(t *testing.T, got string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(got, w) {
			t.Errorf("%q is missing in:\n%s", w, got)
		}
	}
}

func TestCommandsWithoutPlatform(t *testing.T) {
	p := &program{t: t, dir: t.TempDir()}
	contains(t, p.run("version"), "agentgov dev")
	contains(t, p.refuse("fly"), `unknown command "fly"`, "Usage:")
	contains(t, p.refuse("serve", "now"), "wrong number of arguments")

	contains(t, p.run("init"), "Wrote agentgov.yaml")
	contains(t, p.refuse("init"), "agentgov.yaml")
	contains(t, p.refuse("audit", "verify"), "there is no platform here")
	if _, err := os.Stat(filepath.Join(p.dir, "data")); err == nil {
		t.Error("a command that only reads has created a database")
	}

	p.write("agentgov.yaml", fmt.Sprintf("admin: {listen: %q}\n", freeport.Address(t)))
	contains(t, p.refuse("health"), "/readyz")
	p.write("agentgov.yaml", "databse: x\n")
	contains(t, p.refuse("serve"), "configuration", "databse")
}

func TestCatalogCommand(t *testing.T) {
	p := &program{t: t, dir: t.TempDir()}
	p.write("models.json", `{"models":{"lab/open":{"id":"lab/open","name":"Open","open_weights":true,"license":"mit","release_date":"2026-12-01",
		"modalities":{"input":["text"],"output":["text"]},"limit":{"context":1000,"output":100}},"lab/closed":{"id":"lab/closed","name":"Closed","open_weights":false}}}`)
	contains(t, p.run("catalog", "-from", "models.json", "-out", "seed.json"), "wrote 1 open-weight models")
	raw, err := os.ReadFile(filepath.Join(p.dir, "seed.json"))
	if err != nil {
		t.Fatal(err)
	}
	contains(t, string(raw), `"lab/open"`)

	// A model that the source no longer lists stays, and the others are updated.
	p.write("seed.json", `[{"id":"lab/gone","name":"Gone","license":"mit"},{"id":"lab/open","name":"Old name"}]`)
	contains(t, p.run("catalog", "-from", "models.json", "-out", "seed.json"), "wrote 2 open-weight models")
	if raw, err = os.ReadFile(filepath.Join(p.dir, "seed.json")); err != nil {
		t.Fatal(err)
	}
	contains(t, string(raw), `"lab/gone"`, `"name":"Open"`)
	if strings.Contains(string(raw), "Old name") {
		t.Errorf("the new facts must win: %s", raw)
	}
	p.write("seed.json", "not a list")
	contains(t, p.refuse("catalog", "-from", "models.json", "-out", "seed.json"), "seed.json is not a catalogue")
}

// TestCommandsWithPlatform runs a platform as a process of its own and uses
// every command that talks to it or to its database.
func TestCommandsWithPlatform(t *testing.T) {
	gateway, admin := freeport.Address(t), freeport.Address(t)
	p := &program{t: t, dir: t.TempDir(), env: []string{"AGENTGOV_SERVER=http://" + admin}}
	p.write("agentgov.yaml", fmt.Sprintf("gateway: {listen: %q, public_url: http://%[1]s}\nadmin: {listen: %q, public_url: http://%[2]s}\ncatalog: {interval: 0s}\n", gateway, admin))

	passwordRE := regexp.MustCompile(`password of \S+ is: (\S+)`)
	added := passwordRE.FindStringSubmatch(p.run("user", "add", "-email", "ana@example.org", "-name", "Ana", "-role", "admin"))
	if added == nil {
		t.Fatal("no password was printed")
	}

	serve := p.command("serve")
	var log bytes.Buffer
	serve.Stderr = &log
	if err := serve.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if t.Failed() {
			t.Log(log.String())
		}
	}()
	base := "http://" + admin
	for i := 0; ; i++ {
		if res, err := http.Get(base + "/readyz"); err == nil {
			_ = res.Body.Close()
			break
		} else if i == 200 {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}

	contains(t, p.run("health"), "ready")

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	post := func(path, body string, out any) int {
		t.Helper()
		res, err := client.Post(base+"/api/v1"+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		raw, _ := io.ReadAll(res.Body)
		if out != nil {
			if err := json.Unmarshal(raw, out); err != nil {
				t.Fatalf("%s: %v in %s", path, err, raw)
			}
		}
		return res.StatusCode
	}
	login := func(password string) int {
		return post("/login", fmt.Sprintf(`{"email":"ana@example.org","password":%q}`, password), nil)
	}
	if got := login(added[1]); got != http.StatusOK {
		t.Fatalf("signing in with the printed password gave %d", got)
	}
	var token struct {
		Secret string `json:"secret"`
	}
	post("/me/tokens", `{"name":"pipeline","days":1}`, &token)
	contains(t, p.refuse("policy", "check", "agentgov.yaml"), "status 401")
	p.env = append(p.env, "AGENTGOV_TOKEN="+token.Secret)

	// An agent in a repository is found and reported.
	p.write("code/bot/requirements.txt", "langgraph==1.0\nopenai\n")
	p.write("code/bot/agent.py", "from langgraph.graph import StateGraph\n")
	contains(t, p.run("scan", "code"), "bot", "LangGraph", "1 projects use models or agent tools")
	contains(t, p.run("scan", "-json", "code"), `"name":"bot"`)
	var found []struct {
		Name string `json:"name"`
	}
	if res, err := client.Get(base + "/api/v1/discoveries"); err != nil {
		t.Error(err)
	} else {
		if err := json.UnmarshalRead(res.Body, &found); err != nil || len(found) != 1 || found[0].Name != "bot" {
			t.Errorf("the platform knows %+v, %v", found, err)
		}
		_ = res.Body.Close()
	}

	// A policy is checked against what exists and then put into force.
	var agent struct {
		ID string `json:"id"`
	}
	post("/agents", `{"name":"Writer","purpose":"Writes release notes from lists of changes.","sponsor":"ana@example.org","owner":"ana@example.org",
		"team":"docs","environment":"production","risk_tier":"low","data_classes":[],"models":[],"tools":[],"default_task":"","framework":"","repository":""}`, &agent)
	post("/agents/"+agent.ID+"/approve", `{"note":""}`, nil)
	post("/models/custom", `{"id":"acme/writer","name":"Acme Writer","kind":"chat","license":"apache-2.0"}`, nil)
	post("/models/decide", `{"id":"acme/writer","state":"approved","note":""}`, nil)
	models := http.NewServeMux()
	models.HandleFunc("GET /v1/models", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"data":[{"id":"acme/writer"}]}`)
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: models, ReadHeaderTimeout: time.Second}
	go func() { _ = server.Serve(ln) }()
	defer func() { _ = server.Close() }()
	post("/backends", fmt.Sprintf(`{"name":"own","kind":"openai","base_url":"http://%s/v1","api_key":"","self_hosted":true,"enabled":true,"max_concurrency":0,"apis":[]}`, ln.Addr()), nil)

	p.write("broken.cedar", `permit (principal, action, resource) when { principal.shoe_size > 40 };`)
	contains(t, p.refuse("policy", "check", "broken.cedar"), "ERROR:", "the policy cannot be used")
	p.write("strict.cedar", `@id("closed") @reason("Nobody may do anything.") forbid (principal, action, resource);`)
	contains(t, p.run("policy", "check", "strict.cedar"), "Writer: acme/writer on own changes from allow to deny (Nobody may do anything.)", "1 of 1 decisions change")
	contains(t, p.run("policy", "apply", "-note", "holidays", "strict.cedar"), "Version 2 is in force.")

	// A new password ends the old one, also while the platform runs.
	reset := passwordRE.FindStringSubmatch(p.run("user", "reset", "-email", "Ana@Example.org"))
	if reset == nil || login(added[1]) != http.StatusUnauthorized || login(reset[1]) != http.StatusOK {
		t.Error("the new password did not replace the old one")
	}
	contains(t, p.refuse("user", "reset", "-email", "bob@example.org"), "there is no account")

	key := strings.TrimSpace(p.run("audit", "key"))
	contains(t, p.run("audit", "verify", "-key", key), "The audit log is intact.")
	lines := strings.Split(strings.TrimSpace(p.run("audit", "export")), "\n")
	contains(t, lines[len(lines)-1], `"kind":"user.login"`)
	contains(t, strings.Join(lines, "\n"), `"kind":"policy.activate"`, `"kind":"agent.discover"`)

	if runtime.GOOS == "windows" { // where a process cannot be asked to end
		_ = serve.Process.Kill()
		_ = serve.Wait()
		return
	}
	if err := serve.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := serve.Wait(); err != nil {
		t.Errorf("the platform did not end cleanly: %v", err)
	}
}
