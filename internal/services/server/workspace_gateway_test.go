package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tmih06/nightshift/api/client"
	v1 "github.com/tmih06/nightshift/api/v1"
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

func (testWorkspaceGateway) WorkspaceThread(context.Context, string, string) (v1.WorkspaceThread, error) {
	return v1.WorkspaceThread{ID: "t3-thread"}, nil
}

func gatewayServer(t *testing.T, target string) *Server {
	t.Helper()
	s, err := New(Config{
		Token: token, Hosts: []string{"nightshift.localhost"},
		WorkspaceGateway: testWorkspaceGateway{upstream: target},
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func gatewayRequest(t *testing.T, method, target string) *http.Request {
	t.Helper()
	return httptest.NewRequestWithContext(t.Context(), method, target, http.NoBody)
}

func workspaceURL(id, p string) string {
	return testPublicOrigin + workspaceServePath(id) + p
}

func testGatewayCookie(id, value string) *http.Cookie {
	return &http.Cookie{
		Name: workspaceCookieName(id), Value: value,
		Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode,
	}
}

func TestWorkspaceGatewayRejectsUnauthorizedHTTPAndWS(t *testing.T) {
	s := gatewayServer(t, "")
	valid := s.signWorkspace("browser", gatewayTestID, time.Now().Add(time.Minute))
	expired := s.signWorkspace("browser", gatewayTestID, time.Now().Add(-time.Minute))
	for _, tc := range []struct {
		name, id, path, cookie, origin string
	}{
		{"http", gatewayTestID, "/", "", ""},
		{"websocket", gatewayTestID, "/ws", "", workspaceURL(gatewayTestID, "/")},
		{"wrong session", otherGatewayID, "/ws", valid, workspaceURL(otherGatewayID, "/")},
		{"cross origin", gatewayTestID, "/ws", valid, "https://unrelated.example"},
		{"expired", gatewayTestID, "/", expired, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := gatewayRequest(t, http.MethodGet, workspaceURL(tc.id, tc.path))
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if tc.cookie != "" {
				req.AddCookie(testGatewayCookie(tc.id, tc.cookie))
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
		if r.URL.Path != "/project" {
			t.Errorf("proxied path = %q, want /project", r.URL.Path)
		}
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
	if ticket.Code != http.StatusOK || !strings.Contains(ticket.Body.String(), "pair=native-pair") ||
		!strings.Contains(ticket.Body.String(), workspaceServePath(gatewayTestID)+gatewayBootstrap) {
		t.Fatalf("could not mint attachment: %d %s", ticket.Code, ticket.Body)
	}

	post := gatewayRequest(t, http.MethodPost, workspaceURL(gatewayTestID, gatewayBootstrap))
	post.Header.Set("Origin", testPublicOrigin)
	post.Header.Set("X-Nightshift-Attach", s.signWorkspace("attach", gatewayTestID, time.Now().Add(time.Minute)))
	attached := httptest.NewRecorder()
	h.ServeHTTP(attached, post)
	if attached.Code != http.StatusNoContent || len(attached.Result().Cookies()) != 1 {
		t.Fatalf("could not exchange attachment: %d", attached.Code)
	}
	cookie := attached.Result().Cookies()[0]
	if cookie.Name != workspaceCookieName(gatewayTestID) ||
		cookie.Path != workspaceServePath(gatewayTestID) ||
		!cookie.HttpOnly || cookie.Domain != "" || cookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("gateway cookie is not scoped to the workspace path: %+v", cookie)
	}

	page := gatewayRequest(t, http.MethodGet, workspaceURL(gatewayTestID, "/project"))
	page.AddCookie(cookie)
	page.Header.Set("Authorization", "Bearer "+token)
	page.Header.Set("Origin", testPublicOrigin)
	page.AddCookie(testGatewayCookie(gatewayTestID, cookie.Value))
	page.AddCookie(&http.Cookie{Name: "t3", Value: "browser", Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	proxied := httptest.NewRecorder()
	h.ServeHTTP(proxied, page)
	if proxied.Code != http.StatusNoContent || proxied.Header().Get("Content-Security-Policy") != "frame-ancestors 'none'" {
		t.Fatalf("request did not reach upstream safely: %d", proxied.Code)
	}
}

func TestStartWorkspaceThreadReturnsNativeThreadID(t *testing.T) {
	s := gatewayServer(t, "")
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	c, err := client.New(ts.URL, token)
	if err != nil {
		t.Fatal(err)
	}
	thread, err := c.StartWorkspaceThread(t.Context(), gatewayTestID, "Inspect the repository")
	if err != nil || thread.ID != "t3-thread" {
		t.Fatalf("start thread: %+v, %v", thread, err)
	}
}
