package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	v1 "github.com/tmih06/nightshift/api/v1"
)

type instaAccountFixture struct {
	*v1.SandboxAccount
	state string
}

func (a *instaAccountFixture) serve(t *testing.T, w http.ResponseWriter, req *http.Request, digest string) {
	t.Helper()
	const box = instaMachines + "/shared-box-id"
	switch req.Method + " " + req.URL.Path {
	case "GET /v1/usage":
		used := 0
		if a.state != "" {
			used = 1
		}
		tier := "free"
		if a.Policy.PaidFallback {
			tier = "pro"
		}
		writeInstaTestJSON(t, w, map[string]any{"org": map[string]string{"tier": tier}, "machines": used,
			"limits": map[string]int{"maxMachines": 1}})
	case "GET /v1/snapshots":
		writeInstaTestJSON(t, w, map[string][]instaSnapshot{"snapshots": {{
			ID: "sn-" + a.ID, Name: instaSnapshotPrefix + digest, Status: "ready", Description: instaSnapshotDescription,
		}}})
	case "POST " + instaMachines:
		var body struct{ SnapshotID string }
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body.SnapshotID != "sn-"+a.ID || a.state != "" {
			t.Errorf("create on %s from snapshot %s while %q: %v", a.ID, body.SnapshotID, a.state, err)
		}
		a.state = instaRunning
		a.operation(t, w)
	case "GET " + box:
		writeInstaTestJSON(t, w, map[string]string{"id": "shared-box-id", "state": a.state})
	case "POST " + box + "/stop":
		a.state = stateStopped
		a.operation(t, w)
	case "POST " + box + "/start":
		a.state = instaRunning
		a.operation(t, w)
	case "DELETE " + box:
		a.state = ""
		a.operation(t, w)
	default:
		t.Errorf("unexpected request to %s: %s %s", a.ID, req.Method, req.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

func (a *instaAccountFixture) operation(t *testing.T, w http.ResponseWriter) {
	t.Helper()
	writeInstaTestJSON(t, w, map[string]any{"state": "succeeded",
		"machine": map[string]string{"id": "shared-box-id", "state": a.state}})
}

func writeInstaTestJSON(t *testing.T, w http.ResponseWriter, value any) {
	t.Helper()
	if err := json.NewEncoder(w).Encode(value); err != nil {
		t.Errorf("encode fake provider response: %v", err)
	}
}

func TestAutoSpreadsAcrossThreeInstaBoxAccounts(t *testing.T) {
	ctx := t.Context()
	r := testRegistry(t, ":memory:", &fakeProvider{instances: make(map[string]Instance)}, nil)
	t.Cleanup(func() {
		if err := r.Close(); err != nil {
			t.Errorf("close registry: %v", err)
		}
	})
	accounts := []v1.SandboxAccount{
		{ID: "alpha", Name: "InstaBox Alpha", Provider: InstaBoxKind},
		{ID: "beta", Name: "InstaBox Beta", Provider: InstaBoxKind},
		{ID: "gamma", Name: "InstaBox Gamma", Provider: InstaBoxKind},
	}
	digest := strings.Repeat("a", 64)
	fixtures := map[string]*instaAccountFixture{}
	for i := range accounts {
		fixtures["Bearer fixture-"+accounts[i].ID] = &instaAccountFixture{SandboxAccount: &accounts[i]}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if a := fixtures[req.Header.Get("Authorization")]; a != nil {
			a.serve(t, w, req, digest)
			return
		}
		t.Errorf("missing fixture credential")
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()
	starts := &StartLimits{}
	r.SetProviderResolver(func(_ context.Context, id string) (Provider, error) {
		p := NewInstaBox("fixture-"+id, starts, digest)
		p.http.base = server.URL
		return p, nil
	})
	r.SetSchedulingAccounts(func(context.Context) ([]v1.SandboxAccount, error) { return accounts, nil }, true)
	spec := v1.WorkspaceRequest{Size: "Small", Repo: "org/repo"}
	var created []v1.Workspace
	for i, account := range accounts {
		item, err := r.CreateWorkspace(ctx, spec)
		if err != nil || item.SandboxAccountID != account.ID || item.Status != stateReady {
			t.Errorf("create %d: %+v, %v", i+1, item, err)
			return
		}
		created = append(created, item)
	}
	if !strings.Contains(created[2].SandboxDecision, "InstaBox Alpha (provider capacity exhausted: sandboxes)") ||
		!strings.Contains(created[2].SandboxDecision, "InstaBox Beta") {
		t.Errorf("third selection did not explain skips: %s", created[2].SandboxDecision)
	}
	if _, err := r.CreateWorkspace(ctx, spec); !errors.Is(err, v1.ErrSandboxCapacity) || !strings.Contains(err.Error(), "InstaBox Gamma") {
		t.Errorf("fourth create should report exhausted accounts: %v", err)
	}
	checkInstaAccountLifecycle(t, r, created)
	spec.SandboxAccountID = accounts[1].ID
	accounts[1].Policy.PaidFallback = true
	item, err := r.CreateWorkspace(ctx, spec)
	if err != nil || item.SandboxAccountID != accounts[1].ID {
		t.Errorf("explicit paid opt-in on the now available account: %+v, %v", item, err)
	}
}

func checkInstaAccountLifecycle(t *testing.T, r *Registry, items []v1.Workspace) {
	t.Helper()
	ctx := t.Context()
	middle := items[1].ID
	if item, err := r.StopWorkspace(ctx, middle); err != nil || item.Status != stateStopped {
		t.Errorf("stop second account: %+v, %v", item, err)
	}
	if first, err := r.Workspace(ctx, items[0].ID); err != nil || first.Status != stateReady {
		t.Errorf("first account affected by stop: %+v, %v", first, err)
	}
	if item, err := r.ReopenWorkspace(ctx, middle); err != nil || item.Status != stateReady {
		t.Errorf("reopen second account: %+v, %v", item, err)
	}
	if err := r.DeleteRemoteWorkspace(ctx, middle); err != nil {
		t.Errorf("delete second account: %v", err)
	}
	if third, err := r.Workspace(ctx, items[2].ID); err != nil || third.Status != stateReady {
		t.Errorf("third account affected by delete: %+v, %v", third, err)
	}
}
