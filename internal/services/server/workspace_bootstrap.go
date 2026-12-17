package server

import (
	"net/http"
	"time"
)

func (s *Server) serveWorkspaceBootstrap(id string, w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost || r.Header.Get("Origin") != s.workspaceBase.String() {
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
