package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWebFrontendIsServedBesideTheAPI(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "assets"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("<meta name=\"nightshift-workspaces\">"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "assets", "app.js"), []byte("console.log('ok')"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := New(Config{Token: token, WebDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	h := s.Handler()
	for _, tc := range []struct {
		path string
		code int
		want string
	}{
		{"/", http.StatusOK, "nightshift-workspaces"},
		{"/assets/app.js", http.StatusOK, "console.log"},
		{"/draft/thread-1", http.StatusOK, "nightshift-workspaces"},
		{"/assets/missing.js", http.StatusNotFound, ""},
	} {
		req := gatewayRequest(t, http.MethodGet, "http://127.0.0.1:7777"+tc.path)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.code || !strings.Contains(rec.Body.String(), tc.want) {
			t.Errorf("GET %s = %d %q, want %d containing %q", tc.path, rec.Code, rec.Body.String(), tc.code, tc.want)
		}
	}
	api := gatewayRequest(t, http.MethodGet, "http://127.0.0.1:7777/v1/healthz")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, api)
	if rec.Code != http.StatusOK {
		t.Errorf("healthz = %d", rec.Code)
	}
}
