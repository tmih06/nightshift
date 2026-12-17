package server

import (
	_ "embed"
	"net/http"
	"time"
)

//go:embed web/attach.html
var workspaceBootstrapHTML []byte

//go:embed web/attach.js
var workspaceBootstrapJS []byte

func (s *Server) serveWorkspaceBootstrap(id string, w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; connect-src 'self'; base-uri 'none'; frame-ancestors "+s.workspaceBase.String())
	if r.Method == http.MethodGet {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		writeWorkspaceAsset(w, workspaceBootstrapHTML)
		return
	}
	if r.Method != http.MethodPost || r.Header.Get("Origin") != s.workspaceOrigin(id) {
		writeProblem(w, workspaceUnauthorized())
		return
	}
	now := time.Now()
	if _, ok := s.verifyWorkspace("attach", id, r.Header.Get("X-Nightshift-Attach"), now); !ok {
		writeProblem(w, workspaceUnauthorized())
		return
	}
	expiry := now.Add(workspaceSessionTTL)
	http.SetCookie(w, &http.Cookie{
		Name: gatewayCookie, Value: s.signWorkspace("browser", id, expiry),
		Path: "/", Secure: true, HttpOnly: true,
		SameSite: http.SameSiteStrictMode, Expires: expiry,
	})
	w.WriteHeader(http.StatusNoContent)
}
