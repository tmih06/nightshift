package cluster

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
)

// fakeTokenSecret is the worker-link-tokens Secret behind an API server: a
// merge patch with a stale resourceVersion conflicts, and a null removes a key.
type fakeTokenSecret struct {
	mu        sync.Mutex
	rv        int
	data      map[string][]byte
	conflicts int // patches to refuse, writing rival's token first
	rival     string
	status    int // when set, every request answers with it
}

func (f *fakeTokenSecret) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.status != 0 {
		w.WriteHeader(f.status)
		return
	}
	if r.URL.Path != workerLinkSecretPath {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if r.Method == http.MethodPatch && !f.apply(w, r) {
		return
	}
	var secret workerLinkSecret
	secret.Metadata.ResourceVersion, secret.Data = strconv.Itoa(f.rv), f.data
	if err := json.NewEncoder(w).Encode(secret); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
	}
}

func (f *fakeTokenSecret) apply(w http.ResponseWriter, r *http.Request) bool {
	var patch struct {
		Metadata struct {
			ResourceVersion string `json:"resourceVersion"`
		} `json:"metadata"`
		Data map[string]*[]byte `json:"data"`
	}
	if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return false
	}
	if f.conflicts > 0 {
		f.conflicts--
		f.rv++
		for worker := range patch.Data {
			f.data[worker] = []byte(f.rival)
		}
		w.WriteHeader(http.StatusConflict)
		return false
	}
	if want := patch.Metadata.ResourceVersion; want != "" && want != strconv.Itoa(f.rv) {
		w.WriteHeader(http.StatusConflict)
		return false
	}
	f.rv++
	for worker, token := range patch.Data {
		if token == nil {
			delete(f.data, worker)
		} else {
			f.data[worker] = *token
		}
	}
	return true
}

func tokenClient(t *testing.T, f *fakeTokenSecret) *KubeClient {
	t.Helper()
	ts := httptest.NewServer(f)
	t.Cleanup(ts.Close)
	return &KubeClient{api: &kubeAPI{
		baseURL: ts.URL, hc: ts.Client(),
		readToken: func() ([]byte, error) { return []byte("test-token"), nil },
	}}
}

func TestWorkerLinkTokenIsMadeOnceAndDeleted(t *testing.T) {
	f := &fakeTokenSecret{data: map[string][]byte{}}
	kc := tokenClient(t, f)
	if _, err := kc.GetWorkerLinkToken(t.Context(), "wk-a"); !IsNotFound(err) {
		t.Fatalf("a worker with no token: %v, want not found", err)
	}
	made, err := kc.EnsureWorkerLinkToken(t.Context(), "wk-a")
	if err != nil || len(made) != 64 {
		t.Fatalf("Ensure = %q, %v, want 32 random bytes", made, err)
	}
	again, err := kc.EnsureWorkerLinkToken(t.Context(), "wk-a")
	if err != nil || again != made {
		t.Errorf("a retry made another token: %q, %v", again, err)
	}
	other, err := kc.EnsureWorkerLinkToken(t.Context(), "wk-b")
	if err != nil || other == made {
		t.Errorf("two workers share a token: %v", err)
	}
	if got, err := kc.GetWorkerLinkToken(t.Context(), "wk-a"); err != nil || got != made {
		t.Errorf("Get = %q, %v", got, err)
	}
	if err := kc.DeleteWorkerLinkToken(t.Context(), "wk-a"); err != nil {
		t.Fatal(err)
	}
	if _, err := kc.GetWorkerLinkToken(t.Context(), "wk-a"); !IsNotFound(err) {
		t.Errorf("a deleted token: %v, want not found", err)
	}
	if _, err := kc.GetWorkerLinkToken(t.Context(), "wk-b"); err != nil {
		t.Errorf("deleting one token lost another: %v", err)
	}
}

func TestWorkerLinkTokenWritersConvergeOnOne(t *testing.T) {
	f := &fakeTokenSecret{data: map[string][]byte{}, conflicts: 1, rival: "the-rivals-token"}
	got, err := tokenClient(t, f).EnsureWorkerLinkToken(t.Context(), "wk-a")
	if err != nil || got != "the-rivals-token" {
		t.Errorf("Ensure = %q, %v, want the token that won", got, err)
	}
}

func TestWorkerLinkTokenReportsAPIFailures(t *testing.T) {
	kc := tokenClient(t, &fakeTokenSecret{status: http.StatusForbidden})
	if _, err := kc.GetWorkerLinkToken(t.Context(), "wk-a"); err == nil || IsNotFound(err) {
		t.Errorf("Get = %v, want the refusal, not a missing token", err)
	}
	if _, err := kc.EnsureWorkerLinkToken(t.Context(), "wk-a"); err == nil {
		t.Error("Ensure made a token it could not store")
	}
	if err := kc.DeleteWorkerLinkToken(t.Context(), "wk-a"); err == nil {
		t.Error("Delete reported success on a refusal")
	}
}
