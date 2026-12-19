package tunnel

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/hashicorp/yamux"
)

const Lifetime = 15 * time.Minute
const maxStreams = 32

var ErrOffline = errors.New("workspace tunnel is offline")
var ErrTokenFormat = errors.New("tunnel token must encode 32 random bytes in base64url without padding")

type Hub struct {
	mu      sync.Mutex
	entries map[string]*binding
	egress  string
}

type binding struct {
	hash    [32]byte
	expiry  time.Time
	session *yamux.Session
}

func NewHub(egress string) *Hub {
	return &Hub{entries: make(map[string]*binding), egress: egress}
}

func (h *Hub) Connected(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	b := h.entries[id]
	return b != nil && b.session != nil && time.Now().Before(b.expiry)
}

func (h *Hub) Rotate(id, token string) error {
	raw, err := base64.RawURLEncoding.Strict().DecodeString(token)
	if err != nil || len(raw) != 32 || strings.ContainsAny(token, "\r\n") {
		return ErrTokenFormat
	}
	next := &binding{hash: sha256.Sum256([]byte(token)), expiry: time.Now().Add(Lifetime)}
	h.mu.Lock()
	for key, entry := range h.entries {
		if entry.session == nil && !time.Now().Before(entry.expiry) {
			delete(h.entries, key)
		}
	}
	old := h.entries[id]
	h.entries[id] = next
	var session *yamux.Session
	if old != nil {
		session = old.session
	}
	h.mu.Unlock()
	if session != nil {
		closeConn(session)
	}
	return nil
}

func (h *Hub) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, entry := range h.entries {
		delete(h.entries, id)
		if entry.session != nil {
			closeConn(entry.session)
		}
	}
}

func (h *Hub) Revoke(id string) {
	h.mu.Lock()
	b := h.entries[id]
	delete(h.entries, id)
	var session *yamux.Session
	if b != nil {
		session = b.session
	}
	h.mu.Unlock()
	if session != nil {
		closeConn(session)
	}
}

func (h *Hub) authorize(id, header string) *binding {
	token, ok := strings.CutPrefix(header, "Bearer ")
	if !ok {
		return nil
	}
	hash := sha256.Sum256([]byte(token))
	h.mu.Lock()
	defer h.mu.Unlock()
	b := h.entries[id]
	if b == nil || !time.Now().Before(b.expiry) || subtle.ConstantTimeCompare(hash[:], b.hash[:]) != 1 {
		return nil
	}
	return b
}

func (h *Hub) Accept(w http.ResponseWriter, r *http.Request, id string) {
	b := h.authorize(id, r.Header.Get("Authorization"))
	if b == nil {
		http.Error(w, "workspace tunnel authentication required", http.StatusUnauthorized)
		return
	}
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	ctx, cancel := context.WithDeadline(r.Context(), b.expiry)
	defer cancel()
	conn := websocket.NetConn(ctx, ws, websocket.MessageBinary)
	defer closeConn(conn)
	session, err := yamux.Server(conn, muxConfig())
	if err != nil {
		return
	}
	defer closeConn(session)
	if !h.register(id, b, session) {
		return
	}
	defer h.unregister(id, b, session)
	h.serveEgress(ctx, session)
}

func (h *Hub) register(id string, b *binding, session *yamux.Session) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.entries[id] != b || b.session != nil || !time.Now().Before(b.expiry) {
		return false
	}
	b.session = session
	return true
}

func (h *Hub) unregister(id string, b *binding, session *yamux.Session) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.entries[id] == b && b.session == session {
		b.session = nil
		if !time.Now().Before(b.expiry) {
			delete(h.entries, id)
		}
	}
}

func (h *Hub) stream(ctx context.Context, id string, kind byte) (net.Conn, error) {
	h.mu.Lock()
	b := h.entries[id]
	var session *yamux.Session
	if b != nil && time.Now().Before(b.expiry) {
		session = b.session
	}
	h.mu.Unlock()
	if session == nil {
		return nil, ErrOffline
	}
	return openStream(ctx, session, kind)
}

func (h *Hub) DialT3(ctx context.Context, id string) (net.Conn, error) {
	return h.stream(ctx, id, t3Stream)
}

func (h *Hub) Pair(ctx context.Context, id string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	c, err := h.stream(ctx, id, pairStream)
	if err != nil {
		return "", err
	}
	defer closeConn(c)
	stop := context.AfterFunc(ctx, func() { closeConn(c) })
	defer stop()
	raw, err := io.ReadAll(io.LimitReader(c, 4097))
	if err != nil || len(raw) == 0 || len(raw) > 4096 || ctx.Err() != nil {
		return "", fmt.Errorf("workspace pairing unavailable: %w", ErrOffline)
	}
	return string(raw), nil
}

func (h *Hub) serveEgress(ctx context.Context, session *yamux.Session) {
	defer closeConn(session)
	acceptStreams(ctx, session, func(ctx context.Context, conn net.Conn) {
		kind, err := readStreamKind(conn)
		if err != nil || kind != egressStream || h.egress == "" {
			return
		}
		h.forwardConnect(ctx, conn)
	})
}

type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c bufferedConn) Read(p []byte) (int, error) {
	n, err := c.reader.Read(p)
	if errors.Is(err, io.EOF) {
		return n, io.EOF
	}
	if err != nil {
		return n, fmt.Errorf("read proxy stream: %w", err)
	}
	return n, nil
}

func (h *Hub) forwardConnect(ctx context.Context, conn net.Conn) {
	input, host, err := readConnect(conn)
	if err != nil {
		if _, err := fmt.Fprint(conn, "HTTP/1.1 400 Bad Request\r\nConnection: close\r\nContent-Length: 0\r\n\r\n"); err != nil {
			return
		}
		return
	}
	target, err := (&net.Dialer{Timeout: streamTimeout}).DialContext(ctx, "tcp", h.egress)
	if err != nil {
		return
	}
	defer closeConn(target)
	stop := context.AfterFunc(ctx, func() { closeConn(target) })
	defer stop()
	if _, err := fmt.Fprintf(target, "CONNECT %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", host, host); err != nil {
		return
	}
	response := bufio.NewReader(target)
	if err := target.SetReadDeadline(time.Now().Add(streamTimeout)); err != nil {
		return
	}
	line, err := response.ReadSlice('\n')
	if err != nil {
		return
	}
	if _, err := conn.Write(line); err != nil {
		return
	}
	if strings.HasPrefix(string(line), "HTTP/1.1 200 ") {
		if err := target.SetReadDeadline(time.Time{}); err != nil {
			return
		}
		relay(input, bufferedConn{Conn: target, reader: response})
	} else if _, err := io.Copy(conn, response); err != nil {
		return
	}
}

func readConnect(conn net.Conn) (bufferedConn, string, error) {
	if err := conn.SetReadDeadline(time.Now().Add(streamTimeout)); err != nil {
		return bufferedConn{}, "", fmt.Errorf("bound CONNECT handshake: %w", err)
	}
	limit := &io.LimitedReader{R: conn, N: 8192}
	reader := bufio.NewReader(limit)
	req, err := http.ReadRequest(reader)
	if err != nil {
		return bufferedConn{}, "", fmt.Errorf("read CONNECT request: %w", err)
	}
	if req.Method != http.MethodConnect || req.URL.Host == "" || req.RequestURI != req.URL.Host ||
		req.ContentLength != 0 || len(req.TransferEncoding) != 0 {
		return bufferedConn{}, "", errors.New("expected a CONNECT authority without a request body")
	}
	if host, port, err := net.SplitHostPort(req.URL.Host); err != nil || host == "" || port == "" {
		return bufferedConn{}, "", errors.New("CONNECT authority must specify a host and port")
	}
	limit.N = 1<<63 - 1
	if err := conn.SetReadDeadline(time.Time{}); err != nil {
		return bufferedConn{}, "", fmt.Errorf("clear CONNECT deadline: %w", err)
	}
	return bufferedConn{Conn: conn, reader: reader}, req.URL.Host, nil
}

func acceptStreams(ctx context.Context, session *yamux.Session, handle func(context.Context, net.Conn)) {
	ctx, cancel := context.WithCancel(ctx)
	var active sync.WaitGroup
	defer func() {
		cancel()
		closeConn(session)
		active.Wait()
	}()
	slots := make(chan struct{}, maxStreams)
	for {
		conn, err := session.AcceptStreamWithContext(ctx)
		if err != nil {
			return
		}
		select {
		case slots <- struct{}{}:
			active.Go(func() {
				defer func() { <-slots }()
				defer closeConn(conn)
				handle(ctx, conn)
			})
		default:
			closeConn(conn)
		}
	}
}
