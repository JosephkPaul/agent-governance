package api

import (
	"encoding/json/jsontext"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/JosephkPaul/agent-governance/internal/audit"
	"github.com/JosephkPaul/agent-governance/internal/identity"
	"github.com/JosephkPaul/agent-governance/internal/store"
)

type auditRow struct {
	audit.Row
	Agent  string         `json:"agent"`
	Record jsontext.Value `json:"record"`
}

// trail adds the endpoints for the audit log and the settings.
func (a *API) trail(mux *http.ServeMux) {
	a.on(mux, "GET /audit", identity.Viewer, func(r *request) (any, error) {
		before, _ := strconv.ParseInt(r.query("before"), 10, 64)
		rows, err := audit.List(r.Context(), a.DB, audit.Filter{
			Kind: r.query("kind"), AgentID: r.query("agent"), SessionID: r.query("session"), Decision: r.query("decision"),
			Before: before, Since: since(r), Limit: max(1, min(r.number("limit", 100), 500)),
		})
		if err != nil {
			return nil, err
		}
		out := make([]auditRow, len(rows))
		for i, row := range rows {
			out[i] = auditRow{Row: row, Agent: a.nameOf(row.AgentID), Record: jsontext.Value(row.Record)}
		}
		return out, nil
	})
	a.on(mux, "POST /audit/verify", identity.Viewer, func(r *request) (any, error) {
		var anchored []string
		if file := a.Config.Retain.CheckpointFile; file != "" {
			raw, err := os.ReadFile(file)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return nil, err
			}
			anchored = audit.SplitNotes(string(raw))
		}
		v, err := audit.Verify(r.Context(), a.DB, a.Signer.VerifierKey, anchored)
		return map[string]any{"ok": v.OK(), "report": v, "anchored": len(anchored), "verifier_key": a.Signer.VerifierKey}, err
	})
	mux.HandleFunc("GET /api/v1/audit/export", func(w http.ResponseWriter, r *http.Request) {
		who, err := a.signIn(r)
		if err != nil {
			a.fail(w, r, err)
			return
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.Header().Set("Content-Disposition", `attachment; filename="audit-`+time.Now().UTC().Format("2006-01-02")+`.ndjson"`)
		if err := audit.Export(r.Context(), a.DB, w, since(who)); err != nil {
			// The status has been sent, so breaking the connection is the only
			// way to say that the file is incomplete.
			a.Log.Error("cannot export the audit log", "error", err)
			panic(http.ErrAbortHandler)
		}
	})
	a.on(mux, "GET /settings", identity.Viewer, func(*request) (any, error) { return a.settings() })
}

func since(r *request) store.Time {
	if t, err := time.Parse(time.RFC3339, r.query("since")); err == nil {
		return store.At(t)
	}
	return store.Time{}
}

// settings returns the configuration under the names of the configuration
// file. It leaves out everything that could be a secret.
func (a *API) settings() (any, error) {
	c := a.Config
	database, _, _ := strings.Cut(c.Database, ":")
	out := map[string]any{
		"version": a.Version, "database": database, "verifier_key": a.Signer.VerifierKey,
		"gateway_url": c.Gateway.PublicURL, "admin_url": c.Admin.PublicURL,
	}
	for name, section := range map[string]any{
		"catalog": c.Catalog, "routing": c.Routing, "tokens": c.Tokens, "limits": c.Limits, "guard": c.Guard,
		"lifecycle": c.Lifecycle, "retention": c.Retain,
	} {
		raw, err := yaml.Marshal(section)
		if err != nil {
			return nil, err
		}
		values := make(map[string]any)
		if err := yaml.Unmarshal(raw, &values); err != nil {
			return nil, err
		}
		out[name] = values
	}
	return out, nil
}
