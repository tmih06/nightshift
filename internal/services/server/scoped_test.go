package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	v1 "github.com/tmih06/nightshift/api/v1"
)

// leadTokens is a full token and two workers tokens, one per lead.
type leadTokens struct {
	full  string
	lead1 string
	lead2 string
}

func mintTokens(t *testing.T) leadTokens {
	t.Helper()
	one, err := v1.WorkerToken("lead-1", token)
	if err != nil {
		t.Fatal(err)
	}
	two, err := v1.WorkerToken("lead-2", token)
	if err != nil {
		t.Fatal(err)
	}
	return leadTokens{full: token, lead1: one, lead2: two}
}

// ask sends one request with tok as its bearer and returns the status and body.
// Streaming endpoints answer with their headers at once, so closing the body
// early still observes the status.
type scopeRequest struct{ method, path, body string }

func ask(t *testing.T, ts *httptest.Server, tok string, request scopeRequest) (status int, data []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), request.method, ts.URL+request.path, strings.NewReader(request.body))
	if err != nil {
		t.Fatal(err)
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			t.Errorf("close the answer: %v", err)
		}
	}()
	if resp.Header.Get("Content-Type") == "text/event-stream" {
		return resp.StatusCode, nil
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, raw
}

// runFixture is a server with two leads' workers behind it.
func runFixture(t *testing.T) (*leadRuns, *httptest.Server) {
	t.Helper()
	runs := newLeadRuns()
	runs.set(worker("w-a", "lead-1", v1.RunWaiting))
	runs.set(worker("w-b", "lead-2", v1.RunWorking))
	ts := newTestServer(t, &fake{}, func(c *Config) { c.Runs = runs })
	return runs, ts
}

func TestTokenKindAgainstEveryRoute(t *testing.T) {
	toks := mintTokens(t)

	spawn := `{"source":{"cloneUrl":"https://github.com/acme/rocket.git"},"prompt":"fix it","pool":"ompig-slim-pool"}`
	msg := `{"text":"hi"}`
	// Every route in the contract against every token kind. The workers token
	// may reach only the run worker routes and /v1/mcp; everywhere else is a
	// 403, and a made-up token a 401.
	for _, tc := range []struct {
		method, path, body string
		full               int
		worker             int
	}{
		{"GET", "/v1", "", 200, 403},
		{"GET", "/v1/openapi.yaml", "", 200, 403},
		{"GET", "/v1/fleet", "", 200, 403},
		{"GET", "/v1/fleet/watch", "", 200, 403},
		{"GET", "/v1/pods/nightshift/pi-1/logs", "", 200, 403},
		{"POST", "/v1/claims", `{"pool":"pi-pool"}`, 202, 403},
		{"GET", "/v1/claims/c1", "", 200, 403},
		{"DELETE", "/v1/claims/c1", "", 204, 403},
		{"POST", "/v1/checkouts", `{"target":{"kind":"pull_request","repo":"acme/rocket","number":7},"pool":"pi-pool"}`, 202, 403},
		{"GET", "/v1/checkouts/co-1", "", 200, 403},
		{"GET", "/v1/volumes", "", 200, 403},
		{"DELETE", "/v1/sandboxes/pi-1", "", 204, 403},
		{"GET", "/v1/sandboxes/pi-1/terminals", "", 200, 403},
		{"POST", "/v1/accounts/logins", `{"provider":"claude"}`, 201, 403},
		{"GET", "/v1/accounts", "", 200, 403},
		{"POST", "/v1/runs", spawn, 202, 202},
		{"GET", "/v1/runs", "", 200, 200},
		{"GET", "/v1/runs/w-a", "", 200, 200},
		{"GET", "/v1/runs/w-a/events", "", 200, 200},
		{"GET", "/v1/runs/w-a/transcript", "", 200, 200},
		{"GET", "/v1/runs/w-a/diff", "", 200, 200},
		{"POST", "/v1/runs/w-a/messages", msg, 202, 202},
		{"DELETE", "/v1/runs/w-a", "", 204, 204},
		{"GET", "/v1/runs/watch", "", 200, 200},
		{"POST", "/v1/mcp", `{"jsonrpc":"2.0","id":1,"method":"ping"}`, 200, 200},
	} {
		for _, kind := range []struct {
			name string
			tok  string
			want int
		}{
			{"full", toks.full, tc.full},
			{"workers", toks.lead1, tc.worker},
			{"garbage", "not-a-token", 401},
		} {
			// A mutating route must not decide the answer of the next token
			// kind, so every row answers against untouched workers.
			_, ts := runFixture(t)
			got, _ := ask(t, ts, kind.tok, scopeRequest{tc.method, tc.path, tc.body})
			if got != kind.want {
				t.Errorf("%s token %s %s = %d, want %d", kind.name, tc.method, tc.path, got, kind.want)
			}
		}
	}
	// Health needs no token at all.
	_, ts := runFixture(t)
	if got, _ := ask(t, ts, "", scopeRequest{"GET", "/v1/healthz", ""}); got != 200 {
		t.Errorf("healthz without a token = %d", got)
	}
	// A workers token minted under a different secret authenticates nothing.
	alien, err := v1.WorkerToken("lead-1", "some-other-secret")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := ask(t, ts, alien, scopeRequest{"GET", "/v1/runs", ""}); got != 401 {
		t.Errorf("a workers token under another secret = %d, want 401", got)
	}
}

func TestAScopedTokenSeesOnlyItsOwnWorkers(t *testing.T) {
	toks := mintTokens(t)
	_, ts := runFixture(t)

	// The list is filtered to the token's parent, and a parent query naming
	// another lead intersects to empty rather than leaking.
	status, raw := ask(t, ts, toks.lead1, scopeRequest{"GET", "/v1/runs", ""})
	if status != 200 {
		t.Fatalf("list = %d", status)
	}
	var list v1.Runs
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Runs) != 1 || list.Runs[0].ID != "w-a" {
		t.Errorf("lead-1 list = %+v, want only w-a", list.Runs)
	}
	_, raw = ask(t, ts, toks.lead1, scopeRequest{"GET", "/v1/runs?parent=lead-2", ""})
	list = v1.Runs{}
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Runs) != 0 {
		t.Errorf("lead-1 asking for parent=lead-2 got %+v, want nothing", list.Runs)
	}

	// Everything about another lead's worker is indistinguishable from its
	// absence: the same 404 a never-existing worker gets.
	for _, tc := range []struct {
		method, path, body string
	}{
		{"GET", "/v1/runs/w-b", ""},
		{"DELETE", "/v1/runs/w-b", ""},
		{"GET", "/v1/runs/w-b/transcript", ""},
		{"GET", "/v1/runs/w-b/diff", ""},
		{"POST", "/v1/runs/w-b/messages", `{"text":"hi"}`},
		{"GET", "/v1/runs/never-existed", ""},
	} {
		got, raw := ask(t, ts, toks.lead1, scopeRequest{tc.method, tc.path, tc.body})
		if got != 404 {
			t.Errorf("lead-1 %s %s = %d %s, want 404", tc.method, tc.path, got, raw)
			continue
		}
		var p v1.Problem
		if err := json.Unmarshal(raw, &p); err != nil || p.Code != v1.CodeNotFound {
			t.Errorf("lead-1 %s %s problem = %s", tc.method, tc.path, raw)
		}
	}
	// And the full token does see the other lead's worker.
	if got, _ := ask(t, ts, toks.full, scopeRequest{"GET", "/v1/runs/w-b", ""}); got != 200 {
		t.Errorf("full GET /v1/runs/w-b = %d, want 200", got)
	}
}

func TestAScopedCreateAndWatchAreForcedToTheTokensParent(t *testing.T) {
	toks := mintTokens(t)
	runs, ts := runFixture(t)

	// A create that names another parent is forced onto the token's own.
	spawn := `{"source":{"cloneUrl":"https://github.com/acme/rocket.git"},"prompt":"fix it","pool":"ompig-slim-pool","parent":"lead-2","name":"n1"}`
	status, raw := ask(t, ts, toks.lead1, scopeRequest{"POST", "/v1/runs", spawn})
	if status != 202 {
		t.Fatalf("scoped create = %d %s", status, raw)
	}
	var run v1.Run
	if err := json.Unmarshal(raw, &run); err != nil {
		t.Fatal(err)
	}
	if run.Parent != "lead-1" {
		t.Errorf("scoped create landed under parent %q, want lead-1", run.Parent)
	}
	last := runs.created[len(runs.created)-1]
	if last.Parent != "lead-1" {
		t.Errorf("the backend saw parent %q, want lead-1", last.Parent)
	}

	// The full token's parent argument is honored.
	if status, _ := ask(t, ts, toks.full, scopeRequest{"POST", "/v1/runs", spawn}); status != 202 {
		t.Fatalf("full create = %d", status)
	}
	last = runs.created[len(runs.created)-1]
	if last.Parent != "lead-2" {
		t.Errorf("the backend saw parent %q, want lead-2", last.Parent)
	}
}

func TestDeleteKeepReachesTheBackend(t *testing.T) {
	runs, ts := runFixture(t)
	toks := mintTokens(t)
	if status, _ := ask(t, ts, toks.full, scopeRequest{"DELETE", "/v1/runs/w-a?keep=true", ""}); status != 204 {
		t.Fatalf("delete keep=true = %d", status)
	}
	if kept, gone := runs.deleted["w-a"]; !gone || !kept {
		t.Errorf("the backend saw deleted %+v, want w-a kept", runs.deleted)
	}
	if status, raw := ask(t, ts, toks.full, scopeRequest{"DELETE", "/v1/runs/w-a?keep=perhaps", ""}); status != 400 {
		t.Errorf("delete keep=perhaps = %d %s, want 400", status, raw)
	}
	// The default destroys the volume.
	runs2, ts2 := runFixture(t)
	if status, _ := ask(t, ts2, toks.full, scopeRequest{"DELETE", "/v1/runs/w-a", ""}); status != 204 {
		t.Fatalf("delete = %d", status)
	}
	if kept, gone := runs2.deleted["w-a"]; !gone || kept {
		t.Errorf("the default saw kept=%v, want the volume destroyed", kept)
	}
}

func TestTranscriptAndDiffValidateTheirQueries(t *testing.T) {
	_, ts := runFixture(t)
	toks := mintTokens(t)
	for _, tc := range []struct {
		path string
		want int
	}{
		{"/v1/runs/w-a/transcript", 200},
		{"/v1/runs/w-a/transcript?after=0&limit=1", 200},
		{"/v1/runs/w-a/transcript?after=-1", 400},
		{"/v1/runs/w-a/transcript?after=abc", 400},
		{"/v1/runs/w-a/transcript?limit=0", 400},
		{"/v1/runs/w-a/transcript?limit=101", 400},
		{"/v1/runs/w-a/transcript?limit=many", 400},
		{"/v1/runs/w-a/diff", 200},
		{"/v1/runs/w-a/diff?stat=true", 200},
		{"/v1/runs/w-a/diff?stat=perhaps", 400},
	} {
		got, raw := ask(t, ts, toks.full, scopeRequest{"GET", tc.path, ""})
		if got != tc.want {
			t.Errorf("GET %s = %d %s, want %d", tc.path, got, raw, tc.want)
		}
	}
}

func TestTranscriptAndDiffCarryWhatTheBackendAnswers(t *testing.T) {
	runs, ts := runFixture(t)
	toks := mintTokens(t)
	runs.mu.Lock()
	runs.transcript = v1.RunTranscript{
		Events: []v1.WorkerEvent{{Offset: 12, Type: "message", Content: "hi"}},
		Next:   12, Truncated: true,
	}
	runs.diff = v1.RunDiff{Branch: "wk-1", Stat: " 1 file changed", Diff: "diff --git a/x b/x", Truncated: false}
	runs.mu.Unlock()

	status, raw := ask(t, ts, toks.full, scopeRequest{"GET", "/v1/runs/w-a/transcript?after=5&limit=1", ""})
	if status != 200 {
		t.Fatalf("transcript = %d %s", status, raw)
	}
	var page v1.RunTranscript
	strict(t, raw, &page)
	if len(page.Events) != 1 || page.Events[0].Offset != 12 || page.Next != 12 || !page.Truncated {
		t.Errorf("page = %+v", page)
	}

	status, raw = ask(t, ts, toks.full, scopeRequest{"GET", "/v1/runs/w-a/diff?stat=false", ""})
	if status != 200 {
		t.Fatalf("diff = %d %s", status, raw)
	}
	var diff v1.RunDiff
	strict(t, raw, &diff)
	if diff.Diff == "" || diff.Stat == "" || diff.Branch != "wk-1" {
		t.Errorf("diff = %+v", diff)
	}
}
