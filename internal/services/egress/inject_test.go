package egress

import (
	"net/http"
	"strings"
	"testing"
)

// injectRig is an engine with the given secret values, no files involved.
func injectRig(t *testing.T, secrets map[string]string) *SecretEngine {
	t.Helper()
	bindings := map[string]SecretBinding{}
	for name, value := range secrets {
		bindings[name] = SecretBinding{Value: value}
	}
	return newSecretEngine(bindings, func(string) ([]byte, error) { return nil, nil }, func(string) string { return "" })
}

func injectIntoHeader(t *testing.T, eng *SecretEngine, allowed []string, value string) string {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://api.example.test/", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Key", value)
	eng.injectRequest(req, allowed, nil, 0)
	return req.Header.Get("X-Key")
}

// A placeholder that is a prefix of another must never eat it: with FOO and
// FOO_BAR both active, the longer one wins at its own positions.
func TestAPrefixPlaceholderNeverEatsTheLongerOne(t *testing.T) {
	eng := injectRig(t, map[string]string{
		"FOO":     "short-value",
		"FOO_BAR": "long-value",
	})
	allowed := []string{"FOO", "FOO_BAR"}
	if got := injectIntoHeader(t, eng, allowed, "nightshift:secret:FOO_BAR"); got != "long-value" {
		t.Errorf("longer placeholder = %q, want %q", got, "long-value")
	}
	if got := injectIntoHeader(t, eng, allowed, "nightshift:secret:FOO"); got != "short-value" {
		t.Errorf("exact placeholder = %q, want %q", got, "short-value")
	}
}

// A credential value that happens to contain another placeholder's bytes
// must pass through untouched: the resolution scans the original input once,
// never what it already wrote.
func TestASwappedValueIsNeverRescanned(t *testing.T) {
	eng := injectRig(t, map[string]string{
		"FIRST":  "nightshift:secret:SECOND",
		"SECOND": "real-second-value",
	})
	got := injectIntoHeader(t, eng, []string{"FIRST", "SECOND"}, "nightshift:secret:FIRST")
	if got != "nightshift:secret:SECOND" {
		t.Errorf("value = %q, want the first credential's bytes exactly", got)
	}
}

// Both spellings of a query placeholder resolve: the raw colon and its
// percent-escaped form, each in a single pass.
func TestAQueryResolvesBothPlaceholderSpellings(t *testing.T) {
	eng := injectRig(t, map[string]string{"TOKEN": "real-token-value"})
	for _, raw := range []string{
		"key=nightshift:secret:TOKEN",
		"key=nightshift%3Asecret%3ATOKEN",
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://api.example.test/?"+raw, http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		eng.injectRequest(req, []string{"TOKEN"}, nil, 0)
		if !strings.Contains(req.URL.RawQuery, "real-token-value") {
			t.Errorf("query %q unresolved: %q", raw, req.URL.RawQuery)
		}
	}
}

// swapPlaceholders follows the same longest-match rule for proto bodies.
func TestProtoSwapsChooseTheLongestPlaceholder(t *testing.T) {
	eng := injectRig(t, map[string]string{
		"FOO":     "short-value",
		"FOO_BAR": "long-value",
	})
	active := eng.selectActiveSecrets([]string{"FOO", "FOO_BAR"}, nil)
	out, changed := swapPlaceholders([]byte("x nightshift:secret:FOO_BAR y"), active, map[string]resolvedAccount{})
	if !changed || !strings.Contains(string(out), "long-value") {
		t.Errorf("out = %q, want the longer placeholder resolved", out)
	}
}
