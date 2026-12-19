package tunnel

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTunnelCarriesPairingHTTPAndConnect(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	t3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if _, err := fmt.Fprint(w, "private T3"); err != nil {
			t.Errorf("write T3 fixture: %v", err)
		}
	}))
	defer t3.Close()
	egress := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != "ai.example:443" {
			t.Errorf("egress got %s %s", r.Method, r.Host)
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	defer egress.Close()
	h := NewHub(strings.TrimPrefix(egress.URL, "http://"))
	defer h.Close()
	token := base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	if err := h.Rotate("sandbox", token); err != nil {
		t.Fatalf("rotate test token: %v", err)
	}
	if h.Connected("sandbox") {
		t.Errorf("registering a token is not an active connection")
	}
	proxy, done := runTestAgent(t, ctx, h, strings.TrimPrefix(t3.URL, "http://"), token)
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("agent exit: %v", err)
		}
	}()
	waitForPair(t, ctx, h)
	if !h.Connected("sandbox") {
		t.Errorf("tunnel did not report an active connection after pairing")
	}
	checkT3(t, ctx, h)
	checkConnect(t, ctx, proxy)
	rotateTestToken(t, h, token)
}

func runTestAgent(t *testing.T, ctx context.Context, h *Hub, address, token string) (proxy string, exit <-chan error) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.Accept(w, r, "sandbox")
	}))
	t.Cleanup(server.Close)
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen for local agent egress: %v", err)
	}
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte(token), 0o600); err != nil {
		t.Fatalf("write synthetic token: %v", err)
	}
	agent := Agent{
		URL: "ws" + strings.TrimPrefix(server.URL, "http"), TokenFile: file, Proxy: listener, T3: address,
		Pair: func(context.Context) (string, error) { return "pair from T3", nil },
	}
	done := make(chan error, 1)
	go func() { done <- agent.Run(ctx) }()
	return listener.Addr().String(), done
}

func waitForPair(t *testing.T, ctx context.Context, h *Hub) {
	t.Helper()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		if pair, err := h.Pair(ctx, "sandbox"); err == nil && pair == "pair from T3" {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("agent never paired: %v", ctx.Err())
		case <-tick.C:
		}
	}
}

func checkT3(t *testing.T, ctx context.Context, h *Hub) {
	t.Helper()
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		c, err := h.DialT3(ctx, "sandbox")
		if err != nil {
			return nil, fmt.Errorf("dial test T3: %w", err)
		}
		return c, nil
	}}
	defer tr.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://unresolvable.invalid/", http.NoBody)
	if err != nil {
		t.Fatalf("create T3 request: %v", err)
	}
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatalf("request T3 through tunnel: %v", err)
	}
	defer closeConn(resp.Body)
	raw, err := io.ReadAll(resp.Body)
	if err != nil || string(raw) != "private T3" {
		t.Errorf("tunneled T3 response %q, %v", raw, err)
	}
}

func checkConnect(t *testing.T, ctx context.Context, proxy string) {
	t.Helper()
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", proxy)
	if err != nil {
		t.Fatalf("dial agent egress: %v", err)
	}
	defer closeConn(conn)
	if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("bound test CONNECT: %v", err)
	}
	if _, err := fmt.Fprint(conn, "CONNECT ai.example:443 HTTP/1.1\r\nHost: ai.example:443\r\n\r\n"); err != nil {
		t.Errorf("send CONNECT: %v", err)
	}
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "HTTP/1.1 403") {
		t.Errorf("expected policy proxy's denial, got %q, %v", line, err)
	}
}

func rotateTestToken(t *testing.T, h *Hub, old string) {
	t.Helper()
	newToken := base64.RawURLEncoding.EncodeToString([]byte(strings.Repeat("x", 32)))
	if err := h.Rotate("sandbox", newToken); err != nil {
		t.Errorf("rotate test token: %v", err)
	}
	if h.authorize("sandbox", "Bearer "+old) != nil || h.authorize("other", "Bearer "+newToken) != nil {
		t.Errorf("rotated or cross-workspace token authenticated")
	}
	h.mu.Lock()
	h.entries["sandbox"].expiry = time.Now().Add(-time.Second)
	h.mu.Unlock()
	if h.authorize("sandbox", "Bearer "+newToken) != nil {
		t.Errorf("expired token authenticated")
	}
}
