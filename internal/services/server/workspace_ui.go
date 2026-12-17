package server

import (
	"embed"
	"net/http"
)

//go:embed web/index.html web/sessions.js web/sessions.css
var workspaceUI embed.FS

func (s *Server) serveWorkspaceUI(w http.ResponseWriter, r *http.Request) {
	if s.workspaceBase == nil || r.Host != s.workspaceBase.Host {
		writeProblem(w, notFound("no such endpoint"))
		return
	}
	file, contentType := "index.html", "text/html; charset=utf-8"
	switch r.URL.Path {
	case "/workspace-ui/sessions.js":
		file, contentType = "sessions.js", "text/javascript; charset=utf-8"
	case "/workspace-ui/sessions.css":
		file, contentType = "sessions.css", "text/css; charset=utf-8"
	}
	raw, err := workspaceUI.ReadFile("web/" + file)
	if err != nil {
		writeProblem(w, err)
		return
	}
	frameSource := s.workspaceBase.Scheme + "://*." + s.workspaceBase.Host
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; frame-src "+frameSource+"; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	writeWorkspaceAsset(w, raw)
}
