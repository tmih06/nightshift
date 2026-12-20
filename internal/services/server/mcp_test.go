package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
	"github.com/tmih06/nightshift/internal/services/checkout"
)

// rpcResponse is what a test reads back from the MCP endpoint.
type rpcResponse struct {
	status int
	result map[string]any
	err    *struct {
		Code    int            `json:"code"`
		Message string         `json:"message"`
		Data    map[string]any `json:"data"`
	}
	raw []byte
}

// rpc posts one JSON-RPC message to /v1/mcp, with the modern metadata a
// correct client sends unless the test drops it.
func rpc(t *testing.T, ts *httptest.Server, tok, body string) rpcResponse {
	t.Helper()
	return rpcOpt(t, ts, tok, body, nil)
}

// rpcOpt is rpc with the transport details a test wants to control: whether
// the modern headers go out, and what Origin says.
func rpcOpt(t *testing.T, ts *httptest.Server, tok, body string, opt func(*http.Request)) rpcResponse {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, ts.URL+"/v1/mcp", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	if opt != nil {
		opt(req)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(resp.Body)
	if cerr := resp.Body.Close(); cerr != nil {
		t.Errorf("close the answer: %v", cerr)
	}
	if err != nil {
		t.Fatal(err)
	}
	out := rpcResponse{status: resp.StatusCode, raw: raw}
	if resp.StatusCode == 202 {
		return out
	}
	var decoded struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int            `json:"code"`
			Message string         `json:"message"`
			Data    map[string]any `json:"data"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("the answer is not JSON: %s", raw)
	}
	out.err = decoded.Error
	if len(decoded.Result) > 0 {
		if err := json.Unmarshal(decoded.Result, &out.result); err != nil {
			t.Fatalf("the result is not an object: %s", decoded.Result)
		}
	}
	return out
}

// versioned adds the header a client of one protocol version sends.
func versioned(version string) func(*http.Request) {
	return func(r *http.Request) {
		r.Header.Set("MCP-Protocol-Version", version)
	}
}

// call posts one tools/call.
func callTool(t *testing.T, ts *httptest.Server, tok, name, args string) rpcResponse {
	t.Helper()
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, name, args)
	return rpc(t, ts, tok, body)
}

// text is the result's first text content, and whether isError was set.
func (r rpcResponse) text(t *testing.T) (string, bool) {
	t.Helper()
	if r.err != nil {
		t.Fatalf("the call is a protocol error %d %q, want a tool result", r.err.Code, r.err.Message)
	}
	content, ok := r.result["content"].([]any)
	if !ok || len(content) == 0 {
		t.Fatalf("no content in %s", r.raw)
	}
	first, ok := content[0].(map[string]any)
	if !ok || first["type"] != "text" {
		t.Fatalf("the first content is not text: %s", r.raw)
	}
	text, ok := first["text"].(string)
	if !ok {
		t.Fatalf("missing text in %s", r.raw)
	}
	_, failed := r.result["isError"].(bool)
	return text, failed
}

func mcpFixture(t *testing.T) (*leadRuns, *httptest.Server, leadTokens) {
	t.Helper()
	toks := mintTokens(t)
	runs := newLeadRuns()
	ts := newTestServer(t, &fake{}, func(c *Config) { c.Runs = runs })
	return runs, ts, toks
}

func TestMCPDiscoversItself(t *testing.T) {
	_, ts, toks := mcpFixture(t)
	resp := rpc(t, ts, toks.full, `{"jsonrpc":"2.0","id":1,"method":"server/discover"}`)
	if resp.err != nil || resp.status != 200 {
		t.Fatalf("server/discover = %d %s", resp.status, resp.raw)
	}
	versions, ok := resp.result["supportedVersions"].([]any)
	if !ok || len(versions) == 0 {
		t.Fatalf("no supportedVersions in %s", resp.raw)
	}
	found := false
	for _, v := range versions {
		if v == mcpModernVersion {
			found = true
		}
	}
	if !found {
		t.Errorf("supportedVersions = %v, want %s among them", versions, mcpModernVersion)
	}
	caps, ok := resp.result["capabilities"].(map[string]any)
	if !ok {
		t.Fatalf("no capabilities in %s", resp.raw)
	}
	if _, ok := caps["tools"]; !ok {
		t.Errorf("capabilities = %v, want tools among them", caps)
	}
}

func TestMCPAnswersTheLegacyHandshakeAndPing(t *testing.T) {
	_, ts, toks := mcpFixture(t)
	resp := rpc(t, ts, toks.full, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`)
	if resp.err != nil || resp.result["protocolVersion"] != "2025-06-18" {
		t.Fatalf("initialize = %s", resp.raw)
	}
	caps, ok := resp.result["capabilities"].(map[string]any)
	if !ok {
		t.Fatalf("no capabilities in %s", resp.raw)
	}
	if _, ok := caps["tools"]; !ok {
		t.Errorf("initialize capabilities = %v, want tools", caps)
	}
	// A legacy client asking from a version long gone is answered as the
	// newest legacy one.
	resp = rpc(t, ts, toks.full, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}`)
	if resp.result["protocolVersion"] != "2024-11-05" {
		t.Errorf("initialize 2024-11-05 answered %v, want it echoed", resp.result["protocolVersion"])
	}
	resp = rpc(t, ts, toks.full, `{"jsonrpc":"2.0","id":2,"method":"ping"}`)
	if resp.err != nil || resp.result == nil {
		t.Errorf("ping = %s", resp.raw)
	}
}

func TestMCPNotificationsAreAccepted(t *testing.T) {
	_, ts, toks := mcpFixture(t)
	for _, body := range []string{
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`,
	} {
		resp := rpc(t, ts, toks.full, body)
		if resp.status != 202 || len(resp.raw) != 0 {
			t.Errorf("notification %s = %d %q, want a bare 202", body, resp.status, resp.raw)
		}
	}
}

func TestMCPToolsListNamesTheToolsWithTheirSchemas(t *testing.T) {
	_, ts, toks := mcpFixture(t)
	resp := rpc(t, ts, toks.full, `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`)
	if resp.err != nil {
		t.Fatalf("tools/list = %s", resp.raw)
	}
	tools, ok := resp.result["tools"].([]any)
	if !ok || len(tools) != 7 {
		t.Fatalf("tools/list = %s", resp.raw)
	}
	want := map[string][]string{
		"spawn_worker":     {"repo", "task"},
		"message_worker":   {"worker", "text"},
		"wait_for_workers": {},
		"get_worker":       {"worker"},
		"list_workers":     {},
		"stop_worker":      {"worker"},
		"suggest_snapshot_addition": {"tool"},
	}
	seen := map[string]bool{}
	for _, entry := range tools {
		tool, ok := entry.(map[string]any)
		if !ok {
			t.Fatalf("a tool is not an object: %v", entry)
		}
		name, ok := tool["name"].(string)
		if !ok {
			t.Fatalf("tool name is missing: %v", tool)
		}
		mustRequire, known := want[name]
		if !known {
			t.Errorf("unexpected tool %q", name)
			continue
		}
		seen[name] = true
		schema, ok := tool["inputSchema"].(map[string]any)
		if !ok || schema["type"] != "object" {
			t.Errorf("%s has no object inputSchema", name)
			continue
		}
		if _, ok := schema["properties"].(map[string]any); !ok {
			t.Errorf("%s has no properties", name)
		}
		if tool["description"] == "" {
			t.Errorf("%s has no description", name)
		}
		rawRequired, ok := schema["required"].([]any)
		if !ok && len(mustRequire) != 0 {
			t.Fatalf("missing required fields for %s", name)
		}
		required := make([]string, 0, len(rawRequired))
		for _, r := range rawRequired {
			if s, ok := r.(string); ok {
				required = append(required, s)
			}
		}
		for _, need := range mustRequire {
			found := false
			for _, got := range required {
				if got == need {
					found = true
				}
			}
			if !found {
				t.Errorf("%s does not require %q (required %v)", name, need, required)
			}
		}
	}
	for name := range want {
		if !seen[name] {
			t.Errorf("tool %s is missing", name)
		}
	}
}

func TestSpawnWorkerCreatesAResidentWorker(t *testing.T) {
	runs, ts, toks := mcpFixture(t)
	resp := callTool(t, ts, toks.full, "spawn_worker", `{"repo":"https://github.com/acme/rocket.git","task":"add a tests for the parser","name":"parser","branch":"fix/parser"}`)
	text, failed := resp.text(t)
	if failed {
		t.Fatalf("spawn failed: %s", text)
	}
	if !strings.HasPrefix(text, "spawned worker ") {
		t.Errorf("the result does not lead with the outcome: %q", text)
	}
	if len(runs.created) != 1 {
		t.Fatalf("created = %+v", runs.created)
	}
	req := runs.created[0]
	// Naming no role gets the default role's agent and model.
	role := checkout.DefaultWorkerRoles()[0]
	if req.Pool != "" || req.Agent != role.Agent || req.Model != role.ModelID() || !req.Resident || req.Parent != "lead" || req.Name != "parser" {
		t.Errorf("request = %+v", req)
	}
	if req.Source.CloneURL != "https://github.com/acme/rocket.git" || req.Source.Branch != "fix/parser" || req.Prompt == "" {
		t.Errorf("source and prompt = %+v", req.Source)
	}
	// The id the lead got is the run's id.
	if !strings.Contains(text, "wk-parser") {
		t.Errorf("the result names no worker id: %q", text)
	}
}

func TestSpawnWorkerScopeAndValidation(t *testing.T) {
	runs, ts, toks := mcpFixture(t)

	// A scoped token's spawn always lands under its own parent, whatever the
	// arguments say.
	resp := callTool(t, ts, toks.lead1, "spawn_worker", `{"repo":"https://github.com/acme/rocket.git","task":"work","parent":"lead-2","name":"scoped"}`)
	if _, failed := resp.text(t); failed {
		t.Fatalf("scoped spawn failed: %s", resp.raw)
	}
	last := runs.created[len(runs.created)-1]
	if last.Parent != "lead-1" {
		t.Errorf("the backend saw parent %q, want lead-1", last.Parent)
	}

	for _, tc := range []struct {
		name, args, want string
	}{
		{"no repo", `{"task":"work"}`, "repo is required"},
		{"no task", `{"repo":"https://github.com/acme/r.git"}`, "task is required"},
		{"bad repo", `{"repo":"file:///etc/passwd","task":"work"}`, "https"},
		{"another cluster", `{"repo":"https://github.com/acme/r.git","task":"work","cluster":"gke-prod"}`, "kind-test"},
	} {
		resp := callTool(t, ts, toks.full, "spawn_worker", tc.args)
		text, failed := resp.text(t)
		if !failed {
			t.Errorf("%s: not isError: %q", tc.name, text)
		} else if !strings.Contains(text, tc.want) {
			t.Errorf("%s: %q does not say %q", tc.name, text, tc.want)
		}
	}
	// A role is the lead's whole choice: the table gives the agent, model,
	// and effort, and the server's own cluster is still accepted.
	resp = callTool(t, ts, toks.full, "spawn_worker", `{"repo":"https://github.com/acme/r.git","task":"work","role":"task","cluster":"kind-test"}`)
	if _, failed := resp.text(t); failed {
		t.Errorf("a role on the server's own cluster failed: %s", resp.raw)
	}
	role := checkout.DefaultWorkerRoles()[0]
	got := runs.created[len(runs.created)-1]
	if got.Agent != role.Agent || got.Model != role.ModelID() {
		t.Errorf("the backend saw %s on %s, want the task role's %s on %s", got.Model, got.Agent, role.ModelID(), role.Agent)
	}
}

// A lead that still passes an agent or model, or a role the table lacks, is
// told so, not silently given the default.
func TestSpawnWorkerRefusesWhatARoleReplaces(t *testing.T) {
	runs, ts, toks := mcpFixture(t)
	before := len(runs.created)
	for _, tc := range []struct{ name, args, want string }{
		{"agent", `{"repo":"https://github.com/acme/r.git","task":"work","agent":"pi"}`, "pass a role"},
		{"model", `{"repo":"https://github.com/acme/r.git","task":"work","model":"opus"}`, "pass a role"},
		{"unknown role", `{"repo":"https://github.com/acme/r.git","task":"work","role":"nobody"}`, "not one of"},
	} {
		text, failed := callTool(t, ts, toks.full, "spawn_worker", tc.args).text(t)
		if !failed || !strings.Contains(text, tc.want) {
			t.Errorf("%s: failed=%v text=%q, want an error saying %q", tc.name, failed, text, tc.want)
		}
	}
	if len(runs.created) != before {
		t.Errorf("a refused spawn still created %d workers", len(runs.created)-before)
	}
}

func TestMessageWorkerIsSequencedAndScoped(t *testing.T) {
	_, ts, toks := mcpFixture(t)
	runs := newLeadRuns()
	_ = runs
	resp := callTool(t, ts, toks.full, "message_worker", `{"worker":"missing","text":"hello"}`)
	text, failed := resp.text(t)
	if !failed {
		t.Errorf("messaging a missing worker is not isError: %q", text)
	}
	if strings.Contains(text, "panic") {
		t.Errorf("the error text leaks internals: %q", text)
	}

	fixture, ts2, _ := mcpFixture(t)
	fixture.set(worker("w-a", "lead", v1.RunWaiting))
	resp = callTool(t, ts2, toks.full, "message_worker", `{"worker":"w-a","text":"use the main branch","id":"m-1"}`)
	text, failed = resp.text(t)
	if failed || !strings.Contains(text, "message 1") {
		t.Errorf("message = %q failed %v", text, failed)
	}
	// A retry with the same id returns the same seq.
	resp = callTool(t, ts2, toks.full, "message_worker", `{"worker":"w-a","text":"use the main branch","id":"m-1"}`)
	text, _ = resp.text(t)
	if !strings.Contains(text, "message 1") {
		t.Errorf("the retry = %q, want message 1 again", text)
	}
	// Blank text is feedback, not a protocol error.
	resp = callTool(t, ts2, toks.full, "message_worker", `{"worker":"w-a","text":"  "}`)
	if _, failed = resp.text(t); !failed {
		t.Errorf("blank text is not isError: %s", resp.raw)
	}
}

func TestWaitForWorkersReturnsSettledStates(t *testing.T) {
	runs, ts, toks := mcpFixture(t)
	runs.set(worker("w-a", "lead", v1.RunWorking))
	waiting := worker("w-b", "lead", v1.RunWaiting)
	waiting.Question = "which branch should I use?"
	waiting.Turn = 2
	runs.set(waiting)

	resp := callTool(t, ts, toks.full, "wait_for_workers", `{"workers":["w-a","w-b"],"timeout":5}`)
	text, failed := resp.text(t)
	if failed {
		t.Fatalf("wait failed: %s", text)
	}
	if strings.Contains(text, "timed out") {
		t.Errorf("a settled worker timed out: %q", text)
	}
	if !strings.Contains(text, "w-b: waiting") || !strings.Contains(text, "question: which branch should I use?") {
		t.Errorf("the report misses the question: %q", text)
	}

	// all waits for every worker: with one still working it blocks until the
	// timeout, which is a clean outcome with current states.
	started := time.Now()
	resp = callTool(t, ts, toks.full, "wait_for_workers", `{"workers":["w-a","w-b"],"all":true,"timeout":1}`)
	text, failed = resp.text(t)
	if failed {
		t.Fatalf("a timeout is not an error: %q", text)
	}
	if !strings.HasPrefix(text, "timed out") {
		t.Errorf("the outcome does not lead with the timeout: %q", text)
	}
	if !strings.Contains(text, "w-a: working") || !strings.Contains(text, "w-b: waiting") {
		t.Errorf("the timeout report misses current states: %q", text)
	}
	if elapsed := time.Since(started); elapsed < 900*time.Millisecond || elapsed > 4*time.Second {
		t.Errorf("a 1s timeout returned after %v", elapsed)
	}
	if resp.err != nil {
		t.Errorf("a timeout is a JSON-RPC error: %v", resp.err)
	}

	// Absent workers means all of this lead's, and the backend never sees
	// another lead's.
	runs.set(worker("w-x", "other-lead", v1.RunWaiting))
	resp = callTool(t, ts, toks.full, "wait_for_workers", `{"timeout":1}`)
	text, _ = resp.text(t)
	if strings.Contains(text, "w-x") {
		t.Errorf("another lead's worker joined the wait: %q", text)
	}

	// A timeout beyond the cap is capped at 300 seconds. One settled worker
	// answers the wait at once, so only the deadline the backend carried says
	// what the cap was.
	resp = callTool(t, ts, toks.full, "wait_for_workers", `{"workers":["w-a","w-b"],"timeout":99999}`)
	if outcome, failed := resp.text(t); failed {
		t.Errorf("capped wait: %s", outcome)
	}
	runs.mu.Lock()
	deadline := runs.deadline
	runs.mu.Unlock()
	if until := time.Until(deadline); until > 301*time.Second || until < 290*time.Second {
		t.Errorf("the backend's deadline is %v out, want 300s capped", until)
	}
}

func TestWaitForWorkersWithNoWorkersIsClean(t *testing.T) {
	_, ts, toks := mcpFixture(t)
	resp := callTool(t, ts, toks.full, "wait_for_workers", `{"timeout":1}`)
	text, failed := resp.text(t)
	if failed {
		t.Errorf("no workers is an error: %q", text)
	}
	if !strings.Contains(text, "no workers") {
		t.Errorf("the outcome does not say there is nothing to wait for: %q", text)
	}
}

func TestGetWorkerReadsEachView(t *testing.T) {
	runs, ts, toks := mcpFixture(t)
	summary := worker("w-a", "lead", v1.RunWaiting)
	summary.Branch = "wk-parser"
	summary.DiffStat = " 2 files changed"
	summary.Report = "added the parser tests"
	summary.Progress = &v1.RunProgress{CurrentStep: "writing tests", NextAction: "run them", Revision: 3}
	runs.set(summary)
	runs.mu.Lock()
	runs.transcript = v1.RunTranscript{
		Events: []v1.WorkerEvent{
			{Offset: 10, Type: "message", Content: "fix the parser"},
			{Offset: 40, Type: "tool_call", Tool: "edit", Output: "ok"},
		},
		Next: 40,
	}
	runs.diff = v1.RunDiff{Branch: "wk-parser", Stat: " 2 files changed, 40 insertions", Diff: "diff --git a/p.go b/p.go\n+test"}
	runs.mu.Unlock()

	resp := callTool(t, ts, toks.full, "get_worker", `{"worker":"w-a"}`)
	text, failed := resp.text(t)
	if failed {
		t.Fatalf("summary failed: %s", text)
	}
	for _, want := range []string{"w-a: waiting", "wk-parser", "writing tests", "added the parser tests"} {
		if !strings.Contains(text, want) {
			t.Errorf("summary misses %q: %q", want, text)
		}
	}

	resp = callTool(t, ts, toks.full, "get_worker", `{"worker":"w-a","view":"transcript","after":10,"limit":50}`)
	text, _ = resp.text(t)
	if !strings.Contains(text, "next offset 40") || !strings.Contains(text, "#10 message") || !strings.Contains(text, "#40 tool_call edit") {
		t.Errorf("transcript = %q", text)
	}

	resp = callTool(t, ts, toks.full, "get_worker", `{"worker":"w-a","view":"diff"}`)
	text, _ = resp.text(t)
	if !strings.Contains(text, "2 files changed") || !strings.Contains(text, "diff --git") {
		t.Errorf("diff = %q", text)
	}
	resp = callTool(t, ts, toks.full, "get_worker", `{"worker":"w-a","view":"diff","stat":true}`)
	text, _ = resp.text(t)
	if strings.Contains(text, "diff --git") {
		t.Errorf("a stat diff carries the patch: %q", text)
	}

	for _, tc := range []struct{ args, want string }{
		{`{"worker":"w-a","view":" sideways"}`, "summary, transcript, or diff"},
		{`{"worker":"w-a","view":"transcript","after":-1}`, "zero or more"},
		{`{"worker":"w-a","view":"transcript","limit":101}`, "between 1 and"},
	} {
		resp := callTool(t, ts, toks.full, "get_worker", tc.args)
		text, failed := resp.text(t)
		if !failed || !strings.Contains(text, tc.want) {
			t.Errorf("%s = %q failed %v, want isError saying %q", tc.args, text, failed, tc.want)
		}
	}
}

func TestListWorkersIsBoundedAndScoped(t *testing.T) {
	runs, ts, toks := mcpFixture(t)
	one := worker("w-a", "lead", v1.RunWorking)
	one.Name = "parser"
	one.Node = "node-1"
	runs.set(one)
	asking := worker("w-b", "lead", v1.RunWaiting)
	asking.Question = "well?"
	runs.set(asking)
	runs.set(worker("w-x", "other", v1.RunWaiting))

	resp := callTool(t, ts, toks.full, "list_workers", `{}`)
	text, failed := resp.text(t)
	if failed {
		t.Fatalf("list failed: %s", text)
	}
	for _, want := range []string{"w-a: working (parser) on node-1", "w-b: waiting", "[question pending]"} {
		if !strings.Contains(text, want) {
			t.Errorf("list misses %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "w-x") {
		t.Errorf("another lead's worker is listed:\n%s", text)
	}
	if !strings.HasPrefix(text, "2 workers of lead") {
		t.Errorf("the outcome does not lead: %q", text)
	}

	// A scoped token lists its own workers, whatever parent it asks for.
	runs.set(worker("w-s", "lead-1", v1.RunWaiting))
	resp = callTool(t, ts, toks.lead1, "list_workers", `{"parent":"lead"}`)
	text, _ = resp.text(t)
	if !strings.Contains(text, "w-s") || strings.Contains(text, "w-a") {
		t.Errorf("the scoped list:\n%s", text)
	}
}

func TestStopWorkerReportsTheFinalStateAndKeep(t *testing.T) {
	runs, ts, toks := mcpFixture(t)
	runs.set(worker("w-a", "lead", v1.RunWorking))

	resp := callTool(t, ts, toks.full, "stop_worker", `{"worker":"w-a","keep":true}`)
	text, failed := resp.text(t)
	if failed {
		t.Fatalf("stop failed: %s", text)
	}
	if !strings.Contains(text, "final state: working") || !strings.Contains(text, "volume kept") {
		t.Errorf("stop = %q", text)
	}
	if kept, gone := runs.deleted["w-a"]; !gone || !kept {
		t.Errorf("the backend saw deleted %+v", runs.deleted)
	}

	resp = callTool(t, ts, toks.full, "stop_worker", `{"worker":"w-a"}`)
	if _, failed := resp.text(t); !failed {
		t.Error("stopping a deleted worker is not isError")
	}
}

func TestMCPResultsStayUnderTheirByteBounds(t *testing.T) {
	runs, ts, toks := mcpFixture(t)
	big := strings.Repeat("a question with many words. ", 2000) // 56 KiB
	asking := worker("w-a", "lead", v1.RunWaiting)
	asking.Question = big
	asking.Report = big
	runs.set(asking)
	runs.mu.Lock()
	for i := 0; i < 100; i++ {
		runs.transcript.Events = append(runs.transcript.Events, v1.WorkerEvent{
			Offset: int64(i * 1000), Type: "message", Content: big[:3000],
		})
	}
	runs.transcript.Next = 100000
	runs.diff = v1.RunDiff{Stat: big, Diff: big + big}
	runs.mu.Unlock()

	resp := callTool(t, ts, toks.full, "get_worker", `{"worker":"w-a","view":"transcript"}`)
	text, _ := resp.text(t)
	if len(text) > v1.MaxTranscriptBytes {
		t.Errorf("the transcript result is %d bytes, over %d", len(text), v1.MaxTranscriptBytes)
	}
	resp = callTool(t, ts, toks.full, "get_worker", `{"worker":"w-a","view":"diff"}`)
	text, _ = resp.text(t)
	if len(text) > v1.MaxDiffBytes {
		t.Errorf("the diff result is %d bytes, over %d", len(text), v1.MaxDiffBytes)
	}
	resp = callTool(t, ts, toks.full, "wait_for_workers", `{"workers":["w-a"],"timeout":1}`)
	text, _ = resp.text(t)
	if len(text) > 32<<10 {
		t.Errorf("the wait result is %d bytes, want a small multiple of the field caps", len(text))
	}
	resp = callTool(t, ts, toks.full, "get_worker", `{"worker":"w-a"}`)
	text, _ = resp.text(t)
	if len(text) > 8<<10 {
		t.Errorf("the summary is %d bytes, over its 8 KiB cap", len(text))
	}

	// list_workers names at most 200 of them.
	for i := 0; i < 250; i++ {
		runs.set(worker(fmt.Sprintf("w-many-%d", i), "lead", v1.RunWorking))
	}
	resp = callTool(t, ts, toks.full, "list_workers", `{}`)
	text, _ = resp.text(t)
	if len(text) > 16<<10 {
		t.Errorf("the list is %d bytes, over its 16 KiB cap", len(text))
	}
	if !strings.Contains(text, "and 51 more") {
		t.Errorf("the overflow is not summarized: %q", text[len(text)-80:])
	}
}

func TestMCPRejectsBrokenCalls(t *testing.T) {
	_, ts, toks := mcpFixture(t)

	// An unknown method is a 404 carrying a JSON-RPC error, as the modern
	// transport spec says.
	resp := rpc(t, ts, toks.full, `{"jsonrpc":"2.0","id":5,"method":"resources/list"}`)
	if resp.status != 404 || resp.err == nil || resp.err.Code != -32601 {
		t.Errorf("unknown method = %d %s, want 404 with -32601", resp.status, resp.raw)
	}

	// An unknown tool is a protocol error the model cannot fix.
	resp = callTool(t, ts, toks.full, "destroy_everything", `{}`)
	if resp.err == nil || resp.err.Code != -32602 {
		t.Errorf("unknown tool = %s, want -32602", resp.raw)
	}

	// Broken JSON is a parse error, a batch an invalid request.
	resp = rpc(t, ts, toks.full, `{not json`)
	if resp.status != 400 || resp.err == nil || resp.err.Code != -32700 {
		t.Errorf("broken JSON = %d %s, want 400 -32700", resp.status, resp.raw)
	}
	resp = rpc(t, ts, toks.full, `[{"jsonrpc":"2.0","id":1,"method":"ping"}]`)
	if resp.status != 400 || resp.err == nil || resp.err.Code != -32600 {
		t.Errorf("a batch = %d %s, want 400 -32600", resp.status, resp.raw)
	}
	resp = rpc(t, ts, toks.full, `{"id":1,"method":"ping"}`)
	if resp.status != 400 || resp.err == nil || resp.err.Code != -32600 {
		t.Errorf("no jsonrpc member = %d %s, want 400 -32600", resp.status, resp.raw)
	}

	// Arguments with the wrong JSON types cannot be a tool's input.
	resp = rpc(t, ts, toks.full, `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"spawn_worker","arguments":"not an object"}}`)
	if resp.err == nil || resp.err.Code != -32602 {
		t.Errorf("string arguments = %s, want -32602", resp.raw)
	}
	// A backend's internal error is a protocol error, not feedback.
	runs, ts2, _ := mcpFixture(t)
	runs.fail(errors.New("everything is broken"))
	resp = callTool(t, ts2, toks.full, "list_workers", `{}`)
	if resp.err == nil || resp.err.Code != -32603 {
		t.Errorf("an internal failure = %s, want -32603", resp.raw)
	}
	// But a missing worker is feedback the model can act on.
	runs2, ts3, _ := mcpFixture(t)
	runs2.fail(checkout.ErrNoRun)
	resp = callTool(t, ts3, toks.full, "list_workers", `{}`)
	text, failed := resp.text(t)
	if !failed || text == "" {
		t.Errorf("a not-found failure = %q failed %v, want isError feedback", text, failed)
	}
}

func TestMCPValidatesModernVersionConsistency(t *testing.T) {
	_, ts, toks := mcpFixture(t)

	// A modern request carries its version in _meta and in the header, and
	// they must agree.
	body := `{"jsonrpc":"2.0","id":1,"method":"ping","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}}`
	resp := rpcOpt(t, ts, toks.full, body, versioned("2026-07-28"))
	if resp.err != nil {
		t.Errorf("a consistent modern request = %s", resp.raw)
	}
	resp = rpcOpt(t, ts, toks.full, body, versioned("2026-07-29"))
	if resp.status != 400 || resp.err == nil || resp.err.Code != -32020 {
		t.Errorf("a header/_meta mismatch = %d %s, want 400 -32020", resp.status, resp.raw)
	}
	// _meta without the header is a modern request missing what it must carry.
	resp = rpcOpt(t, ts, toks.full, body, nil)
	if resp.status != 400 || resp.err == nil || resp.err.Code != -32020 {
		t.Errorf("_meta without the header = %d %s, want 400 -32020", resp.status, resp.raw)
	}
	// A version nobody speaks is refused with the versions this server does.
	body2999 := strings.Replace(body, "2026-07-28", "2999-01-01", 1)
	resp = rpcOpt(t, ts, toks.full, body2999, versioned("2999-01-01"))
	if resp.status != 400 || resp.err == nil || resp.err.Code != -32022 {
		t.Fatalf("a future version = %d %s, want 400 -32022", resp.status, resp.raw)
	}
	supported, ok := resp.err.Data["supported"].([]any)
	if !ok || len(supported) != 1 || supported[0] != mcpModernVersion {
		t.Errorf("the error does not list %s: %v", mcpModernVersion, resp.err.Data)
	}
	// Legacy clients send neither and pass, and a legacy header alone is
	// tolerated.
	resp = rpc(t, ts, toks.full, `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	if resp.err != nil {
		t.Errorf("a bare legacy request = %s", resp.raw)
	}
	resp = rpcOpt(t, ts, toks.full, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, versioned("2025-06-18"))
	if resp.err != nil {
		t.Errorf("a legacy-versioned request = %s", resp.raw)
	}
}

func TestMCPValidatesMirroredHeaders(t *testing.T) {
	_, ts, toks := mcpFixture(t)
	withHeaders := func(r *http.Request) {
		r.Header.Set("Mcp-Method", "ping")
	}
	resp := rpcOpt(t, ts, toks.full, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, withHeaders)
	if resp.err != nil {
		t.Errorf("matching Mcp-Method = %s", resp.raw)
	}
	withWrong := func(r *http.Request) {
		r.Header.Set("Mcp-Method", "tools/call")
	}
	resp = rpcOpt(t, ts, toks.full, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, withWrong)
	if resp.status != 400 || resp.err == nil || resp.err.Code != -32020 {
		t.Errorf("a Mcp-Method mismatch = %d %s, want 400 -32020", resp.status, resp.raw)
	}
	withName := func(r *http.Request) {
		r.Header.Set("Mcp-Name", "spawn_worker")
	}
	body := `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"list_workers","arguments":{}}}`
	resp = rpcOpt(t, ts, toks.full, body, withName)
	if resp.status != 400 || resp.err == nil || resp.err.Code != -32020 {
		t.Errorf("a Mcp-Name mismatch = %d %s, want 400 -32020", resp.status, resp.raw)
	}
}

func TestMCPValidatesTheOrigin(t *testing.T) {
	_, ts, toks := mcpFixture(t)
	evil := func(r *http.Request) {
		r.Header.Set("Origin", "http://evil.example.com")
	}
	resp := rpcOpt(t, ts, toks.full, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, evil)
	if resp.status != 403 {
		t.Errorf("a foreign Origin = %d, want 403", resp.status)
	}
	// The server's own host is fine, and so is no Origin at all.
	var host string
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, ts.URL+"/v1", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	host = req.URL.Host
	good := func(r *http.Request) {
		r.Header.Set("Origin", "http://"+host)
	}
	resp = rpcOpt(t, ts, toks.full, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, good)
	if resp.err != nil {
		t.Errorf("the server's own Origin = %s", resp.raw)
	}
}

func TestMCPNeedsAToken(t *testing.T) {
	_, ts, _ := mcpFixture(t)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, ts.URL+"/v1/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp, raw := do(t, req)
	problem(t, resp, raw, 401, v1.CodeUnauthorized)
}

const (
	rssWaiters = 50
	rssLoadURL = "NIGHTSHIFT_TEST_MCP_LOAD_URL"
)

func TestFiftyConcurrentWaitersStayWithinRSSBudget(t *testing.T) {
	runs, ts, _ := mcpFixture(t)
	runs.set(worker("w-a", "lead", v1.RunWorking))
	entered := make(chan struct{}, rssWaiters)
	runs.mu.Lock()
	runs.waits = entered
	runs.mu.Unlock()

	// Count the HTTP server's memory, not fifty HTTP clients and their RPC decoders.
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, "sh", "-c", `exec "$MCP_TEST_BINARY" -test.run=^TestMCPWaiterLoad$`)
	cmd.Env = append(os.Environ(), "MCP_TEST_BINARY="+binary, rssLoadURL+"="+ts.URL)
	runtime.GC()
	before := residentKiB(t)
	var group sync.WaitGroup
	defer group.Wait()
	group.Go(func() {
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("MCP waiter clients: %v\n%s", err, out)
		}
	})
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	for range rssWaiters {
		select {
		case <-entered:
		case <-deadline.C:
			cancel()
			t.Fatal("not all requests entered the backend wait")
		}
	}
	if growth := residentKiB(t) - before; growth > rssBudgetKiB {
		t.Errorf("active waits grew RSS by %d KiB, over %d KiB", growth, rssBudgetKiB)
	}
}

func TestMCPWaiterLoad(t *testing.T) {
	url := os.Getenv(rssLoadURL)
	if url == "" {
		return
	}
	ts := &httptest.Server{URL: url}
	var group sync.WaitGroup
	for range rssWaiters {
		group.Go(func() {
			resp := callTool(t, ts, token, "wait_for_workers", `{"workers":["w-a"],"timeout":3}`)
			text, failed := resp.text(t)
			if failed || !strings.HasPrefix(text, "timed out") {
				t.Errorf("waiter got %q, want a clean timeout", text)
			}
		})
	}
	group.Wait()
}

func residentKiB(t *testing.T) int {
	t.Helper()
	if runtime.GOOS != "linux" {
		return 0
	}
	raw, err := os.ReadFile("/proc/self/status")
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		if value, ok := strings.CutPrefix(line, "VmRSS:"); ok {
			fields := strings.Fields(value)
			if len(fields) == 2 && fields[1] == "kB" {
				if rss, err := strconv.Atoi(fields[0]); err == nil {
					return rss
				}
			}
		}
	}
	t.Fatal("/proc/self/status does not report VmRSS")
	return 0
}
