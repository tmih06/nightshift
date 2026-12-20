package server

import (
	"bytes"
	"io/fs"
	"net/http"
	"os"
	"path"
	"strings"
	"time"
)

// serveWeb serves the built single-page frontend from WebDir. Unknown paths
// without an extension fall back to index.html so client-side routes survive a
// reload; missing assets stay 404s.
func (s *Server) serveWeb(w http.ResponseWriter, r *http.Request) {
	rel, ok := webRequestPath(r)
	if s.cfg.WebDir == "" || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		writeProblem(w, notFound("no such endpoint"))
		return
	}
	if !ok {
		http.NotFound(w, r)
		return
	}
	web := os.DirFS(s.cfg.WebDir)
	files := http.FileServer(http.FS(web))
	if webHasFile(web, rel) {
		files.ServeHTTP(w, r)
		return
	}
	if webFallsBackToIndex(rel) {
		s.serveWebIndex(w, r, web)
		return
	}
	http.NotFound(w, r)
}

func (s *Server) serveWebIndex(w http.ResponseWriter, r *http.Request, web fs.FS) {
	page, err := fs.ReadFile(web, "index.html")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeContent(w, r, "index.html", time.Time{}, bytes.NewReader(page))
}

func webRequestPath(r *http.Request) (string, bool) {
	rel := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
	if rel == "" {
		rel = "index.html"
	}
	return rel, fs.ValidPath(rel)
}

func webHasFile(web fs.FS, name string) bool {
	info, err := fs.Stat(web, name)
	return err == nil && !info.IsDir()
}

func webFallsBackToIndex(rel string) bool {
	return rel == "index.html" || (!strings.HasPrefix(rel, "assets/") && path.Ext(rel) == "")
}
