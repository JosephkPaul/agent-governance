package tools

import (
	"encoding/json/jsontext"
	"os"
	"path/filepath"
	"testing"

	"github.com/JosephkPaul/agent-governance/internal/config"
	"github.com/JosephkPaul/agent-governance/internal/store/storetest"
)

// Many tool servers are started with npx, which is a batch file on Windows.
func TestBatchFile(t *testing.T) {
	dir, err := os.MkdirTemp("", "agentgov") //nolint:usetesting // Windows keeps the file while the server ends, and t.TempDir would complain
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir) //nolint:errcheck // a leftover in the temporary folder does no harm
	if err := os.WriteFile(filepath.Join(dir, "start-server.cmd"), []byte("@echo off\r\n\""+os.Args[0]+"\" %*\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	f, ctx := newFixture(t, storetest.Open(t)), t.Context()
	if err := f.SyncConfig(ctx, []config.Server{{Name: "local", Command: []string{"start-server", "-x", "C:\\Shared Files"}, Env: map[string]string{"ACT_AS_MCP_SERVER": "yes"}, TrustTools: true}}); err != nil {
		t.Fatal(err)
	}
	f.refresh(t)
	servers, _ := f.List(ctx)
	if result, err := f.Call(ctx, "agt_1", &servers[0], "get_order", jsontext.Value(`{"id":"7"}`), nil); err != nil || result.IsError {
		t.Errorf("got %+v, %v", result, err)
	}
}
