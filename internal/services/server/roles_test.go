package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	v1 "github.com/tmih06/nightshift/api/v1"
	"github.com/tmih06/nightshift/internal/services/checkout"
)

// fakeRoles is an in-memory mapping the way the live one behaves: it starts
// with the cluster's starting roles and keeps whatever it is set to.
type fakeRoles struct {
	mu    sync.Mutex
	roles []v1.Role
}

func (f *fakeRoles) Roles(context.Context) ([]v1.Role, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.roles == nil {
		return checkout.DefaultWorkerRoles(), nil
	}
	return append([]v1.Role(nil), f.roles...), nil
}

func (f *fakeRoles) SetRoles(_ context.Context, roles []v1.Role) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.roles = append([]v1.Role(nil), roles...)
	return nil
}

func rolesFixture(t *testing.T) (*leadRuns, *httptest.Server, leadTokens) {
	t.Helper()
	toks := mintTokens(t)
	runs := newLeadRuns()
	ts := newTestServer(t, &fake{}, func(c *Config) { c.Runs = runs; c.Roles = &fakeRoles{} })
	return runs, ts, toks
}

// put sends body to PUT /v1/roles with token and says the status.
func putRoles(t *testing.T, ts *httptest.Server, token, body string) int {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, ts.URL+"/v1/roles", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			t.Error(err)
		}
	}()
	return resp.StatusCode
}

// The user picks the mapping while the server runs, and the very next spawn
// uses it: no restart, no redeploy.
func TestAChangedRoleMappingAppliesToTheNextSpawn(t *testing.T) {
	runs, ts, toks := rolesFixture(t)
	spawn := func(args string) v1.RunRequest {
		t.Helper()
		text, failed := callTool(t, ts, toks.full, "spawn_worker", args).text(t)
		if failed {
			t.Fatalf("spawn %s failed: %s", args, text)
		}
		return runs.created[len(runs.created)-1]
	}
	repo := `"repo":"https://github.com/acme/r.git"`
	first := checkout.DefaultWorkerRoles()[0]
	if got := spawn("{" + repo + `,"task":"a","name":"one","role":"task"}`); got.Agent != first.Agent || got.Model != first.ModelID() {
		t.Errorf("before the change: %s on %s, want %s on %s", got.Model, got.Agent, first.ModelID(), first.Agent)
	}

	worker := checkout.WorkerAgents()[0]
	body := `{"roles":[{"name":"review","agent":"` + worker + `","model":"big","effort":"high"},{"name":"task","agent":"` + worker + `","model":"small"}]}`
	if code := putRoles(t, ts, toks.full, body); code != http.StatusOK {
		t.Fatalf("PUT /v1/roles = %d", code)
	}
	if got := spawn("{" + repo + `,"task":"b","name":"two","role":"@Review"}`); got.Agent != worker || got.Model != "big-high" {
		t.Errorf("review: %s on %s, want big-high on %s", got.Model, got.Agent, worker)
	}
	if got := spawn("{" + repo + `,"task":"c","name":"three","role":"task"}`); got.Model != "small" {
		t.Errorf("task: model %q, want small", got.Model)
	}
	// Naming none gets the first role of the user's own list.
	if got := spawn("{" + repo + `,"task":"d","name":"four"}`); got.Model != "big-high" {
		t.Errorf("no role: model %q, want the first role's big-high", got.Model)
	}

	// The tool's own schema offers the roles the user has now.
	resp := rpc(t, ts, toks.full, `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`)
	if !strings.Contains(string(resp.raw), `"review"`) {
		t.Errorf("tools/list does not offer the new role: %s", resp.raw)
	}
	text, failed := callTool(t, ts, toks.full, "spawn_worker", "{"+repo+`,"task":"e","role":"gone"}`).text(t)
	if !failed || !strings.Contains(text, "review, task") {
		t.Errorf("a role the user does not have: failed=%v %q, want the roles named", failed, text)
	}
}

func TestOnlyTheUserCanSetTheRoleMapping(t *testing.T) {
	_, ts, toks := rolesFixture(t)
	good := `{"roles":[{"name":"task","agent":"` + checkout.WorkerAgents()[0] + `","model":"m"}]}`
	if code := putRoles(t, ts, toks.lead1, good); code != http.StatusForbidden {
		t.Errorf("a workers token set the mapping: status %d, want 403", code)
	}
	for name, body := range map[string]string{
		"an agent that cannot host a worker": `{"roles":[{"name":"task","agent":"pi","model":"m"}]}`,
		"no roles":                           `{"roles":[]}`,
		"a role named with a capital":        `{"roles":[{"name":"Task","agent":"x","model":"m"}]}`,
	} {
		if code := putRoles(t, ts, toks.full, body); code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", name, code)
		}
	}
}
