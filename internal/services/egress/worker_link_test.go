package egress

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
)

// workerLinkSecrets stands for the worker-link-tokens Secret, keyed by worker
// name as the services write it.
type workerLinkSecrets struct {
	mu   sync.Mutex
	data map[string][]byte
	err  error
}

func (s *workerLinkSecrets) SecretData(context.Context) (map[string][]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string][]byte{}
	for k, v := range s.data {
		out[k] = v
	}
	return out, s.err
}

func (s *workerLinkSecrets) set(worker, token string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if worker != "" {
		s.data[worker] = []byte(token)
	}
	s.err = err
}

func TestProxySwapsOnlyAWorkersOwnPlaceholder(t *testing.T) {
	var gotAuth string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		if _, err := io.WriteString(w, "{}"); err != nil {
			t.Error(err)
		}
	}))
	defer upstream.Close()
	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	ca, _, _, err := GenerateCA("worker-link test")
	if err != nil {
		t.Fatal(err)
	}
	secrets := &workerLinkSecrets{data: map[string][]byte{"wk-a": []byte("real-a")}}
	proxy, err := NewProxy(Config{
		Rules: []Rule{{
			Name: "worker-link", Hosts: []string{"nightshiftd.link.internal"}, Ports: []int{443},
			Mode: ModeMITM, Methods: []string{"POST"}, PathPrefixes: []string{"/v1/link/"},
			WorkerLinks: true, Upstream: upstreamURL.Host,
		}},
	}, Options{CA: ca, WorkerSecretSource: secrets})
	if err != nil {
		t.Fatal(err)
	}
	proxyServer := httptest.NewServer(proxy)
	defer proxyServer.Close()
	proxyURL, err := url.Parse(proxyServer.URL)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(ca.CertPEM())
	client := &http.Client{Transport: &http.Transport{
		Proxy: http.ProxyURL(proxyURL), TLSClientConfig: &tls.Config{RootCAs: roots},
	}}
	post := func(worker, bearer string) (status int, forwarded string) {
		t.Helper()
		gotAuth = ""
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
			"https://nightshiftd.link.internal/v1/link/"+worker, http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+bearer)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(io.Discard, resp.Body); err != nil {
			t.Error(err)
		}
		if err := resp.Body.Close(); err != nil {
			t.Error(err)
		}
		return resp.StatusCode, gotAuth
	}

	own := v1.LinkPlaceholder("wk-a", "real-a")
	if _, got := post("wk-a", own); got != "Bearer real-a" {
		t.Errorf("a worker's placeholder was forwarded as %q", got)
	}
	for _, bearer := range []string{"nightshift:secret:WORKER_LINK_wk-a", v1.LinkPlaceholder("wk-b", "real-a")} {
		if _, got := post("wk-a", bearer); got != "Bearer "+bearer {
			t.Errorf("a guessed placeholder %q was forwarded as %q", bearer, got)
		}
	}
	if _, got := post("wk-b", own); got != "Bearer "+own {
		t.Errorf("another worker's path got %q", got)
	}
	// A token created after the last read is found at once.
	secrets.set("wk-new", "real-new", nil)
	if _, got := post("wk-new", v1.LinkPlaceholder("wk-new", "real-new")); got != "Bearer real-new" {
		t.Errorf("a new worker's first request was forwarded as %q", got)
	}
	// An unreadable secret is a 502 the link retries, never a 401.
	secrets.set("", "", errors.New("api down"))
	if status, got := post("wk-late", "x"); status != http.StatusBadGateway || got != "" {
		t.Errorf("status %d, forwarded %q, want 502 and nothing forwarded", status, got)
	}
}

// countingSecrets counts how often the Secret is read.
type countingSecrets struct {
	workerLinkSecrets

	reads atomic.Int64
}

func (s *countingSecrets) SecretData(ctx context.Context) (map[string][]byte, error) {
	s.reads.Add(1)
	return s.workerLinkSecrets.SecretData(ctx)
}

// A sandbox can send any bearer it likes, as fast as it likes.
func TestBadPlaceholdersCannotHammerTheSecret(t *testing.T) {
	for name, failure := range map[string]error{"readable": nil, "unreadable": errors.New("api down")} {
		t.Run(name, func(t *testing.T) {
			source := &countingSecrets{workerLinkSecrets: workerLinkSecrets{data: map[string][]byte{}, err: failure}}
			tokens := &workerTokens{source: source}
			started := time.Now()
			var asking sync.WaitGroup
			for range 4 {
				asking.Go(func() {
					for range 2 {
						token, err := tokens.lookup(t.Context(), "wk-a", "guess")
						if token != "" || (err != nil) != (failure != nil) {
							t.Errorf("lookup = %q, %v", token, err)
						}
					}
				})
			}
			asking.Wait()
			if got, allowed := source.reads.Load(), int64(time.Since(started)/workerTokenReadGap)+1; got > allowed {
				t.Errorf("8 bad requests read the secret %d times, want at most %d", got, allowed)
			}
		})
	}
}
