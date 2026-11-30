package egress

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// mutableSource is a SecretObjectSource a test can rewrite.
type mutableSource struct {
	mu   sync.Mutex
	data map[string][]byte
}

func (m *mutableSource) SecretData(context.Context) (map[string][]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string][]byte, len(m.data))
	for k, v := range m.data {
		out[k] = v
	}
	return out, nil
}

func (m *mutableSource) put(key, value string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data[key] = []byte(value)
}

// mappingsJSON is the CUSTOM_MAPPINGS blob for entries.
func mappingsJSON(t *testing.T, entries ...map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// mappingEntry is one CUSTOM_MAPPINGS entry as the vault writes it.
func mappingEntry(name, value string, hosts []string, ports []int) map[string]any {
	e := map[string]any{"name": name, "value": value, "hosts": hosts}
	if len(ports) > 0 {
		e["ports"] = ports
	}
	return e
}

// writeString answers a handler's write, failing the test if it errors.
func writeString(t *testing.T, w http.ResponseWriter, s string) {
	t.Helper()
	if _, err := io.WriteString(w, s); err != nil {
		t.Error(err)
	}
}

// readClose reads the whole answer and closes it, checking both errors.
func readClose(t *testing.T, resp *http.Response) []byte {
	t.Helper()
	body, err := io.ReadAll(resp.Body)
	if cerr := resp.Body.Close(); cerr != nil {
		t.Errorf("close the answer: %v", cerr)
	}
	if err != nil {
		t.Fatalf("read the answer: %v", err)
	}
	return body
}

// testPlaceholder is the one credential every rig request carries.
const testPlaceholder = "nightshift:secret:NIGHTSHIFT_TEST_API_KEY"

// customRig is a proxy behind a client that trusts its CA, in front of a TLS
// upstream on loopback. blockPrivate is off so the upstream can be loopback,
// as in the other MITM tests.
type customRig struct {
	proxy    *Proxy
	source   *mutableSource
	client   *http.Client
	upstream *httptest.Server
	host     string
	port     int
}

func newCustomRig(t *testing.T, handler http.HandlerFunc, staticRules ...Rule) *customRig {
	t.Helper()
	upstream := httptest.NewTLSServer(handler)
	t.Cleanup(upstream.Close)
	u, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	host, portStr, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}
	if len(staticRules) == 0 {
		staticRules = []Rule{{Name: "elsewhere", Hosts: []string{"elsewhere.example.test"}, Ports: []int{443}, Mode: ModeTunnel}}
	}

	ca, _, _, err := GenerateCA("Test Proxy CA")
	if err != nil {
		t.Fatal(err)
	}
	source := &mutableSource{data: map[string][]byte{}}
	cfg := Config{
		BlockPrivateIPs: boolPtr(false),
		ScrubResponses:  boolPtr(true),
		Rules:           staticRules,
		Secrets:         map[string]SecretBinding{},
	}
	upstreamPool := x509.NewCertPool()
	upstreamPool.AddCert(upstream.Certificate())
	proxy, err := NewProxy(cfg, Options{
		CA:           ca,
		UpstreamTLS:  &tls.Config{RootCAs: upstreamPool},
		SecretSource: source,
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	proxySrv := httptest.NewServer(proxy)
	t.Cleanup(proxySrv.Close)
	proxyURL, err := url.Parse(proxySrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca.CertPEM()) {
		t.Fatal("append proxy CA")
	}
	client := &http.Client{
		Transport: &http.Transport{
			Proxy:           http.ProxyURL(proxyURL),
			TLSClientConfig: &tls.Config{RootCAs: pool},
		},
	}
	return &customRig{proxy: proxy, source: source, client: client, upstream: upstream, host: host, port: port}
}

// getThroughProxy sends one request with the placeholder in X-Api-Key. The
// error is returned with the response: a denied CONNECT answers before any
// response exists, so the client reports it as an error.
func (r *customRig) getThroughProxy(t *testing.T) (*http.Response, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, r.upstream.URL+"/", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Api-Key", testPlaceholder)
	return r.client.Do(req)
}

func (r *customRig) putMapping(t *testing.T, entries ...map[string]any) {
	t.Helper()
	r.source.put("CUSTOM_MAPPINGS", mappingsJSON(t, entries...))
}

func TestACustomMappingSwapsItsPlaceholderOnItsHosts(t *testing.T) {
	const (
		realKey = "sk-live-custom-key-1234567890"
		ph      = "nightshift:secret:NIGHTSHIFT_TEST_API_KEY"
	)
	var gotKey string
	rig := newCustomRig(t, func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("X-Api-Key")
		writeString(t, w, "ok")
	})

	// Before the object carries the mapping the host is not even allowed: the
	// CONNECT itself is denied.
	resp, err := rig.getThroughProxy(t)
	if err == nil {
		if cerr := resp.Body.Close(); cerr != nil {
			t.Errorf("close the answer: %v", cerr)
		}
		t.Fatalf("before the mapping: status = %d, want the CONNECT denied", resp.StatusCode)
	}

	rig.putMapping(t, mappingEntry("NIGHTSHIFT_TEST_API_KEY", realKey, []string{rig.host}, []int{rig.port}))
	changed, err := rig.proxy.ReloadSecrets(t.Context())
	if err != nil || !changed {
		t.Fatalf("reload after the mapping arrived = (%v, %v), want (true, nil)", changed, err)
	}

	resp, err = rig.getThroughProxy(t)
	if err != nil {
		t.Fatalf("through the mapping: %v", err)
	}
	body := readClose(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("through the mapping: status = %d (%q), want 200", resp.StatusCode, string(body))
	}
	if gotKey != realKey {
		t.Errorf("upstream X-Api-Key = %q, want the real key", gotKey)
	}
}

func TestACustomMappingsKeyIsScrubbedFromReplies(t *testing.T) {
	const realKey = "sk-live-custom-echo-able-key"
	rig := newCustomRig(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Leak", realKey)
		writeString(t, w, "echo: "+realKey)
	})
	rig.putMapping(t, mappingEntry("NIGHTSHIFT_TEST_API_KEY", realKey, []string{rig.host}, []int{rig.port}))
	if _, err := rig.proxy.ReloadSecrets(t.Context()); err != nil {
		t.Fatalf("reload: %v", err)
	}

	resp, err := rig.getThroughProxy(t)
	if err != nil {
		t.Fatalf("echo through the mapping: %v", err)
	}
	body := readClose(t, resp)
	if strings.Contains(string(body), realKey) || strings.Contains(resp.Header.Get("X-Leak"), realKey) {
		t.Errorf("the real key came back: header %q, body %q", resp.Header.Get("X-Leak"), string(body))
	}
	if !strings.Contains(string(body), redactedMarker) {
		t.Errorf("body = %q, want it redacted", string(body))
	}
}

func TestACustomMappingNeverOverridesAShippedRule(t *testing.T) {
	const (
		realKey = "sk-live-should-not-arrive"
		ph      = "nightshift:secret:NIGHTSHIFT_TEST_API_KEY"
	)
	var gotKey string
	rig := newCustomRig(t, func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("X-Api-Key")
		writeString(t, w, "ok")
	}, Rule{
		// A shipped rule already owns the host and binds nothing. The
		// upstream's host is only known once it runs, so patch it in below.
		Name: "shipped", Hosts: []string{"placeholder.invalid"}, Ports: []int{443}, Mode: ModeMITM,
	})
	// Point the shipped rule at the upstream, as a static policy would.
	rig.proxy.cfg.Rules[0].Hosts = []string{rig.host}
	rig.proxy.cfg.Rules[0].Ports = []int{rig.port}
	if _, err := rig.proxy.ReloadSecrets(t.Context()); err != nil {
		t.Fatalf("reload: %v", err)
	}

	rig.putMapping(t, mappingEntry("NIGHTSHIFT_TEST_API_KEY", realKey, []string{rig.host}, []int{rig.port}))
	if _, err := rig.proxy.ReloadSecrets(t.Context()); err != nil {
		t.Fatalf("reload: %v", err)
	}

	resp, err := rig.getThroughProxy(t)
	if err != nil {
		t.Fatalf("through the shipped rule: %v", err)
	}
	if cerr := resp.Body.Close(); cerr != nil {
		t.Errorf("close the answer: %v", cerr)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if gotKey != ph {
		t.Errorf("upstream X-Api-Key = %q, want the untouched placeholder: shipped rules win", gotKey)
	}
}

func TestAnInvalidCustomMappingKeepsTheLastGoodPolicy(t *testing.T) {
	const realKey = "sk-live-survives-bad-write"
	var gotKey string
	rig := newCustomRig(t, func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("X-Api-Key")
		writeString(t, w, "ok")
	})
	rig.putMapping(t, mappingEntry("NIGHTSHIFT_TEST_API_KEY", realKey, []string{rig.host}, []int{rig.port}))
	if _, err := rig.proxy.ReloadSecrets(t.Context()); err != nil {
		t.Fatalf("reload the good blob: %v", err)
	}

	rig.putMapping(t,
		mappingEntry("NIGHTSHIFT_TEST_API_KEY", "sk-live-other", []string{rig.host}, []int{rig.port}),
		mappingEntry("not a valid name!", "other", []string{"ok.example.com"}, nil))
	changed, err := rig.proxy.ReloadSecrets(t.Context())
	if err == nil {
		t.Fatalf("reload of an invalid blob = (%v, nil), want an error", changed)
	}

	// The good mapping still swaps.
	resp, err := rig.getThroughProxy(t)
	if err != nil {
		t.Fatalf("after the bad write: %v", err)
	}
	if cerr := resp.Body.Close(); cerr != nil {
		t.Errorf("close the answer: %v", cerr)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("after the bad write: status = %d, want 200", resp.StatusCode)
	}
	if gotKey != realKey {
		t.Errorf("after the bad write: upstream X-Api-Key = %q, want the last good key", gotKey)
	}
}

func TestACustomMappingCanNotTakeAReservedName(t *testing.T) {
	rig := newCustomRig(t, func(w http.ResponseWriter, _ *http.Request) {
		writeString(t, w, "ok")
	})
	for _, name := range []string{"POOL_DEVIN_ACCESS_TOKEN", "REAL_DEVIN_ACCESS_TOKEN", "CUSTOM_MAPPINGS"} {
		rig.putMapping(t, mappingEntry(name, "sk-live-x", []string{"ok.example.com"}, nil))
		if changed, err := rig.proxy.ReloadSecrets(t.Context()); err == nil {
			t.Errorf("a mapping named %s = (%v, nil), want an error", name, changed)
		}
	}
}

func TestParseCustomMappingsValidation(t *testing.T) {
	good := `[{"name":"NIGHTSHIFT_TEST_API_KEY","value":"sk-live","hosts":["api.example.com"]}]`
	ms, err := parseCustomMappings([]byte(good), map[string]bool{})
	if err != nil {
		t.Fatalf("parse good blob: %v", err)
	}
	if len(ms) != 1 || ms[0].Name != "NIGHTSHIFT_TEST_API_KEY" {
		t.Fatalf("parsed = %+v", ms)
	}
	if fmt.Sprint(ms[0].Ports) != "[80 443]" {
		t.Errorf("default ports = %v, want [80 443]", ms[0].Ports)
	}

	cases := map[string]string{
		"empty name":     `[{"name":"","value":"v","hosts":["h.com"]}]`,
		"name chars":     `[{"name":"bad name","value":"v","hosts":["h.com"]}]`,
		"reserved REAL_": `[{"name":"REAL_X","value":"v","hosts":["h.com"]}]`,
		"empty value":    `[{"name":"X","value":"","hosts":["h.com"]}]`,
		"too short":      `[{"name":"X","value":"abc","hosts":["h.com"]}]`,
		"value newline":  `[{"name":"X","value":"a\nb","hosts":["h.com"]}]`,
		"no hosts":       `[{"name":"X","value":"v","hosts":[]}]`,
		"bad host":       `[{"name":"X","value":"v","hosts":["bad host!"]}]`,
		"host wildcard":  `[{"name":"X","value":"v","hosts":["*"]}]`,
		"bad port":       `[{"name":"X","value":"v","hosts":["h.com"],"ports":[0]}]`,
		"high port":      `[{"name":"X","value":"v","hosts":["h.com"],"ports":[70000]}]`,
	}
	for name, blob := range cases {
		if _, err := parseCustomMappings([]byte(blob), map[string]bool{}); err == nil {
			t.Errorf("%s: parsed without an error", name)
		}
	}

	wild := `[{"name":"X","value":"valid-key","hosts":["*.example.com"]}]`
	if _, err := parseCustomMappings([]byte(wild), map[string]bool{}); err != nil {
		t.Errorf("a wildcard host should parse: %v", err)
	}

	collision := `[{"name":"ANTHROPIC_API_KEY","value":"valid-key","hosts":["h.com"]}]`
	if _, err := parseCustomMappings([]byte(collision), map[string]bool{"ANTHROPIC_API_KEY": true}); err == nil {
		t.Error("a collision with a shipped secret parsed without an error")
	}
}

// Two credentials that share a host must both swap there, and each must stay
// off the hosts only the other names. The rules match first-wins, so the
// secrets a request swaps cannot come from the matched rule alone.
func TestTwoMappingsSharingAHostBothSwap(t *testing.T) {
	got := map[string]string{}
	var mu sync.Mutex
	rig := newCustomRig(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got[r.URL.Path] = r.Header.Get("X-Api-Key")
		mu.Unlock()
		writeString(t, w, "ok")
	})
	host := rig.host
	key1, key2 := "sk-first-credential-11111", "sk-second-credential-22222"
	rig.putMapping(t,
		mappingEntry("FIRST_KEY", key1, []string{host}, []int{rig.port}),
		mappingEntry("SECOND_KEY", key2, []string{host}, []int{rig.port}),
	)
	if _, err := rig.proxy.ReloadSecrets(t.Context()); err != nil {
		t.Fatalf("ReloadSecrets: %v", err)
	}
	for _, tc := range []struct {
		path, placeholder, want string
	}{
		{"/first", "nightshift:secret:FIRST_KEY", key1},
		{"/second", "nightshift:secret:SECOND_KEY", key2},
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, rig.upstream.URL+tc.path, http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Api-Key", tc.placeholder)
		resp, err := rig.client.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", tc.path, err)
		}
		_ = readClose(t, resp)
		mu.Lock()
		if got[tc.path] != tc.want {
			t.Errorf("%s: upstream saw %q, want the swapped %q", tc.path, got[tc.path], tc.want)
		}
		mu.Unlock()
	}
}

// A credential must never leak outside the hosts and ports it was mapped
// to. FIRST_KEY names the rig's port and swaps there; SECOND_KEY names a
// port the request never uses, so its placeholder must cross untouched even
// though the same request carries both.
func TestAMappingNeverLeaksOutsideItsHostsAndPorts(t *testing.T) {
	var gotKey string
	rig := newCustomRig(t, func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("X-Api-Key")
		writeString(t, w, "ok")
	})
	rig.putMapping(t,
		mappingEntry("FIRST_KEY", "sk-first-credential-11111", []string{rig.host}, []int{rig.port}),
		mappingEntry("SECOND_KEY", "sk-second-credential-22222", []string{rig.host}, []int{rig.port + 1}),
	)
	if _, err := rig.proxy.ReloadSecrets(t.Context()); err != nil {
		t.Fatalf("ReloadSecrets: %v", err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, rig.upstream.URL+"/", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Api-Key", "nightshift:secret:FIRST_KEY; nightshift:secret:SECOND_KEY")
	resp, err := rig.client.Do(req)
	if err != nil {
		t.Fatalf("through the proxy: %v", err)
	}
	_ = readClose(t, resp)
	want := "sk-first-credential-11111; nightshift:secret:SECOND_KEY"
	if gotKey != want {
		t.Errorf("upstream saw %q, want %q: FIRST swapped, SECOND untouched off its port", gotKey, want)
	}
}

// A keep-alive MITM connection outlives the policy it opened under. Once the
// mapping is gone, the next request down the same connection must be denied,
// not ride the stale rule, and the secrets it swaps must come from one
// snapshot throughout.
func TestARemovedMappingDeniesTheRestOfItsConnection(t *testing.T) {
	rig := newCustomRig(t, func(w http.ResponseWriter, _ *http.Request) {
		writeString(t, w, "ok")
	})
	rig.putMapping(t, mappingEntry("NIGHTSHIFT_TEST_API_KEY", "sk-live-custom-key-1234567890", []string{rig.host}, []int{rig.port}))
	if _, err := rig.proxy.ReloadSecrets(t.Context()); err != nil {
		t.Fatalf("ReloadSecrets: %v", err)
	}

	// One keep-alive connection through the proxy, its first request allowed.
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, rig.upstream.URL+"/", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Api-Key", testPlaceholder)
	resp, err := rig.client.Do(req)
	if err != nil {
		t.Fatalf("first request: %v", err)
	}
	_ = readClose(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("first status = %d, want 200", resp.StatusCode)
	}

	// Remove the mapping and reload: the policy no longer knows the host.
	rig.source.mu.Lock()
	delete(rig.source.data, CustomMappingsKey)
	rig.source.mu.Unlock()
	if _, err := rig.proxy.ReloadSecrets(t.Context()); err != nil {
		t.Fatalf("ReloadSecrets after removal: %v", err)
	}

	resp2, err := rig.client.Do(req.Clone(t.Context()))
	if err == nil {
		_ = readClose(t, resp2)
		if resp2.StatusCode != http.StatusForbidden && resp2.StatusCode != http.StatusBadGateway {
			t.Errorf("after removal: status = %d, want the host denied", resp2.StatusCode)
		}
	}
}

// A read error that is not "the key is absent" must fail the load, never
// silently drop the custom mappings from the policy.
func TestABlobReadErrorFailsTheLoad(t *testing.T) {
	permErr := errors.New("permission denied")
	read := func(path string) ([]byte, error) {
		if path == CustomMappingsFile {
			return nil, permErr
		}
		return nil, os.ErrNotExist
	}
	if _, err := buildPolicy(Config{}, read, nil); err == nil {
		t.Fatal("a permission error on the blob must fail the load")
	} else if !strings.Contains(err.Error(), "permission denied") {
		t.Errorf("error = %v, want the cause in it", err)
	}

	// A missing blob is the ordinary no-mappings case, not an error.
	missing := func(string) ([]byte, error) { return nil, os.ErrNotExist }
	if _, err := buildPolicy(Config{}, missing, nil); err != nil {
		t.Errorf("a missing blob must load fine: %v", err)
	}
}
