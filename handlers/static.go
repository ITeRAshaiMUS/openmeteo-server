package handlers

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// Static serves the built React app from dir (client/dist), falling back to index.html for
// client-side routes. It returns nil when dir does not exist (API-only mode).
// Register it at "/" on the top-level mux: the API's more specific patterns win.
func Static(dir string) http.Handler {
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return nil
	}
	files := http.FileServer(http.Dir(dir))
	index := filepath.Join(dir, "index.html")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "Not found"})
			return
		}
		clean := filepath.Clean("/" + r.URL.Path)
		if clean != "/" {
			if st, err := os.Stat(filepath.Join(dir, filepath.FromSlash(strings.TrimPrefix(clean, "/")))); err == nil && !st.IsDir() {
				files.ServeHTTP(w, r)
				return
			}
		}
		http.ServeFile(w, r, index)
	})
}
