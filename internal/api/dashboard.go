package api

import (
	"io/fs"
	"net/http"
	"path"
	"strings"
)

const notBuilt = `<!doctype html><meta charset="utf-8"><title>Agent Governance</title>
<p>The API is running, but this build does not contain the dashboard.
Run <code>npm ci &amp;&amp; npm run build</code> in the directory <code>web</code> and build the program again.</p>`

// dashboard serves the web application. Every path that is not a file is a
// page of the application, which has its own router.
func dashboard(files fs.FS) http.Handler {
	index, err := []byte(nil), fs.ErrNotExist
	if files != nil {
		index, err = fs.ReadFile(files, "index.html")
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		name := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
		if err == nil && name != "" && name != "index.html" {
			if info, err := fs.Stat(files, name); err == nil && !info.IsDir() {
				if strings.HasPrefix(name, "assets/") {
					// The name contains a digest of the content.
					w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
				}
				http.ServeFileFS(w, r, files, name) //nolint:gosec // a cleaned path in an embedded file system
				return
			}
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		if err != nil {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(notBuilt))
			return
		}
		_, _ = w.Write(index)
	})
}
