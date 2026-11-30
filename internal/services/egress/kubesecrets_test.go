package egress

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// fakeSecretSource is a SecretObjectSource driven by hand.
type fakeSecretSource struct {
	data map[string][]byte
	err  error
}

func (f *fakeSecretSource) SecretData(context.Context) (map[string][]byte, error) {
	return f.data, f.err
}

// poolFileSecret writes one pool file with one account holding token.
func poolFileSecret(t *testing.T, dir, token string) string {
	t.Helper()
	path := filepath.Join(dir, "POOL_TOKEN")
	body := fmt.Sprintf(`[{"name":"acct","label":"acct","token":%q}]`, token)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func poolOnlyConfig(poolFile string) Config {
	return Config{
		Rules:   []Rule{{Name: "api", Hosts: []string{"api.example.test"}, Ports: []int{443}, Mode: ModeTunnel}},
		Secrets: map[string]SecretBinding{"TOKEN": {Placeholder: "nightshift:secret:TOKEN", PoolFile: poolFile}},
	}
}

// A secret write reaches the API object at once, while the volume mirror
// lags minutes behind. The proxy must serve the API's values, or sandboxes
// keep sending the placeholder upstream until the kubelet catches up.
func TestTheAPIsSecretsReachRequestsBeforeTheVolumeCatchesUp(t *testing.T) {
	dir := t.TempDir()
	poolFile := poolFileSecret(t, dir, "stale-volume-token")
	source := &fakeSecretSource{data: map[string][]byte{
		"POOL_TOKEN": []byte(`[{"name":"acct","label":"acct","token":"fresh-api-token"}]`),
	}}
	p, err := NewProxy(poolOnlyConfig(poolFile), Options{SkipAutoCA: true, SecretSource: source})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	if got, want := injected(t, p, "nightshift:secret:TOKEN"), "Bearer fresh-api-token"; got != want {
		t.Errorf("initial engine = %q, want the API's %q, not the volume's stale value", got, want)
	}

	// Rotate the token in the API object only; the volume never catches up
	// during the test, as it does not for minutes in a cluster.
	source.data["POOL_TOKEN"] = []byte(`[{"name":"acct","label":"acct","token":"rotated-api-token"}]`)
	changed, err := p.ReloadSecrets(t.Context())
	if err != nil || !changed {
		t.Fatalf("reload after the API write = (%v, %v), want (true, nil)", changed, err)
	}
	if got, want := injected(t, p, "nightshift:secret:TOKEN"), "Bearer rotated-api-token"; got != want {
		t.Errorf("after the API write = %q, want %q", got, want)
	}
}

// A failed API read keeps the secrets already loaded: falling back to the
// volume could resurrect an older token over a newer one.
func TestReloadKeepsTheSecretsWhenTheAPIReadFails(t *testing.T) {
	dir := t.TempDir()
	poolFile := poolFileSecret(t, dir, "stale-volume-token")
	source := &fakeSecretSource{data: map[string][]byte{
		"POOL_TOKEN": []byte(`[{"name":"acct","label":"acct","token":"fresh-api-token"}]`),
	}}
	p, err := NewProxy(poolOnlyConfig(poolFile), Options{SkipAutoCA: true, SecretSource: source})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	source.err = errors.New("connection refused")
	if _, err := p.ReloadSecrets(t.Context()); err == nil {
		t.Fatal("reload with a failing API read must report the error")
	}
	if got, want := injected(t, p, "nightshift:secret:TOKEN"), "Bearer fresh-api-token"; got != want {
		t.Errorf("after a failed read = %q, want the last good %q, never the volume's stale value", got, want)
	}
}

// A secret the API does not have is absent, even when the volume or the
// environment still carries it: deleting an account must stop its use.
func TestAMissingAPISecretKeyConvergesToEmpty(t *testing.T) {
	dir := t.TempDir()
	poolFile := poolFileSecret(t, dir, "stale-volume-token")
	source := &fakeSecretSource{data: map[string][]byte{}}
	p, err := NewProxy(poolOnlyConfig(poolFile), Options{SkipAutoCA: true, SecretSource: source})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	if got := injected(t, p, "nightshift:secret:TOKEN"); got != "Bearer nightshift:secret:TOKEN" {
		t.Errorf("with no API data the placeholder must go through untouched, got %q", got)
	}
}

// The in-cluster source reads the secret object as the pod's service account.
func TestInClusterSecretSourceReadsTheSecretObject(t *testing.T) {
	var gotAuth, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotPath = r.Header.Get("Authorization"), r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		if _, err := fmt.Fprintf(w, `{"data":{"POOL_TOKEN":%q}}`, base64.StdEncoding.EncodeToString([]byte("pool-json"))); err != nil {
			t.Error(err)
		}
	}))
	defer srv.Close()
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("sa-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	src := &kubeSecretSource{api: srv.URL, tokenFile: tokenFile, namespace: "nightshift-egress", name: "egress-secrets", hc: srv.Client()}
	data, err := src.SecretData(t.Context())
	if err != nil {
		t.Fatalf("SecretData: %v", err)
	}
	if string(data["POOL_TOKEN"]) != "pool-json" {
		t.Errorf("POOL_TOKEN = %q, want the decoded value", data["POOL_TOKEN"])
	}
	if gotAuth != "Bearer sa-token" {
		t.Errorf("Authorization = %q, want the service account token", gotAuth)
	}
	wantPath := "/api/v1/namespaces/nightshift-egress/secrets/egress-secrets"
	if gotPath != wantPath {
		t.Errorf("path = %q, want %q", gotPath, wantPath)
	}
}

// A missing secret object is empty data, not an error: every key is gone.
func TestInClusterSecretSourceTreats404AsEmpty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("sa-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	src := &kubeSecretSource{api: srv.URL, tokenFile: tokenFile, namespace: "ns", name: "egress-secrets", hc: srv.Client()}
	data, err := src.SecretData(t.Context())
	if err != nil {
		t.Fatalf("404 must be empty data, got error %v", err)
	}
	if len(data) != 0 {
		t.Errorf("data = %v, want empty", data)
	}
}
