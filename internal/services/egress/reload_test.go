package egress

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

// injected is the Authorization header after the engine answers one request
// carrying TOKEN's placeholder.
func injected(t *testing.T, p *Proxy) string {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://api.example.test/", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer nightshift:secret:TOKEN")
	p.policy.Load().engine.InjectRequest(req, []string{"TOKEN"})
	return req.Header.Get("Authorization")
}

func TestReloadSecretsSwapsRotatedFileValue(t *testing.T) {
	const placeholder = "nightshift:secret:TOKEN"
	file := filepath.Join(t.TempDir(), "REAL_TOKEN")
	if err := os.WriteFile(file, []byte("first-real-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		Rules: []Rule{{Name: "api", Hosts: []string{"api.example.test"}, Ports: []int{443}, Mode: ModeTunnel}},
		Secrets: map[string]SecretBinding{
			"TOKEN": {Placeholder: placeholder, File: file},
		},
	}
	p, err := NewProxy(cfg, Options{SkipAutoCA: true})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}

	if got, want := injected(t, p), "Bearer first-real-token"; got != want {
		t.Fatalf("before rotation: Authorization = %q, want %q", got, want)
	}
	if changed, err := p.ReloadSecrets(t.Context()); err != nil || changed {
		t.Fatalf("reload with no change = (%v, %v), want (false, nil)", changed, err)
	}

	if err := os.WriteFile(file, []byte("second-real-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	changed, err := p.ReloadSecrets(t.Context())
	if err != nil || !changed {
		t.Fatalf("reload after rotation = (%v, %v), want (true, nil)", changed, err)
	}
	if got, want := injected(t, p), "Bearer second-real-token"; got != want {
		t.Errorf("after rotation: Authorization = %q, want %q", got, want)
	}
}
