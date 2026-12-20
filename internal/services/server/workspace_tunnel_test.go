package server

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type enabledTunnelRegistry struct{ TunnelRegistry }

func (enabledTunnelRegistry) WorkspaceTunnel(context.Context, string) (bool, error) {
	return true, nil
}

type offlineWorkspaceTunnel struct{ WorkspaceTunnels }

func (offlineWorkspaceTunnel) DialT3(context.Context, string) (net.Conn, error) {
	return nil, errors.New("disconnected")
}

func (offlineWorkspaceTunnel) Pair(context.Context, string) (string, error) {
	return "", errors.New("disconnected")
}

func TestTunnelWorkspaceNeverFallsBackToDirectRouting(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Errorf("direct routing bypassed the workspace tunnel")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(upstream.Close)
	s := gatewayServer(t, upstream.Listener.Addr().String())
	s.cfg.TunnelRegistry = enabledTunnelRegistry{}
	s.cfg.WorkspaceTunnels = offlineWorkspaceTunnel{}
	attach := gatewayRequest(t, http.MethodPost, testPublicOrigin+workspacePath+"/"+gatewayTestID+"/attach")
	attach.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, attach)
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("offline attach status = %d, want 503", rec.Code)
	}
	resource := gatewayRequest(t, http.MethodGet, s.workspaceOrigin(gatewayTestID)+"/")
	resource.AddCookie(testGatewayCookie(gatewayCookie, s.signWorkspace("browser", gatewayTestID, time.Now().Add(time.Minute))))
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, resource)
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("offline proxy status = %d, want 503", rec.Code)
	}
}
