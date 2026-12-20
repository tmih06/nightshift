package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
)

func serveFakeJSON(t *testing.T, w http.ResponseWriter, body any) {
	t.Helper()
	if _, err := fmt.Fprint(w, body); err != nil {
		t.Errorf("write provider response: %v", err)
	}
}

func TestCodespacesDoesNotRetryUncertainCreate(t *testing.T) {
	var posts atomic.Int32
	var candidates atomic.Value
	candidates.Store(`{"total_count":2,"codespaces":[{"name":"box","display_name":"marker","repository":{"full_name":"org/repo"}},{"name":"other","display_name":"marker","repository":{"full_name":"org/repo"}}]}`)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fake" {
			t.Errorf("missing GitHub auth")
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/repos/org/repo/codespaces":
			posts.Add(1)
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["display_name"] != "marker" || body["ref"] != "main" {
				t.Errorf("unexpected create body: %v, %v", body, err)
			}
			w.WriteHeader(http.StatusBadGateway)
		case r.URL.Path == "/user/codespaces":
			serveFakeJSON(t, w, candidates.Load())
		case r.URL.Path == "/user/codespaces/box":
			serveFakeJSON(t, w, `{"name":"box","state":"Available","repository":{"full_name":"org/repo"},"idle_timeout_minutes":30}`)
		case r.URL.Path == "/user":
			serveFakeJSON(t, w, `{"login":"me"}`)
		case r.URL.Path == "/users/me/settings/billing/usage":
			serveFakeJSON(t, w, `{"usageItems":[{"product":"Codespaces","sku":"2-core","quantity":3,"unitType":"hours"},{"product":"Codespaces","sku":"2-core","quantity":2,"unitType":"hours"},{"product":"Actions","sku":"linux","quantity":5,"unitType":"minutes"}]}`)
		default:
			t.Errorf("unexpected GitHub request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer s.Close()
	p := NewCodespaces("fake")
	p.http.base = s.URL
	req := Provision{AccountID: "test", IdempotencyKey: "marker", Spec: v1.WorkspaceRequest{Repo: "org/repo", Ref: "main"}}
	if _, err := p.Create(t.Context(), Provision{}); !errors.Is(err, v1.ErrInvalidWorkspace) {
		t.Errorf("missing repository: %v", err)
	}
	if _, err := p.Create(t.Context(), req); !errors.Is(err, ErrCreateUnresolved) {
		t.Errorf("ambiguous create: %v", err)
	}
	candidates.Store(`{"total_count":2,"codespaces":[{"name":"box","display_name":"marker","repository":{"full_name":"org/repo"}},{"name":"other","display_name":"marker","repository":{"full_name":"org/other"}}]}`)
	box, err := p.RecoverCreate(t.Context(), req)
	if err != nil || box.Lease.ExternalID != "box" || posts.Load() != 1 {
		t.Errorf("recover got %+v, %v, POST count %d", box, err, posts.Load())
	}
	adopted, err := p.AdoptCreate(t.Context(), req, "box")
	if err != nil || !adopted.Lease.Tunnel || adopted.Lease.IdleTimeout != 30*time.Minute || adopted.Lease.AccountID != req.AccountID {
		t.Errorf("adopt got %+v, %v", adopted, err)
	}
	req.Spec.Repo = "org/no"
	if _, err := p.AdoptCreate(t.Context(), req, "box"); !errors.Is(err, v1.ErrInvalidWorkspace) {
		t.Errorf("adopted another repository: %v", err)
	}
	usage, err := p.Usage(t.Context(), req.AccountID)
	if err != nil || !usage.Available || len(usage.Meters) != 2 || usage.Meters[1].Used != 5 {
		t.Errorf("Codespaces usage: %+v, %v", usage, err)
	}
}

func TestCodespacesLifecycleAndExec(t *testing.T) {
	var state atomic.Value
	state.Store("Shutdown")
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/user/codespaces/box/start":
			state.Store("Available")
		case r.Method == http.MethodPost && r.URL.Path == "/user/codespaces/box/stop":
			state.Store("Shutdown")
		case r.Method == http.MethodDelete && r.URL.Path == "/user/codespaces/box":
			w.WriteHeader(http.StatusNoContent)
			return
		case r.Method == http.MethodGet && r.URL.Path == "/user/codespaces/box":
		default:
			t.Errorf("unexpected lifecycle request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		serveFakeJSON(t, w, fmt.Sprintf(`{"name":"box","state":%q}`, state.Load()))
	}))
	defer s.Close()
	p := NewCodespaces("fake")
	p.http.base = s.URL
	p.exec = func(_ context.Context, id string, stdin []byte, argv ...string) ([]byte, error) {
		if id != "box" || len(argv) != 1 || argv[0] != "cat" {
			t.Errorf("unexpected remote exec: %s %q", id, argv)
		}
		return stdin, nil
	}
	checkRemoteLifecycle(t, p, Lease{AccountID: "remote", ExternalID: "box"})
}

func TestCodespacesExecPassesCredentialOutsideTheGuestCommand(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("GH_TOKEN", "ambient")
	script := `#!/bin/sh
set -eu
test "$GH_TOKEN" = "fake"
test "$*" = "codespace ssh --codespace box -- -T bash -s"
unset GH_TOKEN
exec bash -s
`
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0o600); err != nil {
		t.Errorf("install fake gh: %v", err)
		return
	}
	chmod := exec.CommandContext(t.Context(), "chmod", "700", "gh")
	chmod.Dir = bin
	if err := chmod.Run(); err != nil {
		t.Errorf("make fake gh executable: %v", err)
		return
	}
	p := NewCodespaces("fake")
	lease := Lease{ExternalID: "box"}
	argv := []string{"printf", "%s", "'hello; $(echo wrong)'"}
	out, err := p.Exec(t.Context(), lease, "", nil, argv...)
	if err != nil || string(out) != argv[2] {
		t.Errorf("quoted remote argv: %q, %v", out, err)
	}
	out, err = p.Exec(t.Context(), lease, "", []byte{0, 1, 2}, "cat")
	if err != nil || string(out) != "\x00\x01\x02" {
		t.Errorf("remote stdin: %q, %v", out, err)
	}
}

func checkRemoteLifecycle(t *testing.T, p Provider, lease Lease) {
	t.Helper()
	ready, err := p.Resume(t.Context(), lease)
	if err != nil || ready.Lease.State != stateReady {
		t.Errorf("resume: %+v, %v", ready, err)
	}
	endpoint, err := p.Attach(t.Context(), ready.Lease)
	if err != nil || endpoint.Address != "" || endpoint.Generation != "box" {
		t.Errorf("attach: %+v, %v", endpoint, err)
	}
	out, err := p.Exec(t.Context(), ready.Lease, endpoint.Generation, []byte("round trip"), "cat")
	if err != nil || string(out) != "round trip" {
		t.Errorf("exec: %q, %v", out, err)
	}
	stopped, err := p.Stop(t.Context(), ready.Lease)
	if err != nil || stopped.Lease.State != stateStopped {
		t.Errorf("stop: %+v, %v", stopped, err)
	}
	if _, err := p.Attach(t.Context(), stopped.Lease); !errors.Is(err, v1.ErrWorkspaceNotReady) {
		t.Errorf("stopped attach: %v", err)
	}
	if err := p.Delete(t.Context(), stopped.Lease); err != nil {
		t.Errorf("delete: %v", err)
	}
}

func TestInstaBoxLifecycleUsesOperationKeysAndConfirmation(t *testing.T) {
	var state atomic.Value
	state.Store("suspended")
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/machines/box/resume":
			state.Store("running")
		case "/v1/machines/box/stop":
			state.Store("stopped")
		case "/v1/machines/box/suspend":
			state.Store("suspended")
		case "/v1/machines/box/start":
			state.Store("running")
		case "/v1/machines/box/exec":
			serveFakeJSON(t, w, `{"stdout":"round trip","exitCode":0}`)
			return
		case "/v1/machines/box":
			if r.Method == http.MethodGet {
				serveFakeJSON(t, w, fmt.Sprintf(`{"id":"box","state":%q}`, state.Load()))
				return
			}
			if r.Method != http.MethodDelete || r.Header.Get("X-Confirm-Delete") != "box" {
				t.Errorf("delete confirmation missing")
			}
		default:
			t.Errorf("unexpected InstaBox lifecycle request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get(instaIdempotency) == "" {
			t.Errorf("mutation has no idempotency key")
		}
		w.WriteHeader(http.StatusAccepted)
		serveFakeJSON(t, w, fmt.Sprintf(`{"state":"succeeded","machine":{"id":"box","state":%q}}`, state.Load()))
	}))
	defer s.Close()
	p := NewInstaBox("fake", &StartLimits{}, "")
	p.http.base = s.URL
	lease := Lease{AccountID: "remote", ExternalID: "box"}
	checkRemoteLifecycle(t, p, lease)
	if item, err := p.Stop(t.Context(), lease); err != nil || item.Lease.State != stateStopped {
		t.Errorf("idempotent stop: %+v, %v", item, err)
	}
	if item, err := p.Start(t.Context(), lease); err != nil || item.Lease.State != stateReady {
		t.Errorf("start from stopped: %+v, %v", item, err)
	}
	if item, err := p.Suspend(t.Context(), lease); err != nil || item.Lease.State != stateStopped {
		t.Errorf("suspend: %+v, %v", item, err)
	}
	if item, err := p.Start(t.Context(), lease); err != nil || item.Lease.State != stateReady {
		t.Errorf("start from suspended: %+v, %v", item, err)
	}
}

func TestInstaBoxDocumentedOperations(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/machines":
			if r.Header.Get("Idempotency-Key") != "marker" || r.Method != http.MethodPost {
				t.Errorf("unexpected mutation: %s, %s", r.Method, r.Header.Get("Idempotency-Key"))
			}
			w.WriteHeader(http.StatusAccepted)
			serveFakeJSON(t, w, `{"id":"op","machineId":"box","state":"queued","error":null}`)
		case "/v1/operations/op":
			serveFakeJSON(t, w, `{"id":"op","machineId":"box","state":"succeeded","machine":{"id":"box","state":"running","autoSuspendAfterSeconds":1800,"spec":{"vcpus":4,"memMiB":8192}}}`)
		case "/v1/machines/box/exec":
			var req struct {
				Argv           []string `json:"argv"`
				Stdin          string   `json:"stdin"`
				NoHistory      bool     `json:"noHistory"`
				TimeoutSeconds int      `json:"timeoutSeconds"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Argv) != 1 ||
				req.Stdin != "input" || !req.NoHistory || req.TimeoutSeconds != 130 {
				t.Errorf("unexpected exec: %+v, %v", req, err)
			}
			serveFakeJSON(t, w, `{"stdout":"hello","stderr":"","exitCode":0,"timedOut":false,"truncated":false}`)
		case "/v1/usage":
			serveFakeJSON(t, w, `{"machines":1,"storedBytes":1073741824,"snapshots":5,"limits":{"maxMachines":1,"maxStoredGiB":20,"maxSnapshots":5}}`)
		default:
			t.Errorf("unexpected InstaBox route: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer s.Close()
	p := NewInstaBox("fake", &StartLimits{}, "")
	p.http.base = s.URL
	req := Provision{AccountID: "test", IdempotencyKey: "marker", Spec: v1.WorkspaceRequest{Repo: "org/repo"}}
	row, err := p.Create(t.Context(), req)
	if err != nil || row.Lease.State != "ready" || row.Lease.IdleTimeout != 30*time.Minute {
		t.Errorf("create got %+v, %v", row, err)
	}
	out, err := p.Exec(t.Context(), row.Lease, "box", []byte("input"), "cat")
	if err != nil || string(out) != "hello" {
		t.Errorf("exec got %q, %v", out, err)
	}
	usage, err := p.Usage(t.Context(), req.AccountID)
	if err != nil || !usage.Available || len(usage.Meters) != 3 || usage.Meters[1].Used != 1 || *usage.Meters[1].Limit != 20 {
		t.Errorf("usage got %+v, %v", usage, err)
		return
	}
	if meter := usage.Meters[2]; meter.Name != "snapshots" || meter.Used != 5 || meter.Limit == nil || *meter.Limit != 5 {
		t.Errorf("snapshot meter: %+v", meter)
	}
	if got := allocationMeters(InstaBoxKind, "", usage.Meters); len(got) != 2 {
		t.Errorf("snapshot quota must not gate machine allocation: %+v", got)
	}
}

func TestInstaBoxStartCaps(t *testing.T) {
	caps := []struct {
		n    int
		step time.Duration
	}{{3, time.Second}, {50, time.Minute}, {100, 10 * time.Minute}}
	for _, cap := range caps {
		t0 := time.Now()
		limits := &StartLimits{}
		for i := range cap.n {
			if err := limits.take("account", t0.Add(time.Duration(i)*cap.step)); err != nil {
				t.Errorf("cap %d denied start %d: %v", cap.n, i, err)
			}
		}
		now := t0.Add(time.Duration(cap.n) * cap.step)
		if err := limits.take("account", now); err == nil {
			t.Errorf("cap %d allowed next attempt", cap.n)
		}
		if err := limits.take("different-account", now); err != nil {
			t.Errorf("cap %d affected another account: %v", cap.n, err)
		}
	}
}

func TestCodespacesUnresolvedIntentSurvivesRestart(t *testing.T) {
	var posts atomic.Int32
	var marker atomic.Value
	marker.Store("")
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/repos/org/repo/codespaces":
			posts.Add(1)
			var body struct {
				DisplayName string `json:"display_name"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode create: %v", err)
			}
			marker.Store(body.DisplayName)
			w.WriteHeader(http.StatusBadGateway)
		case r.URL.Path == "/user/codespaces":
			serveFakeJSON(t, w, fmt.Sprintf(`{"total_count":2,"codespaces":[{"name":"unrelated","display_name":%q,"repository":{"full_name":"org/repo"}},{"name":"another","display_name":%q,"repository":{"full_name":"org/repo"}}]}`, marker.Load(), marker.Load()))
		case r.URL.Path == "/user/codespaces/named":
			serveFakeJSON(t, w, `{"name":"named","state":"Available","repository":{"full_name":"org/repo"}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer s.Close()
	codespaces := NewCodespaces("fake")
	codespaces.http.base = s.URL
	path := filepath.Join(t.TempDir(), "registry.sqlite")
	newRegistry := func() *Registry {
		r := testRegistry(t, path, &fakeProvider{instances: make(map[string]Instance)}, nil)
		r.SetProviderResolver(func(_ context.Context, account string) (Provider, error) {
			if account != "remote" {
				return nil, v1.ErrSandboxAccountNotFound
			}
			return codespaces, nil
		})
		return r
	}
	first := newRegistry()
	spec := v1.WorkspaceRequest{Repo: "org/repo", SandboxAccountID: "remote"}
	item, err := first.CreateWorkspace(t.Context(), spec)
	if err != nil || item.Status != unresolvedStatus {
		t.Errorf("expected unresolved row: %+v, %v", item, err)
	}
	if err := first.Close(); err != nil {
		t.Errorf("close first registry: %v", err)
	}
	second := newRegistry()
	defer func() {
		if err := second.Close(); err != nil {
			t.Errorf("close second registry: %v", err)
		}
	}()
	err = second.Reconcile(t.Context())
	if err != nil || posts.Load() != 1 {
		t.Errorf("restart replayed POST or failed: %d, %v", posts.Load(), err)
	}
	list, err := second.Workspaces(t.Context())
	if err != nil || len(list.Sessions) != 1 || list.Sessions[0].Status != unresolvedStatus {
		t.Errorf("unresolved status not visible: %+v, %v", list, err)
	}
	resolved, err := second.ResolveWorkspace(t.Context(), item.ID, v1.WorkspaceResolution{Action: "adopt", ExternalID: "named"})
	if err != nil || resolved.Status != stateReady || resolved.ID != item.ID {
		t.Errorf("adopt failed: %+v, %v", resolved, err)
	}
	checkAbandonWorkspace(t, second, spec)
}

func checkAbandonWorkspace(t *testing.T, r *Registry, spec v1.WorkspaceRequest) {
	t.Helper()
	item, err := r.CreateWorkspace(t.Context(), spec)
	if err != nil || item.Status != unresolvedStatus {
		t.Errorf("second unresolved create: %+v, %v", item, err)
		return
	}
	if _, err := r.ResolveWorkspace(t.Context(), item.ID, v1.WorkspaceResolution{Action: "adopt", ExternalID: "named"}); !errors.Is(err, v1.ErrInvalidWorkspace) {
		t.Errorf("already adopted allocation should not be adopted again: %v", err)
	}
	out, err := r.ResolveWorkspace(t.Context(), item.ID, v1.WorkspaceResolution{Action: "abandon"})
	if err != nil || out.Status != "abandoned" {
		t.Errorf("abandon: %+v, %v", out, err)
	}
	if _, err := r.Workspace(t.Context(), item.ID); !errors.Is(err, v1.ErrWorkspaceNotFound) {
		t.Errorf("abandoned item is still visible: %v", err)
	}
}
