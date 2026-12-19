package tunnel

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/hashicorp/yamux"
)

type Agent struct {
	URL       string
	TokenFile string
	Proxy     net.Listener
	T3        string
	Pair      func(context.Context) (string, error)
	PlainHTTP bool
}

func (a Agent) Run(ctx context.Context) error {
	u, err := url.Parse(a.URL)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		(u.Scheme != "wss" && (u.Scheme != "ws" || (!a.PlainHTTP && !loopback(u.Hostname())))) {
		return errors.New("tunnel URL must use wss unless the transport is otherwise protected")
	}
	if a.Proxy == nil || a.Pair == nil {
		return errors.New("tunnel agent requires a proxy listener and pairing function")
	}
	defer closeConn(a.Proxy)
	var active agentProxy
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		active.serve(ctx, a.Proxy)
		cancel()
	}()
	defer func() {
		cancel()
		closeConn(a.Proxy)
		<-done
	}()
	a.reconnect(ctx, &active)
	return nil
}

func loopback(host string) bool {
	return host == "localhost" || net.ParseIP(host).IsLoopback()
}

func (a Agent) reconnect(ctx context.Context, active *agentProxy) {
	delay := 250 * time.Millisecond
	for ctx.Err() == nil {
		connected := a.connect(ctx, active)
		if connected >= 10*time.Second {
			delay = 250 * time.Millisecond
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			delay = min(10*time.Second, delay*2)
		}
	}
}

func (a Agent) connect(ctx context.Context, active *agentProxy) time.Duration {
	token, err := os.ReadFile(a.TokenFile)
	if err != nil || len(token) > 128 {
		return 0
	}
	header := http.Header{"Authorization": {"Bearer " + strings.TrimSpace(string(token))}}
	dialCtx, cancel := context.WithTimeout(ctx, streamTimeout)
	defer cancel()
	// Do not send bootstrap credentials through an inherited sandbox proxy.
	client := &http.Client{Transport: &http.Transport{}, CheckRedirect: rejectRedirect}
	defer client.CloseIdleConnections()
	ws, resp, err := websocket.Dial(dialCtx, a.URL, &websocket.DialOptions{HTTPClient: client, HTTPHeader: header})
	if resp != nil && resp.Body != nil {
		if closeErr := resp.Body.Close(); closeErr != nil && err != nil {
			return 0
		}
	}
	if err != nil {
		return 0
	}
	conn := websocket.NetConn(ctx, ws, websocket.MessageBinary)
	defer closeConn(conn)
	session, err := yamux.Client(conn, muxConfig())
	if err != nil {
		return 0
	}
	started := time.Now()
	active.set(session)
	defer active.set(nil)
	acceptStreams(ctx, session, a.serveStream)
	return time.Since(started)
}

func rejectRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func (a Agent) serveStream(ctx context.Context, conn net.Conn) {
	kind, err := readStreamKind(conn)
	if err != nil {
		return
	}
	switch kind {
	case t3Stream:
		a.relayT3(ctx, conn)
	case pairStream:
		a.pairT3(ctx, conn)
	}
}

func (a Agent) relayT3(ctx context.Context, conn net.Conn) {
	target, err := (&net.Dialer{Timeout: streamTimeout}).DialContext(ctx, "tcp", a.T3)
	if err != nil {
		return
	}
	defer closeConn(target)
	stop := context.AfterFunc(ctx, func() { closeConn(target) })
	defer stop()
	relay(conn, target)
}

func (a Agent) pairT3(ctx context.Context, conn net.Conn) {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	pair, err := a.Pair(ctx)
	if err == nil {
		if _, writeErr := fmt.Fprint(conn, pair); writeErr != nil {
			return
		}
	}
}

type agentProxy struct {
	mu      sync.Mutex
	session *yamux.Session
}

func (a *agentProxy) set(session *yamux.Session) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.session = session
}

func (a *agentProxy) serve(ctx context.Context, listener net.Listener) {
	ctx, cancel := context.WithCancel(ctx)
	var active sync.WaitGroup
	defer func() {
		cancel()
		active.Wait()
	}()
	slots := make(chan struct{}, maxStreams)
	for {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		select {
		case slots <- struct{}{}:
			active.Go(func() {
				defer func() { <-slots }()
				defer closeConn(conn)
				stop := context.AfterFunc(ctx, func() { closeConn(conn) })
				defer stop()
				a.forward(ctx, conn)
			})
		default:
			closeConn(conn)
		}
	}
}

func (a *agentProxy) forward(ctx context.Context, conn net.Conn) {
	a.mu.Lock()
	session := a.session
	a.mu.Unlock()
	if session == nil {
		return
	}
	target, err := openStream(ctx, session, egressStream)
	if err != nil {
		return
	}
	defer closeConn(target)
	relay(conn, target)
}
