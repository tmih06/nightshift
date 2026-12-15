package openhands

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func fakeProbeClient() *http.Client {
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader("")),
			Request:    r,
		}, nil
	})}
}

func installFakeKubectl(t *testing.T) (dir, logPath, stdinPath string) {
	t.Helper()
	dir = t.TempDir()
	logPath = filepath.Join(dir, "calls.log")
	stdinPath = filepath.Join(dir, "stdin.log")
	testdata, err := filepath.Abs("testdata")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_KUBECTL_DIR", dir)
	t.Setenv("FAKE_KUBECTL_LOG", logPath)
	t.Setenv("FAKE_KUBECTL_STDIN", stdinPath)
	t.Setenv("FAKE_KUBECTL_TEST_ID", testID)
	t.Setenv("FAKE_KUBECTL_EXISTING_IDS", testID+","+strings.Repeat("a", 32))
	t.Setenv("PATH", testdata+string(os.PathListSeparator)+os.Getenv("PATH"))
	return dir, logPath, stdinPath
}

func writeInventoryFixture(t *testing.T, dir string, control, conversation bool) {
	t.Helper()
	items := make([]map[string]any, 0, 2)
	if control {
		items = append(items, map[string]any{
			"metadata": map[string]any{"name": controlClaimName, "annotations": map[string]string{"nightshift.dev/role": "control"}},
			"status":   map[string]any{"sandbox": map[string]string{"name": "control-pod"}},
		})
	}
	if conversation {
		items = append(items, map[string]any{
			"metadata": map[string]any{"name": "claim-existing", "annotations": map[string]string{
				"nightshift.dev/role":   "conversation",
				annotationConversations: testID + " , " + strings.Repeat("a", 32),
			}},
			"status": map[string]any{"sandbox": map[string]string{"name": "existing-pod"}},
		})
	}
	writeJSONFile(t, filepath.Join(dir, "claims.json"), map[string]any{"items": items})
	names := ""
	if control {
		names += controlClaimName + "\n"
	}
	if conversation {
		names += "claim-existing\n"
	}
	if err := os.WriteFile(filepath.Join(dir, "existing-claims"), []byte(names), 0o600); err != nil {
		t.Fatal(err)
	}
	writeJSONFile(t, filepath.Join(dir, "pods.json"), map[string]any{"items": []map[string]any{
		{"metadata": map[string]string{"name": "control-pod"}, "status": map[string]string{"phase": "Running", "podIP": "10.0.0.1"}},
		{"metadata": map[string]string{"name": "existing-pod"}, "status": map[string]string{"phase": "Running", "podIP": "10.0.0.2"}},
	}})
}

func writeJSONFile(t *testing.T, path string, value any) {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func newTestKubeStore(t *testing.T, control, conversation bool) (store *KubeStore, dir string) {
	t.Helper()
	dir, _, _ = installFakeKubectl(t)
	writeInventoryFixture(t, dir, control, conversation)
	return &KubeStore{Namespace: "nightshift", client: fakeProbeClient()}, dir
}

func TestKubeStoreInventoryLookupAndList(t *testing.T) {
	store, _ := newTestKubeStore(t, true, true)
	control, err := store.Control(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !control.Control || control.IP != "10.0.0.1" || control.Pod != "control-pod" {
		t.Fatalf("control = %#v", control)
	}
	sb, ok, err := store.Lookup(context.Background(), testID)
	if err != nil || !ok {
		t.Fatalf("lookup = %#v %v %v", sb, ok, err)
	}
	if sb.Claim != "claim-existing" || sb.IP != "10.0.0.2" || len(sb.ConversationIDs) != 2 {
		t.Fatalf("sandbox = %#v", sb)
	}
	list, err := store.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Claim != "claim-existing" {
		t.Fatalf("list = %#v", list)
	}
	if _, ok, err := store.Lookup(context.Background(), strings.Repeat("f", 32)); err != nil || ok {
		t.Fatalf("missing lookup ok=%v err=%v", ok, err)
	}
}

func readFixture(t *testing.T, dir, name string) string {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := root.Close(); err != nil {
			t.Errorf("close fixture root: %v", err)
		}
	}()
	raw, err := root.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestKubeStoreCreatesControlAndConversationClaims(t *testing.T) {
	store, dir := newTestKubeStore(t, false, false)
	control, err := store.Control(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if control.Claim != controlClaimName || control.Pod != "pod-"+controlClaimName {
		t.Fatalf("control = %#v", control)
	}
	sb, created, err := store.EnsureConversation(context.Background(), testID)
	if err != nil {
		t.Fatal(err)
	}
	if !created || sb.Claim != conversationClaimName(testID) || sb.IP != "10.0.0.8" {
		t.Fatalf("sandbox=%#v created=%v", sb, created)
	}
	raw := readFixture(t, dir, "stdin.log")
	if err != nil {
		t.Fatal(err)
	}
	text := raw
	if !strings.Contains(text, "name: "+controlClaimName) || !strings.Contains(text, testID) {
		t.Fatalf("applied manifests do not name control and conversation:\n%s", text)
	}
}

func TestKubeStoreReusesAnExistingConversationClaim(t *testing.T) {
	store, _ := newTestKubeStore(t, false, true)
	_, created, err := store.EnsureConversation(context.Background(), testID)
	if err != nil {
		t.Fatal(err)
	}
	if created {
		t.Fatal("an existing claim was reported as created")
	}
}

func TestConversationClaimNamesAreDeterministic(t *testing.T) {
	if got := conversationClaimName(strings.ToUpper(testID)); got != "ohc-"+strings.ReplaceAll(testID, "-", "") {
		t.Fatalf("uuid claim name = %q", got)
	}
	odd := "not a uuid"
	first := conversationClaimName(odd)
	if first != conversationClaimName(odd) || first == conversationClaimName(testID) {
		t.Fatal("non-uuid claim names are not deterministic and distinct")
	}
}

func TestKubeStoreCopiesStateBetweenPods(t *testing.T) {
	store, _ := newTestKubeStore(t, true, true)
	from := Sandbox{Pod: "control-pod"}
	to := Sandbox{Pod: "existing-pod"}
	if err := store.CopyState(context.Background(), from, to); err != nil {
		t.Fatal(err)
	}
	if err := store.CopyState(context.Background(), from, from); err != nil {
		t.Fatal(err)
	}
	if err := store.CopyState(context.Background(), Sandbox{}, to); err == nil {
		t.Fatal("a missing pod copied state")
	}
}

func TestKubeStoreAssociationRemovalAndDelete(t *testing.T) {
	store, dir := newTestKubeStore(t, false, true)
	child := strings.Repeat("b", 32)
	if err := store.Associate(context.Background(), "claim-existing", child); err != nil {
		t.Fatal(err)
	}
	if err := store.Associate(context.Background(), "claim-existing", child); err != nil {
		t.Fatal(err)
	}
	remaining, err := store.RemoveConversation(context.Background(), "claim-existing", testID)
	if err != nil {
		t.Fatal(err)
	}
	if remaining != 1 {
		t.Fatalf("remaining = %d, want 1", remaining)
	}
	if err := store.Delete(context.Background(), "claim-existing"); err != nil {
		t.Fatal(err)
	}
	raw := readFixture(t, dir, "calls.log")
	if err != nil {
		t.Fatal(err)
	}
	text := raw
	for _, want := range []string{"patch sandboxclaim claim-existing", "delete sandboxclaim claim-existing"} {
		if !strings.Contains(text, want) {
			t.Fatalf("kubectl calls lack %q:\n%s", want, text)
		}
	}
}

func TestKubeStoreProbeFailureMeansNotReady(t *testing.T) {
	store, _ := newTestKubeStore(t, false, false)
	store.client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return nil, fmt.Errorf("probe failed for %s", r.Host)
	})}
	if err := store.probe(context.Background(), "10.0.0.9"); err == nil {
		t.Fatal("a failed probe succeeded")
	}
	if _, ready := store.readySandbox(context.Background(), "missing", false); ready {
		t.Fatal("an unreachable sandbox is ready")
	}
}

func TestSplitIDsAndRecordOfClaim(t *testing.T) {
	if got := splitIDs(" one,, two ,, "); len(got) != 2 || got[0] != "one" || got[1] != "two" {
		t.Fatalf("ids = %#v", got)
	}
	var item claimJSON
	item.Metadata.Name = controlClaimName
	item.Metadata.Annotations = map[string]string{}
	if got := recordOfClaim(item); got.Role != "control" {
		t.Fatalf("role = %q", got.Role)
	}
}

func TestKubeStoreKubectlErrorIsWrapped(t *testing.T) {
	store, _ := newTestKubeStore(t, false, false)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := store.kubectl(ctx, nil, "get", "pods"); err == nil || !strings.Contains(err.Error(), "read or change OpenHands sandboxes") {
		t.Fatalf("kubectl error = %v", err)
	}
}
