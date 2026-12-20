package server

import (
	"net/http"
	"time"
)

func (s *Server) serveWorkspaceBootstrap(id string, w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost || !originMatchesRequest(r, r.Header.Get("Origin")) {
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
		Name: workspaceCookieName(id), Value: s.signWorkspace("browser", id, expiry),
		Path: workspaceServePath(id), Secure: requestScheme(r) == httpsScheme, HttpOnly: true,
		SameSite: http.SameSiteStrictMode, Expires: expiry,
	})
	w.WriteHeader(http.StatusNoContent)
}
