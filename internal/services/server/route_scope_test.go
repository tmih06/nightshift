package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestEveryRouteEnforcesItsTokenBoundary(t *testing.T) {
	s, err := New(Config{Token: token})
	if err != nil {
		t.Fatal(err)
	}
	toks := mintTokens(t)
	h := s.Handler()
	for _, route := range s.Routes() {
		t.Run(route, func(t *testing.T) {
			method, path, _ := strings.Cut(route, " ")
			checkRouteScope(t, h, method, path, toks)
		})
	}
}

func checkRouteScope(t *testing.T, h http.Handler, method, template string, toks leadTokens) {
	t.Helper()
	path := strings.NewReplacer("{id}", "sample", "{name}", "sample", "{worker}", "sample",
		"{namespace}", "sample", "{parent}", "sample", "{address}", "sample", "{provider}", "sample").Replace(template)
	separateAuth := path == "/v1/healthz" || path == "/v1/setup/probe" || template == "/v1/setup/runtime/{id}" ||
		(method == http.MethodGet && template == workspacePath+"/{id}/tunnel")
	link := strings.HasPrefix(path, "/v1/link/")
	worker := path == "/v1/runs" || path == "/v1/mcp" || strings.HasPrefix(path, "/v1/runs/")
	full := routeStatus(t, h, method, path, toks.full)
	for _, tc := range []struct {
		token string
		want  int
	}{
		{"", http.StatusUnauthorized}, {"bad", http.StatusUnauthorized},
		{toks.lead1, http.StatusForbidden}, {toks.lead2, http.StatusForbidden},
	} {
		want := tc.want
		if separateAuth || link || (worker && tc.want == http.StatusForbidden) {
			want = full
		}
		if got := routeStatus(t, h, method, path, tc.token); got != want {
			t.Errorf("%s %s reported %d, want %d for token yielding %d by default", method, path, got, want, tc.want)
		}
	}
}

func routeStatus(t *testing.T, h http.Handler, method, path, bearer string) int {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), method, "http://localhost"+path, http.NoBody)
	if bearer != "" {
		r.Header.Set("Authorization", "Bearer "+bearer)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Code
}
