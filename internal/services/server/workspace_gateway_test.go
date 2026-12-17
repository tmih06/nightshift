package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const gatewayTestID = "workspace-aaaaaaaaaaaaaaaaaaaaaaaa"
const otherGatewayID = "workspace-bbbbbbbbbbbbbbbbbbbbbbbb"
const testPublicOrigin = "http://nightshift.localhost:7777"

type testWorkspaceGateway struct{ upstream string }

func (f testWorkspaceGateway) WorkspaceTarget(context.Context, string) (address, podUID string, err error) {
	return f.upstream, "pod-uid", nil
}

func (testWorkspaceGateway) WorkspacePair(context.Context, string, string) (string, error) {
	return "native-pair", nil
}

func (testWorkspaceGateway) WorkspaceThread(context.Context, string, string) error { return nil }

func gatewayServer(t *testing.T, target string) *Server {
	t.Helper()
	s, err := New(Config{Token: token, WorkspaceOrigin: testPublicOrigin, WorkspaceGateway: testWorkspaceGateway{upstream: target}})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func gatewayRequest(t *testing.T, method, target string) *http.Request {
	t.Helper()
	return httptest.NewRequestWithContext(t.Context(), method, target, http.NoBody)
}

func testGatewayCookie(name, value string) *http.Cookie {
	return &http.Cookie{Name: name, Value: value, Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode}
}

func TestWorkspaceGatewayRejectsUnauthorizedHTTPAndWS(t *testing.T) {
	s := gatewayServer(t, "")
	valid := s.signWorkspace("browser", gatewayTestID, time.Now().Add(time.Minute))
	expired := s.signWorkspace("browser", gatewayTestID, time.Now().Add(-time.Minute))
	for _, tc := range []struct {
		name, id, path, cookie, origin string
	}{
		{"http", gatewayTestID, "/", "", ""},
		{"websocket", gatewayTestID, "/ws", "", s.workspaceOrigin(gatewayTestID)},
		{"wrong session", otherGatewayID, "/ws", valid, s.workspaceOrigin(otherGatewayID)},
		{"cross origin", gatewayTestID, "/ws", valid, "https://unrelated.example"},
		{"expired", gatewayTestID, "/", expired, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := gatewayRequest(t, http.MethodGet, s.workspaceOrigin(tc.id)+tc.path)
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if tc.cookie != "" {
				req.AddCookie(testGatewayCookie(gatewayCookie, tc.cookie))
			}
			req.Header.Set("Authorization", "Bearer "+token)
			if tc.path == "/ws" {
				req.Header.Set("Connection", "Upgrade")
				req.Header.Set("Upgrade", "websocket")
			}
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("got %d, want 401: %s", rec.Code, rec.Body)
			}
		})
	}
}

func TestWorkspaceAttachmentFiltersGatewayCredentials(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "t3=browser" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(upstream.Close)
	s := gatewayServer(t, strings.TrimPrefix(upstream.URL, "http://"))
	h := s.Handler()
	req := gatewayRequest(t, http.MethodPost, testPublicOrigin+workspacePath+"/"+gatewayTestID+"/attach")
	req.Header.Set("Authorization", "Bearer "+token)
	ticket := httptest.NewRecorder()
	h.ServeHTTP(ticket, req)
	if ticket.Code != http.StatusOK || !strings.Contains(ticket.Body.String(), "pair=native-pair") {
		t.Fatalf("could not mint attachment: %d", ticket.Code)
	}

	post := gatewayRequest(t, http.MethodPost, s.workspaceOrigin(gatewayTestID)+gatewayBootstrap)
	post.Header.Set("Origin", s.workspaceOrigin(gatewayTestID))
	post.Header.Set("X-Nightshift-Attach", s.signWorkspace("attach", gatewayTestID, time.Now().Add(time.Minute)))
	attached := httptest.NewRecorder()
	h.ServeHTTP(attached, post)
	if attached.Code != http.StatusNoContent || len(attached.Result().Cookies()) != 1 {
		t.Fatalf("could not exchange attachment: %d", attached.Code)
	}
	cookie := attached.Result().Cookies()[0]
	if !cookie.HttpOnly || cookie.Domain != "" || cookie.SameSite != http.SameSiteStrictMode {
		t.Fatal("gateway cookie is not isolated to the workspace origin")
	}

	page := gatewayRequest(t, http.MethodGet, s.workspaceOrigin(gatewayTestID)+"/project")
	page.AddCookie(cookie)
	page.Header.Set("Authorization", "Bearer "+token)
	page.AddCookie(testGatewayCookie("t3", "browser"))
	proxied := httptest.NewRecorder()
	h.ServeHTTP(proxied, page)
	if proxied.Code != http.StatusNoContent || proxied.Header().Get("Content-Security-Policy") != "frame-ancestors "+testPublicOrigin {
		t.Fatalf("request did not reach upstream safely: %d", proxied.Code)
	}
}

func TestWorkspaceOriginRequiresTLSExceptLocalhost(t *testing.T) {
	for _, bad := range []string{"http://example.com", "https://example.com/path", "https://user@example.com", "http://127.0.0.1:7777"} {
		if _, err := parseWorkspaceOrigin(bad); err == nil {
			t.Errorf("accepted origin %q", bad)
		}
	}
	base, err := parseWorkspaceOrigin(testPublicOrigin)
	if err != nil || base == nil || base.String() != testPublicOrigin {
		t.Fatalf("did not accept .localhost: %v", err)
	}
}
