package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	v1 "github.com/tmih06/nightshift/api/v1"
)

// rolesServer keeps whatever mapping it is given, like the services do.
func rolesServer(t *testing.T) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	roles := v1.Roles{Roles: []v1.Role{{Name: "task", Agent: "a", Model: "m", Effort: "max"}}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path != "/v1/roles" {
			http.NotFound(w, r)
			return
		}
		if r.Method == http.MethodPut {
			var in v1.Roles // fresh: decoding into the old slice would keep its efforts
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			roles = in
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(roles); err != nil {
			t.Errorf("encode: %v", err)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestRolesAreChosenFromTheCommandLine(t *testing.T) {
	srv := rolesServer(t)
	run := func(args ...string) string {
		t.Helper()
		out, err := captureStdout(t, func() error {
			return runRoles(options{api: srv.URL, token: "full-token"}, args)
		})
		if err != nil {
			t.Fatalf("roles %v: %v", args, err)
		}
		return out
	}
	if out := run("list"); !strings.Contains(out, "task: a m-max (effort max)") {
		t.Errorf("list = %q", out)
	}
	out := run("set", "@Review", "--agent", "a", "--model", "big", "--effort", "high", "--first")
	if !strings.HasPrefix(out, "review: a big-high (effort high)\n  (the default role)\ntask:") {
		t.Errorf("set --first = %q, want review first and the default", out)
	}
	if out := run("set", "task", "--agent", "a", "--model", "small"); !strings.Contains(out, "task: a small\n") || strings.Contains(out, "m-max") {
		t.Errorf("set on an existing role = %q, want it replaced", out)
	}
	if out := run("remove", "review"); strings.Contains(out, "review") || !strings.HasPrefix(out, "task: a small") {
		t.Errorf("remove = %q", out)
	}
	if _, err := captureStdout(t, func() error {
		return runRoles(options{api: srv.URL, token: "full-token"}, []string{"remove", "nobody"})
	}); err == nil {
		t.Error("removing a role that is not there did not fail")
	}
}
