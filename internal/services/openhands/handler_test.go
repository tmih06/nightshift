package openhands

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

const (
	testKey = "session-key"
	testID  = "11111111-1111-1111-1111-111111111111"
)

type fakeStore struct {
	mu           sync.Mutex
	control      Sandbox
	sandboxes    map[string]Sandbox
	copies       int
	deleted      []string
	associations map[string][]string
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		control:      Sandbox{Claim: "control", Pod: "control", IP: "10.0.0.1", Control: true},
		sandboxes:    map[string]Sandbox{},
		associations: map[string][]string{},
	}
}

func fakeIP(id string) string {
	sum := 0
	for _, b := range []byte(id) {
		sum += int(b)
	}
	return fmt.Sprintf("10.0.0.%d", 2+sum%200)
}

func (f *fakeStore) add(id string) Sandbox {
	sb := Sandbox{Claim: "claim-" + id, Pod: "pod-" + id, IP: fakeIP(id), ConversationIDs: []string{id}}
	f.sandboxes[id] = sb
	return sb
}

func (f *fakeStore) Control(context.Context) (Sandbox, error) { return f.control, nil }

func (f *fakeStore) EnsureConversation(_ context.Context, id string) (Sandbox, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if sb, ok := f.sandboxes[id]; ok {
		return sb, false, nil
	}
	sb := f.add(id)
	return sb, true, nil
}

func (f *fakeStore) Lookup(_ context.Context, id string) (Sandbox, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	sb, ok := f.sandboxes[id]
	return sb, ok, nil
}

func (f *fakeStore) List(context.Context) ([]Sandbox, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	seen := map[string]bool{}
	var out []Sandbox
	for _, sb := range f.sandboxes {
		if !seen[sb.Claim] {
			seen[sb.Claim] = true
			out = append(out, sb)
		}
	}
	return out, nil
}

func (f *fakeStore) CopyState(context.Context, Sandbox, Sandbox) error {
	f.mu.Lock()
	f.copies++
	f.mu.Unlock()
	return nil
}

func (f *fakeStore) Associate(_ context.Context, claim, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.associations[claim] = append(f.associations[claim], id)
	for _, sb := range f.sandboxes {
		if sb.Claim == claim {
			sb.ConversationIDs = append(sb.ConversationIDs, id)
			f.sandboxes[id] = sb
			break
		}
	}
	return nil
}

func (f *fakeStore) RemoveConversation(_ context.Context, claim, id string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	seen := map[string]bool{}
	for _, sb := range f.sandboxes {
		if sb.Claim == claim && !seen[sb.Claim] {
			seen[sb.Claim] = true
			remaining := 0
			for _, existing := range sb.ConversationIDs {
				if existing != id {
					remaining++
				}
			}
			return remaining, nil
		}
	}
	return 0, nil
}

func (f *fakeStore) Delete(_ context.Context, claim string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, claim)
	return nil
}

type backendRouter map[string]*httptest.Server

func (r backendRouter) RoundTrip(req *http.Request) (*http.Response, error) {
	server := r[req.URL.Hostname()]
	if server == nil {
		return nil, fmt.Errorf("no backend for %s", req.URL.Hostname())
	}
	target, err := url.Parse(server.URL)
	if err != nil {
		return nil, err
	}
	clone := req.Clone(req.Context())
	clone.URL.Scheme = target.Scheme
	clone.URL.Host = target.Host
	return http.DefaultTransport.RoundTrip(clone)
}

func newTestHandler(t *testing.T, store *fakeStore, backends backendRouter) *Handler {
	t.Helper()
	h, err := NewHandler(testKey, store)
	if err != nil {
		t.Fatal(err)
	}
	h.transport = backends
	return h
}

func request(t *testing.T, h *Handler, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	var reader *strings.Reader
	if body == "" {
		reader = strings.NewReader("")
	} else {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequestWithContext(context.Background(), method, target, reader)
	req.Header.Set("X-Session-API-Key", testKey)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestTheFacadeRequiresTheOpenHandsSessionKey(t *testing.T) {
	h, err := NewHandler(testKey, newFakeStore())
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "http://localhost/server_info", http.NoBody)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", w.Code)
	}
}

func TestServerGlobalEndpointsUseTheControlSandbox(t *testing.T) {
	var gotPath string
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write([]byte(`{"ok":true}`)); err != nil {
			t.Errorf("write control response: %v", err)
		}
	}))
	defer control.Close()
	h := newTestHandler(t, newFakeStore(), backendRouter{"10.0.0.1": control})
	w := request(t, h, http.MethodGet, "http://localhost/server_info", "")
	if w.Code != http.StatusOK || gotPath != "/server_info" || !strings.Contains(w.Body.String(), `"ok":true`) {
		t.Fatalf("status=%d path=%s body=%s", w.Code, gotPath, w.Body.String())
	}
}

func TestCreateClaimsACopiesSettingsToAConversationSandbox(t *testing.T) {
	store := newFakeStore()
	var createdID string
	pod := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/conversations" || r.Method != http.MethodPost {
			t.Errorf("backend got %s %s", r.Method, r.URL.Path)
		}
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode create: %v", err)
		}
		id, ok := payload["conversation_id"].(string)
		if !ok {
			t.Errorf("conversation_id is %T, want string", payload["conversation_id"])
		}
		createdID = id
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		if err := json.NewEncoder(w).Encode(map[string]any{"id": createdID}); err != nil {
			t.Errorf("write create response: %v", err)
		}
	}))
	defer pod.Close()
	h := newTestHandler(t, store, backendRouter{fakeIP(testID): pod})
	body := `{"conversation_id":"` + testID + `","workspace":{"working_dir":"workspace/project"}}`
	w := request(t, h, http.MethodPost, "http://localhost/api/conversations", body)
	if w.Code != http.StatusCreated || createdID != testID {
		t.Fatalf("status=%d created=%q body=%s", w.Code, createdID, w.Body.String())
	}
	if store.copies != 1 {
		t.Fatalf("copies = %d, want 1", store.copies)
	}
	if _, ok := store.sandboxes[testID]; !ok {
		t.Fatal("the conversation was not given a sandbox")
	}
}

func TestCreateOpenCodeConversationUsesTheSandboxLauncher(t *testing.T) {
	store := newFakeStore()
	var command []any
	var model string
	pod := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode create: %v", err)
		}
		settings, settingsOK := payload["agent_settings"].(map[string]any)
		if !settingsOK {
			t.Errorf("agent_settings is %T, want an object", payload["agent_settings"])
		}
		var commandOK bool
		command, commandOK = settings["acp_command"].([]any)
		if !commandOK {
			t.Errorf("acp_command is %T, want a list", settings["acp_command"])
		}
		modelValue, modelOK := settings["acp_model"].(string)
		if !modelOK {
			t.Errorf("acp_model is %T, want a string", settings["acp_model"])
		}
		model = modelValue
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		if err := json.NewEncoder(w).Encode(map[string]any{"id": testID}); err != nil {
			t.Errorf("write create response: %v", err)
		}
	}))
	defer pod.Close()
	h := newTestHandler(t, store, backendRouter{fakeIP(testID): pod})
	body := `{"conversation_id":"` + testID + `","agent_settings":{"acp_server":"opencode",` +
		`"acp_command":["npx","-y","opencode-ai@1.18.23","acp"]}}`
	w := request(t, h, http.MethodPost, "http://localhost/api/conversations", body)
	if w.Code != http.StatusCreated {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if len(command) != 1 || command[0] != openCodeLauncher {
		t.Fatalf("acp_command = %#v, want the sandbox launcher", command)
	}
	if model != openCodeModel {
		t.Fatalf("acp_model = %q, want %q", model, openCodeModel)
	}
}

func TestACPModelsUsesTheSandboxLauncherAndFreeModel(t *testing.T) {
	var commands [][]any
	responses := make([]string, 0, 3)
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode models: %v", err)
		}
		settings, settingsOK := payload["agent_settings"].(map[string]any)
		if !settingsOK {
			t.Errorf("agent_settings is %T, want an object", payload["agent_settings"])
		}
		command, commandOK := settings["acp_command"].([]any)
		if !commandOK {
			t.Errorf("acp_command is %T, want a list", settings["acp_command"])
		}
		commands = append(commands, command)
		w.Header().Set("Content-Type", "application/json")
		response := map[string]any{
			"current_model_id": "opencode/big-pickle",
			"available_models": []any{
				map[string]any{"model_id": openCodeModel},
				map[string]any{"model_id": "opencode-go/gpt-5.6-luna"},
			},
			"efforts_by_model": map[string]any{openCodeModel: []any{}, "opencode-go/gpt-5.6-luna": []any{}},
			"error":            nil,
		}
		if err := json.NewEncoder(w).Encode(response); err != nil {
			t.Errorf("write models response: %v", err)
		}
	}))
	defer control.Close()
	h := newTestHandler(t, newFakeStore(), backendRouter{"10.0.0.1": control})
	bodies := []string{
		`{"agent_settings":{"acp_server":"opencode","acp_command":["npx","-y","opencode-ai@1.18.23","acp"]}}`,
		`{"agent_settings":{"acp_server":"opencode","acp_command":["sh","-c","custom"]}}`,
		`{"agent_settings":{"acp_server":"claude-code","acp_command":["npx","claude"]}}`,
	}
	for _, body := range bodies {
		w := request(t, h, http.MethodPost, "http://localhost/api/acp/models", body)
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		responses = append(responses, w.Body.String())
	}
	if len(commands) != 3 || len(commands[0]) != 1 || commands[0][0] != openCodeLauncher {
		t.Fatalf("default OpenCode command = %#v", commands)
	}
	if len(commands[1]) != 3 || commands[1][0] != "sh" || len(commands[2]) != 2 || commands[2][0] != "npx" {
		t.Fatalf("custom or non-OpenCode commands changed: %#v", commands)
	}
	var openCodeResponse struct {
		Current string           `json:"current_model_id"`
		Models  []map[string]any `json:"available_models"`
	}
	if err := json.Unmarshal([]byte(responses[0]), &openCodeResponse); err != nil {
		t.Fatal(err)
	}
	if openCodeResponse.Current != openCodeModel || len(openCodeResponse.Models) != 1 ||
		openCodeResponse.Models[0]["model_id"] != openCodeModel {
		t.Fatalf("OpenCode models were not pinned to the free model: %s", responses[0])
	}
	var otherResponse struct {
		Current string           `json:"current_model_id"`
		Models  []map[string]any `json:"available_models"`
	}
	if err := json.Unmarshal([]byte(responses[2]), &otherResponse); err != nil {
		t.Fatal(err)
	}
	if otherResponse.Current != "opencode/big-pickle" || len(otherResponse.Models) != 2 {
		t.Fatalf("non-OpenCode models changed: %s", responses[2])
	}
}

func TestBatchConversationsMergesSandboxesInInputOrder(t *testing.T) {
	store := newFakeStore()
	id1 := "11111111-1111-1111-1111-111111111111"
	id2 := "22222222-2222-2222-2222-222222222222"
	missing := "33333333-3333-3333-3333-333333333333"
	store.add(id1)
	store.add(id2)
	backend := func(label string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			out := make([]any, 0, len(r.URL.Query()["ids"]))
			for _, id := range r.URL.Query()["ids"] {
				out = append(out, map[string]any{"id": id, "title": label})
			}
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(out); err != nil {
				t.Errorf("write batch response: %v", err)
			}
		}))
	}
	one, two := backend("one"), backend("two")
	defer one.Close()
	defer two.Close()
	h := newTestHandler(t, store, backendRouter{fakeIP(id1): one, fakeIP(id2): two})
	target := "http://localhost/api/conversations?ids=" + id1 + "&ids=" + id2 + "&ids=" + missing
	w := request(t, h, http.MethodGet, target, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	var got []map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0]["id"] != id1 || got[1]["id"] != id2 || got[2] != nil {
		t.Fatalf("batch = %#v", got)
	}
}

func TestSearchConversationsMergesSortedPages(t *testing.T) {
	store := newFakeStore()
	id1 := "11111111-1111-1111-1111-111111111111"
	id2 := "22222222-2222-2222-2222-222222222222"
	store.add(id1)
	store.add(id2)
	backend := func(id, created string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(map[string]any{
				"items":        []map[string]any{{"id": id, "created_at": created}},
				"next_page_id": nil,
				"broken_items": []any{},
			}); err != nil {
				t.Errorf("write search response: %v", err)
			}
		}))
	}
	one := backend(id1, "2026-01-01T00:00:00Z")
	two := backend(id2, "2026-01-02T00:00:00Z")
	defer one.Close()
	defer two.Close()
	h := newTestHandler(t, store, backendRouter{fakeIP(id1): one, fakeIP(id2): two})
	w := request(t, h, http.MethodGet, "http://localhost/api/conversations/search", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	var page struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 2 || page.Items[0]["id"] != id2 || page.Items[1]["id"] != id1 {
		t.Fatalf("items = %#v", page.Items)
	}
}

func TestDeleteRemovesAnEmptyConversationsClaim(t *testing.T) {
	store := newFakeStore()
	store.add(testID)
	pod := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write([]byte(`{}`)); err != nil {
			t.Errorf("write delete response: %v", err)
		}
	}))
	defer pod.Close()
	h := newTestHandler(t, store, backendRouter{fakeIP(testID): pod})
	w := request(t, h, http.MethodDelete, "http://localhost/api/conversations/"+testID, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if len(store.deleted) != 1 || store.deleted[0] != "claim-"+testID {
		t.Fatalf("deleted = %#v", store.deleted)
	}
}

func TestAChildConversationIsRecordedOnItsParentsSandbox(t *testing.T) {
	store := newFakeStore()
	store.add(testID)
	child := "22222222-2222-2222-2222-222222222222"
	pod := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		if err := json.NewEncoder(w).Encode(map[string]any{"conversation_id": child, "parent_conversation_id": testID}); err != nil {
			t.Errorf("write child response: %v", err)
		}
	}))
	defer pod.Close()
	h := newTestHandler(t, store, backendRouter{fakeIP(testID): pod})
	w := request(t, h, http.MethodPost, "http://localhost/api/conversations/"+testID+"/children", `{"task":"inspect"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if got := store.associations["claim-"+testID]; len(got) != 1 || got[0] != child {
		t.Fatalf("associations = %#v", store.associations)
	}
	if _, ok := store.sandboxes[child]; !ok {
		t.Fatal("the child cannot be routed")
	}
}

func TestAnUpgradeHeaderDoesNotBypassTheSessionKey(t *testing.T) {
	store := newFakeStore()
	h := newTestHandler(t, store, backendRouter{})
	w := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "http://facade/api/settings", http.NoBody)
	req.Header.Set("Upgrade", "websocket")
	h.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("upgrade on a non-event path = %d, want 401", w.Code)
	}
}
