package main

import (
	"bufio"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/freeport"
)

// TestDoubleClick starts the program the way Explorer does: without arguments
// and in a window of its own.
func TestDoubleClick(t *testing.T) {
	gateway, admin := freeport.Address(t), freeport.Address(t)
	p := &program{t: t, dir: t.TempDir(), env: []string{"AGENTGOV_GATEWAY_LISTEN=" + gateway, "AGENTGOV_ADMIN_LISTEN=" + admin, "TMP=" + t.TempDir()}}
	// click runs the program until it prints a text, and then what follows.
	click := func(until string, then func()) {
		t.Helper()
		c := p.command()
		c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x10} // CREATE_NEW_CONSOLE
		c.Stdin = strings.NewReader("\n")
		out, err := c.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		c.Stderr = c.Stdout
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		var printed []string
		found := false
		for lines := bufio.NewScanner(out); !found && lines.Scan(); {
			printed = append(printed, lines.Text())
			found = strings.Contains(lines.Text(), until)
		}
		if !found {
			t.Errorf("the program did not print %q, but\n%s", until, strings.Join(printed, "\n"))
		} else if then != nil {
			then()
		}
		_ = c.Process.Kill()
		_ = c.Wait()
	}

	click("This is a demo.", func() {
		for range 200 {
			if res, err := http.Get("http://" + admin + "/readyz"); err == nil {
				_ = res.Body.Close()
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		click("Press Enter to close this window.", nil) // the first one has the address
	})
	p.write("agentgov.yaml", "catalog: {interval: 0s}\n")
	click("/setup#", nil)
}
