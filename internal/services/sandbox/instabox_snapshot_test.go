package sandbox

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	v1 "github.com/tmih06/nightshift/api/v1"
)

func TestInstaBoxSnapshotChoiceSurvivesCreateRecovery(t *testing.T) {
	digest := strings.Repeat("a", 64)
	var mu sync.Mutex
	var requests []string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/snapshots":
			if err := json.NewEncoder(w).Encode(map[string][]instaSnapshot{"snapshots": {{
				ID: "sn_base", Name: instaSnapshotPrefix + digest, Description: instaSnapshotDescription, Status: "ready",
			}}}); err != nil {
				t.Errorf("encode snapshot response: %v", err)
			}
		case instaMachines:
			var body struct{ SnapshotID string }
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.SnapshotID != "sn_base" {
				t.Errorf("create from pinned snapshot: %+v, %v", body, err)
			}
			mu.Lock()
			requests = append(requests, r.Header.Get(instaIdempotency))
			first := len(requests) == 1
			mu.Unlock()
			if first {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			serveFakeJSON(t, w, `{"state":"succeeded","machine":{"id":"box","state":"running"}}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer s.Close()
	p := NewInstaBox("fake", &StartLimits{}, digest)
	p.http.base = s.URL
	r := testRegistry(t, filepath.Join(t.TempDir(), "registry.sqlite"), &fakeProvider{}, nil)
	t.Cleanup(func() {
		if err := r.Close(); err != nil {
			t.Errorf("close registry: %v", err)
		}
	})
	r.SetProviderResolver(func(context.Context, string) (Provider, error) { return p, nil })
	item, err := r.CreateWorkspace(t.Context(), v1.WorkspaceRequest{Repo: "org/repo", SandboxAccountID: "remote"})
	if err != nil || item.Status != unresolvedStatus {
		t.Errorf("first create = %+v, %v", item, err)
		return
	}
	p.bundleDigest = strings.Repeat("b", 64)
	if err := r.Reconcile(t.Context()); err != nil {
		t.Errorf("reconcile pinned snapshot: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 2 || requests[0] != requests[1] || !strings.HasSuffix(requests[0], "-snapshot") {
		t.Errorf("idempotency keys = %v", requests)
	}
}

func TestInstaBoxSelectsOnlyMatchingPrivateRuntimeSnapshot(t *testing.T) {
	digest := strings.Repeat("a", 64)
	name := instaSnapshotPrefix + digest
	base := instaSnapshot{ID: "sn_base", Name: name, Status: "ready", Description: instaSnapshotDescription}
	for _, tc := range []struct {
		name string
		edit func(*instaSnapshot)
		want string
	}{
		{name: "matching", edit: func(*instaSnapshot) {}, want: base.ID},
		{name: "pending", edit: func(row *instaSnapshot) { row.Status = "pending" }},
		{name: "older digest", edit: func(row *instaSnapshot) { row.Name += "b" }},
		{name: "foreign", edit: func(row *instaSnapshot) { row.Description = "user snapshot" }},
		{name: "public", edit: func(row *instaSnapshot) { row.Visibility = "community" }},
		{name: "includes storage", edit: func(row *instaSnapshot) { size := int64(0); row.DataBytes = &size }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := base
			tc.edit(&row)
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/v1/snapshots" {
					t.Errorf("unexpected snapshot request: %s %s", r.Method, r.URL.Path)
				}
				if err := json.NewEncoder(w).Encode(map[string][]instaSnapshot{"snapshots": {row}}); err != nil {
					t.Errorf("encode snapshot response: %v", err)
				}
			}))
			defer s.Close()
			p := NewInstaBox("fake", &StartLimits{}, strings.ToUpper(digest))
			p.http.base = s.URL
			if got := p.runtimeSnapshot(t.Context()); got != tc.want {
				t.Errorf("runtime snapshot = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestInstaBoxSnapshotFallbackOnlyAfterDefiniteRejection(t *testing.T) {
	for _, tc := range []struct {
		name            string
		first           int
		failedOperation bool
		wantKeys        []string
		wantSuccess     bool
	}{
		{"snapshot ready", 200, false, []string{"marker-snapshot"}, true},
		{"snapshot missing", 404, false, []string{"marker-snapshot", "marker"}, true},
		{"snapshot rejected", 400, false, []string{"marker-snapshot", "marker"}, true},
		{"limit", 429, false, []string{"marker-snapshot"}, false},
		{"ambiguous error", 503, false, []string{"marker-snapshot"}, false},
		{"accepted but failed operation", 200, true, []string{"marker-snapshot"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keys := make(chan string, 2)
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				key := r.Header.Get(instaIdempotency)
				keys <- key
				var request struct {
					Name     string `json:"name"`
					Snapshot string `json:"snapshotId"`
					Template string `json:"templateId"`
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Name != "marker" ||
					r.Method != http.MethodPost || r.URL.Path != instaMachines {
					t.Errorf("invalid create: %+v, %v", request, err)
				}
				switch {
				case key == "marker-snapshot":
					if request.Snapshot != "sn_base" || request.Template != "" {
						t.Errorf("create from snapshot: %+v", request)
					}
					switch {
					case tc.first != 200:
						w.WriteHeader(tc.first)
						return
					case tc.failedOperation:
						serveFakeJSON(t, w, `{"state":"failed","machineId":"box"}`)
						return
					}
				case request.Template != "agent-browser" || request.Snapshot != "":
					t.Errorf("template fallback: %+v", request)
				}
				serveFakeJSON(t, w, `{"state":"succeeded","machine":{"id":"box","state":"running"}}`)
			}))
			defer s.Close()
			p := NewInstaBox("fake", &StartLimits{}, "")
			p.http.base = s.URL
			got, err := p.Create(t.Context(), Provision{AccountID: "test", IdempotencyKey: "marker",
				SnapshotID: "sn_base", Spec: v1.WorkspaceRequest{Repo: "org/repo"}})
			if (err == nil) != tc.wantSuccess || tc.wantSuccess && got.Lease.State != stateReady {
				t.Errorf("create = %+v, %v", got, err)
			}
			close(keys)
			var gotKeys []string
			for key := range keys {
				gotKeys = append(gotKeys, key)
			}
			if !slices.Equal(gotKeys, tc.wantKeys) {
				t.Errorf("create keys = %v, want %v", gotKeys, tc.wantKeys)
			}
		})
	}
}
