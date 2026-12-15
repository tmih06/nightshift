package openhands

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func writeJSONResponse(t *testing.T, w http.ResponseWriter, value any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(value); err != nil {
		t.Errorf("write test JSON: %v", err)
	}
}

func TestBatchConversationsWithNoIDsIsEmpty(t *testing.T) {
	h := newTestHandler(t, newFakeStore(), backendRouter{})
	w := request(t, h, http.MethodGet, "http://localhost/api/conversations", "")
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != "[]" {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
}

func TestCountConversationsSumsSandboxes(t *testing.T) {
	store := newFakeStore()
	id1 := "11111111-1111-1111-1111-111111111111"
	id2 := "22222222-2222-2222-2222-222222222222"
	store.add(id1)
	store.add(id2)
	backend := func(count int) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/conversations/count" {
				t.Errorf("backend path = %s", r.URL.Path)
			}
			writeJSONResponse(t, w, count)
		}))
	}
	one, two := backend(2), backend(3)
	defer one.Close()
	defer two.Close()
	h := newTestHandler(t, store, backendRouter{fakeIP(id1): one, fakeIP(id2): two})
	w := request(t, h, http.MethodGet, "http://localhost/api/conversations/count", "")
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != "5" {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
}

func TestUnloadConversationsSumsSandboxes(t *testing.T) {
	store := newFakeStore()
	id1 := "11111111-1111-1111-1111-111111111111"
	id2 := "22222222-2222-2222-2222-222222222222"
	store.add(id1)
	store.add(id2)
	backend := func(unloaded, pending int) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.URL.Path != "/api/conversations/unload" {
				t.Errorf("backend got %s %s", r.Method, r.URL.Path)
			}
			writeJSONResponse(t, w, map[string]int{"unloaded": unloaded, "trajectories_pending": pending})
		}))
	}
	one, two := backend(1, 2), backend(3, 4)
	defer one.Close()
	defer two.Close()
	h := newTestHandler(t, store, backendRouter{fakeIP(id1): one, fakeIP(id2): two})
	w := request(t, h, http.MethodPost, "http://localhost/api/conversations/unload", `{"conversation_ids":[]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	var got unloadAnswer
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Unloaded != 4 || got.TrajectoriesPending != 6 {
		t.Fatalf("unload = %#v", got)
	}
}

func TestSearchConversationsFollowsBackendAndFacadePages(t *testing.T) {
	store := newFakeStore()
	store.add(testID)
	first := "2026-01-01T00:00:00Z"
	second := "2026-01-02T00:00:00Z"
	pod := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page_id") == "backend-next" {
			writeJSONResponse(t, w, map[string]any{
				"items":        []map[string]any{{"id": testID, "created_at": second}},
				"next_page_id": nil,
				"broken_items": []any{map[string]any{"id": "broken"}},
			})
			return
		}
		writeJSONResponse(t, w, map[string]any{
			"items":        []map[string]any{{"id": testID, "created_at": first}},
			"next_page_id": "backend-next",
			"broken_items": []any{},
		})
	}))
	defer pod.Close()
	h := newTestHandler(t, store, backendRouter{fakeIP(testID): pod})
	w := request(t, h, http.MethodGet, "http://localhost/api/conversations/search?limit=1&sort_order=CREATED_AT_ASC", "")
	if w.Code != http.StatusOK {
		t.Fatalf("first status=%d body=%s", w.Code, w.Body.String())
	}
	var page conversationPage
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if page.NextPageID == nil || len(page.Items) != 1 || len(page.BrokenItems) != 1 {
		t.Fatalf("first page = %#v", page)
	}
	w = request(t, h, http.MethodGet, "http://localhost/api/conversations/search?limit=1&page_id="+*page.NextPageID, "")
	if w.Code != http.StatusOK {
		t.Fatalf("second status=%d body=%s", w.Code, w.Body.String())
	}
	page = conversationPage{}
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || page.NextPageID != nil {
		t.Fatalf("second page = %#v", page)
	}
}

func TestFacadePageTokensRejectForeignValues(t *testing.T) {
	h := newTestHandler(t, newFakeStore(), backendRouter{})
	foreign := base64.RawURLEncoding.EncodeToString([]byte(`{"o":-1}`))
	w := request(t, h, http.MethodGet, "http://localhost/api/conversations/search?page_id="+foreign, "")
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("foreign token status=%d", w.Code)
	}
	w = request(t, h, http.MethodGet, "http://localhost/api/conversations/search?limit=101", "")
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("large limit status=%d", w.Code)
	}
}

func TestConversationItemTimeHandlesInvalidShapes(t *testing.T) {
	if !conversationItemTime(json.RawMessage(`not json`), "created_at").IsZero() {
		t.Fatal("invalid JSON had a time")
	}
	if !conversationItemTime(json.RawMessage(`{"created_at":4}`), "created_at").IsZero() {
		t.Fatal("a non-string time had a time")
	}
	if !conversationItemTime(json.RawMessage(`{"created_at":"never"}`), "created_at").IsZero() {
		t.Fatal("an invalid time had a time")
	}
	if conversationItemTime(json.RawMessage(`{"created_at":"2026-01-01T00:00:00"}`), "created_at").IsZero() {
		t.Fatal("the backend's fractionalless time did not parse")
	}
}
