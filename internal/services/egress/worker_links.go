package egress

import (
	"context"
	"crypto/subtle"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
)

const workerLinkPath = "/v1/link/"

// workerTokens caches the link tokens, keyed by worker name. A request the
// cache cannot answer rereads the secret, so a worker's first request, which
// follows its token by moments, is not refused.
type workerTokens struct {
	source  SecretObjectSource
	refresh sync.Mutex // one read of the secret at a time

	mu     sync.RWMutex
	tokens map[string][]byte
	readAt time.Time
}

// match is worker's token when placeholder stands for it.
func (t *workerTokens) match(worker, placeholder string) (string, time.Time) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	token := string(t.tokens[worker])
	if token == "" || subtle.ConstantTimeCompare([]byte(placeholder), []byte(v1.LinkPlaceholder(worker, token))) != 1 {
		return "", t.readAt
	}
	return token, t.readAt
}

// lookup is match, after rereading the secret when the cache does not match. It
// returns "" with no error only once a read begun after the call says so.
func (t *workerTokens) lookup(ctx context.Context, worker, placeholder string) (string, error) {
	asked := time.Now()
	if token, _ := t.match(worker, placeholder); token != "" {
		return token, nil
	}
	t.refresh.Lock()
	defer t.refresh.Unlock()
	if token, readAt := t.match(worker, placeholder); token != "" || readAt.After(asked) {
		return token, nil
	}
	started := time.Now()
	data, err := t.source.SecretData(ctx)
	if err != nil {
		return "", fmt.Errorf("read worker link tokens: %w", err)
	}
	t.mu.Lock()
	t.tokens, t.readAt = data, started
	t.mu.Unlock()
	token, _ := t.match(worker, placeholder)
	return token, nil
}

// swapWorkerLink puts a worker's token where its sandbox sent the placeholder.
// Anything else goes on unchanged, for the services to refuse.
func (p *Proxy) swapWorkerLink(req *http.Request, path string) error {
	worker, ok := strings.CutPrefix(path, workerLinkPath)
	if !ok || worker == "" || strings.Contains(worker, "/") || p.workers == nil {
		return nil
	}
	placeholder, ok := strings.CutPrefix(req.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return nil
	}
	token, err := p.workers.lookup(req.Context(), worker, placeholder)
	if err != nil {
		// Failing the request makes the link back off; forwarding the
		// placeholder would get a 401, after which it never retries.
		return err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return nil
}

// send forwards one outbound request: a worker link to the services inside the
// cluster, and everything else to the internet.
func (p *Proxy) send(outReq *http.Request, fr forwardReq) (*http.Response, error) {
	transport := p.tr
	if fr.rule != nil && fr.rule.WorkerLinks {
		if err := p.swapWorkerLink(outReq, fr.req.URL.Path); err != nil {
			return nil, err
		}
		transport = p.internalTr
	}
	resp, err := transport.RoundTrip(outReq)
	if err != nil {
		return nil, fmt.Errorf("upstream round trip: %w", err)
	}
	return resp, nil
}
