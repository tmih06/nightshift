package egress

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// auditAllow is the Action of a request the policy let through.
const auditAllow = "ALLOW"

// AuditEvent records one allowed or denied outbound egress request.
type AuditEvent struct {
	Time            time.Time `json:"time"`
	Action          string    `json:"action"` // ALLOW or DENY
	Mode            string    `json:"mode"`   // http, tunnel, or mitm
	Client          string    `json:"client"`
	Method          string    `json:"method"`
	Host            string    `json:"host"`
	Port            int       `json:"port"`
	Path            string    `json:"path,omitempty"`
	Rule            string    `json:"rule,omitempty"`
	Status          int       `json:"status,omitempty"`
	SecretsInjected []string  `json:"secrets_injected,omitempty"`
	Account         string    `json:"account,omitempty"`
	Failover        bool      `json:"failover,omitempty"`
	Scrubbed        bool      `json:"scrubbed,omitempty"`
	Reason          string    `json:"reason,omitempty"`
	DurationMS      int64     `json:"duration_ms,omitempty"`
}

// Options tunes a Proxy instance (all fields optional).
type Options struct {
	CA                     *CA
	Getenv                 func(string) string
	UpstreamTLS            *tls.Config // optional custom upstream TLS config (used in tests)
	AuditWriter            io.Writer   // optional JSONL audit sink
	EventRingMax           int
	SkipAutoCA             bool
	PlainHTTPDefault       bool
	Now                    func() time.Time // optional clock override (used in tests)
	DefaultCooldown        time.Duration    // optional failover cooldown override
	MaxRetryBodyBytes      int64            // max request body buffered for failover retries
	QuotaEndpoints         QuotaEndpoints   // optional provider quota URL overrides
	UsageDBPath            string           // optional SQLite database that persists all usage
	LegacyUsageHistoryPath string           // optional pre-SQLite JSON history imported once
	// SecretSource reads the secret object fresh from the API server instead
	// of the lagging volume mirror. Nil keeps file/env resolution.
	SecretSource       SecretObjectSource
	WorkerSecretSource SecretObjectSource
}

// Proxy is the HTTP/HTTPS egress proxy handler.
type Proxy struct {
	cfg               Config
	ca                *CA
	dialer            *SafeDialer
	policy            atomic.Pointer[policySnapshot]
	getenv            func(string) string
	secretSource      SecretObjectSource
	workers           *workerTokens
	usage             *usageStore
	pool              *poolState
	workspaceKey      []byte
	quota             *quotaStore
	maxRetryBodyBytes int64
	tr                *http.Transport
	internalTr        *http.Transport

	auditMu sync.Mutex
	auditW  io.Writer
	ring    []AuditEvent
	ringMax int
}

// proxyCA is the CA the proxy signs with: the one given, else the one the
// config names, else a new one. Custom mappings can arrive at runtime and
// always intercept TLS, so a running proxy holds a CA even when the shipped
// rules tunnel everything. It is nil only when opts says not to make one.
func proxyCA(cfg Config, opts Options) (*CA, error) {
	ca := opts.CA
	if ca != nil || opts.SkipAutoCA {
		return ca, nil
	}
	if cfg.CA.CertFile != "" && cfg.CA.KeyFile != "" {
		return LoadCA(cfg.CA.CertFile, cfg.CA.KeyFile)
	}
	ca, _, _, err := GenerateCA("Nightshift Egress Proxy CA")
	return ca, err
}

// NewProxy constructs a validated Proxy from cfg and opts.
func NewProxy(cfg Config, opts Options) (*Proxy, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	policy, err := loadInitialSecrets(cfg, opts)
	if err != nil {
		return nil, err
	}

	ca, err := proxyCA(cfg, opts)
	if err != nil {
		return nil, err
	}

	dialer := NewSafeDialer(cfg.ShouldBlockPrivateIPs())
	var tlsCfg *tls.Config
	if opts.UpstreamTLS != nil {
		tlsCfg = opts.UpstreamTLS.Clone()
	}
	tr := &http.Transport{
		DialContext:           dialer.DialContext,
		TLSClientConfig:       tlsCfg,
		ForceAttemptHTTP2:     false,
		MaxIdleConns:          64,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: 2 * time.Second,
	}
	internalTr := tr.Clone()
	internalTr.DialContext = NewSafeDialer(false).DialContext
	internalTr.TLSClientConfig = nil

	ringMax := opts.EventRingMax
	if ringMax <= 0 {
		ringMax = 200
	}
	maxBody := opts.MaxRetryBodyBytes
	if maxBody <= 0 {
		maxBody = defaultMaxRetryBodyBytes
	}
	usage := newUsageStore()
	if opts.UsageDBPath != "" {
		usage, err = openSQLiteUsageStore(opts.UsageDBPath, opts.LegacyUsageHistoryPath)
		if err != nil {
			return nil, err
		}
	}
	if opts.Now != nil {
		usage.now = opts.Now
	}
	workspaceKey, err := usage.workspaceSigningKey()
	if err != nil {
		return nil, errors.Join(err, usage.close())
	}

	p := &Proxy{
		cfg:               cfg,
		ca:                ca,
		dialer:            dialer,
		getenv:            opts.Getenv,
		secretSource:      opts.SecretSource,
		usage:             usage,
		pool:              newPoolState(opts.Now, opts.DefaultCooldown),
		workspaceKey:      workspaceKey,
		quota:             newQuotaStore(opts.Now, tr, opts.QuotaEndpoints),
		maxRetryBodyBytes: maxBody,
		tr:                tr,
		internalTr:        internalTr,
		auditW:            opts.AuditWriter,
		ringMax:           ringMax,
	}
	p.policy.Store(policy)
	if opts.WorkerSecretSource != nil {
		p.workers = &workerTokens{source: opts.WorkerSecretSource}
	}
	return p, nil
}

// CA returns the proxy's MITM CA.
func (p *Proxy) CA() *CA { return p.ca }

// Close releases resources owned by the proxy.
func (p *Proxy) Close() error { return p.usage.close() }

// Pools returns the live fallback-chain and cooldown state of every loaded
// secret's accounts.
func (p *Proxy) Pools() []PoolAccountStatus { return p.pool.snapshot(p.policy.Load().engine) }

// Events returns a snapshot of the most recent audit events.
func (p *Proxy) Events() []AuditEvent {
	p.auditMu.Lock()
	defer p.auditMu.Unlock()
	out := make([]AuditEvent, len(p.ring))
	copy(out, p.ring)
	return out
}

func (p *Proxy) record(ctx context.Context, ev AuditEvent) {
	p.recordTelemetry(ctx, ev, nil, TokenMetrics{})
}

func (p *Proxy) recordTelemetry(ctx context.Context, ev AuditEvent, bindings []injectedBinding, tok TokenMetrics) {
	if ev.Time.IsZero() {
		ev.Time = time.Now().UTC()
	}
	if ev.Action == auditAllow {
		p.recordUsage(ctx, ev, bindings, tok)
	}
	p.appendAudit(ev)
}

func (p *Proxy) recordUsage(ctx context.Context, ev AuditEvent, bindings []injectedBinding, tok TokenMetrics) {
	if len(bindings) > 0 {
		for _, b := range bindings {
			p.usage.recordDetailed(ctx, b.secret, b.label, usageObservation{status: ev.Status, latencyMS: ev.DurationMS, tokens: tok})
		}
		return
	}
	engine := p.policy.Load().engine
	for _, name := range ev.SecretsInjected {
		label := engine.Label(name)
		if ev.Account != "" && len(ev.SecretsInjected) == 1 {
			label = ev.Account
		}
		p.usage.recordDetailed(ctx, name, label, usageObservation{status: ev.Status, latencyMS: ev.DurationMS, tokens: tok})
	}
}

func (p *Proxy) appendAudit(ev AuditEvent) {
	p.auditMu.Lock()
	p.ring = append(p.ring, ev)
	if len(p.ring) > p.ringMax {
		p.ring = p.ring[len(p.ring)-p.ringMax:]
	}
	w := p.auditW
	p.auditMu.Unlock()
	if w != nil {
		if b, err := json.Marshal(ev); err == nil {
			if _, werr := w.Write(append(b, '\n')); werr != nil {
				return
			}
		}
	}
}

// AdminHandler exposes health, public CA cert, usage, pool failover state,
// live quotas, analytics, and recent audit events on a separate admin port
// that sandbox pods cannot reach.
func (p *Proxy) AdminHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("/ca.crt", func(w http.ResponseWriter, _ *http.Request) {
		if p.ca == nil {
			http.Error(w, "no CA configured", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/x-pem-file")
		_, _ = w.Write(p.ca.CertPEM())
	})
	mux.HandleFunc("/usage", func(w http.ResponseWriter, r *http.Request) {
		writeUsageJSON(w, p, p.Usage(r.Context()), "encode usage")
	})
	mux.HandleFunc("/history", func(w http.ResponseWriter, r *http.Request) {
		writeUsageJSON(w, p, p.History(r.Context()), "encode history")
	})
	mux.HandleFunc("/pools", func(w http.ResponseWriter, _ *http.Request) {
		writeAdminJSON(w, p.Pools(), "encode pools")
	})
	mux.HandleFunc("/quota", func(w http.ResponseWriter, _ *http.Request) {
		writeAdminJSON(w, p.Quota(), "encode quota")
	})
	mux.HandleFunc("/quota/refresh", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		writeAdminJSON(w, p.RefreshQuota(r.Context()), "encode quota")
	})
	mux.HandleFunc("/analytics", func(w http.ResponseWriter, r *http.Request) {
		writeUsageJSON(w, p, p.Analytics(r.Context()), "encode analytics")
	})
	mux.HandleFunc("/events", func(w http.ResponseWriter, _ *http.Request) {
		writeAdminJSON(w, p.Events(), "encode events")
	})
	mux.HandleFunc("POST /workspace-codex", p.issueWorkspaceCodex)
	return mux
}

func writeUsageJSON(w http.ResponseWriter, p *Proxy, v any, errMsg string) {
	if err := p.UsageError(); err != nil {
		http.Error(w, "usage database degraded: "+err.Error(), http.StatusServiceUnavailable)
		return
	}
	writeAdminJSON(w, v, errMsg)
}

func writeAdminJSON(w http.ResponseWriter, v any, errMsg string) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		http.Error(w, errMsg, http.StatusInternalServerError)
	}
}

// ServeHTTP handles both HTTP forward proxy requests and HTTPS CONNECT tunnels.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		p.handleConnect(w, r)
		return
	}
	p.handleHTTP(w, r)
}

func splitHostPortDefault(hostPort string, defaultPort int) (string, int, error) {
	if strings.Contains(hostPort, ":") {
		h, pStr, err := net.SplitHostPort(hostPort)
		if err != nil {
			return "", 0, err
		}
		port, err := strconv.Atoi(pStr)
		if err != nil || port <= 0 || port > 65535 {
			return "", 0, fmt.Errorf("invalid port %q", pStr)
		}
		return strings.ToLower(h), port, nil
	}
	return strings.ToLower(hostPort), defaultPort, nil
}

func (p *Proxy) handleHTTP(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	hostPort := r.URL.Host
	if hostPort == "" {
		hostPort = r.Host
	}
	host, port, err := splitHostPortDefault(hostPort, 80)
	if err != nil || host == "" {
		http.Error(w, "bad proxy target", http.StatusBadRequest)
		return
	}
	snap := p.policy.Load()
	rule, ok := snap.cfg.MatchHostPort(host, port)
	if !ok {
		p.record(r.Context(), AuditEvent{
			Action: "DENY", Mode: "http", Client: r.RemoteAddr,
			Method: r.Method, Host: host, Port: port, Path: r.URL.Path,
			Status: http.StatusForbidden, Reason: "host/port not allowed",
		})
		http.Error(w, "egress denied by policy", http.StatusForbidden)
		return
	}
	if !rule.AllowsRequest(r.Method, r.URL.Path) {
		p.record(r.Context(), AuditEvent{
			Action: "DENY", Mode: "http", Client: r.RemoteAddr,
			Method: r.Method, Host: host, Port: port, Path: r.URL.Path,
			Rule: rule.Name, Status: http.StatusForbidden, Reason: "method/path not allowed",
		})
		http.Error(w, "egress method or path denied by policy", http.StatusForbidden)
		return
	}

	scheme := r.URL.Scheme
	if scheme == "" {
		scheme = "http"
	}
	fr := forwardReq{
		ctx: r.Context(), req: r, host: host, port: port,
		hostPort: net.JoinHostPort(host, strconv.Itoa(port)),
		upstream: rule.Upstream, scheme: scheme, mode: "http", clientAddr: r.RemoteAddr,
		rule: rule, snap: snap, secrets: secretsFor(snap, rule, host, port), started: started,
	}
	resp, bindings, err := p.roundTripWithFailover(fr)
	if err != nil {
		status := http.StatusBadGateway
		if strings.Contains(err.Error(), "egress blocked:") {
			status = http.StatusForbidden
		}
		p.record(r.Context(), AuditEvent{
			Action: "DENY", Mode: "http", Client: r.RemoteAddr,
			Method: r.Method, Host: host, Port: port, Path: r.URL.Path,
			Rule: rule.Name, Status: status, Reason: err.Error(),
			DurationMS: time.Since(started).Milliseconds(),
		})
		http.Error(w, err.Error(), status)
		return
	}
	defer resp.Body.Close()

	rs, err := p.prepareResponse(r, resp, bindings, rule, snap)
	if err != nil {
		http.Error(w, "failed reading upstream response", http.StatusBadGateway)
		return
	}

	copyHeaders(w.Header(), resp.Header)
	if rs.streaming {
		w.Header().Del("Content-Length")
	}
	w.WriteHeader(resp.StatusCode)
	if responseHasBody(r, resp) {
		if err := copyFlushing(w, resp.Body); err != nil {
			log.Printf("egress proxy: stream http response: %v", err)
		}
	}

	p.recordTelemetry(r.Context(), AuditEvent{
		Action: "ALLOW", Mode: "http", Client: r.RemoteAddr,
		Method: r.Method, Host: host, Port: port, Path: r.URL.Path,
		Rule: rule.Name, Status: resp.StatusCode,
		SecretsInjected: bindingSecrets(bindings), Account: primaryAccountLabel(bindings),
		Scrubbed:   rs.scrubbed(),
		DurationMS: time.Since(started).Milliseconds(),
	}, bindings, rs.tokens())
}

func (p *Proxy) handleConnect(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	host, port, err := splitHostPortDefault(r.Host, 443)
	if err != nil || host == "" {
		http.Error(w, "invalid CONNECT target", http.StatusBadRequest)
		return
	}
	snap := p.policy.Load()
	rule, ok := snap.cfg.MatchHostPort(host, port)
	if !ok {
		p.record(r.Context(), AuditEvent{
			Action: "DENY", Mode: "tunnel", Client: r.RemoteAddr,
			Method: http.MethodConnect, Host: host, Port: port,
			Status: http.StatusForbidden, Reason: "host/port not allowed",
		})
		http.Error(w, "egress denied by policy", http.StatusForbidden)
		return
	}

	if rule.Mode == ModeMITM {
		p.handleMITM(w, r, host, port)
		return
	}

	// Pure CONNECT tunnel mode.
	upstream, err := p.dialer.DialContext(r.Context(), "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		status := http.StatusBadGateway
		if strings.Contains(err.Error(), "egress blocked:") {
			status = http.StatusForbidden
		}
		p.record(r.Context(), AuditEvent{
			Action: "DENY", Mode: "tunnel", Client: r.RemoteAddr,
			Method: http.MethodConnect, Host: host, Port: port,
			Rule: rule.Name, Status: status, Reason: err.Error(),
			DurationMS: time.Since(started).Milliseconds(),
		})
		http.Error(w, err.Error(), status)
		return
	}

	hj, ok := w.(http.Hijacker)
	if !ok {
		_ = upstream.Close()
		http.Error(w, "hijacking not supported", http.StatusInternalServerError)
		return
	}
	clientConn, _, err := hj.Hijack()
	if err != nil {
		_ = upstream.Close()
		return
	}
	defer clientConn.Close()
	defer upstream.Close()

	if _, err := io.WriteString(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}

	p.record(r.Context(), AuditEvent{
		Action: "ALLOW", Mode: "tunnel", Client: r.RemoteAddr,
		Method: http.MethodConnect, Host: host, Port: port,
		Rule: rule.Name, Status: http.StatusOK,
		DurationMS: time.Since(started).Milliseconds(),
	})

	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(upstream, clientConn); done <- struct{}{} }()
	go func() { _, _ = io.Copy(clientConn, upstream); done <- struct{}{} }()
	<-done
}

func (p *Proxy) handleMITM(w http.ResponseWriter, r *http.Request, host string, port int) {
	tlsConn, ok := p.hijackMITM(w, r, host)
	if !ok {
		return
	}
	defer closeCloser(tlsConn)

	br := bufio.NewReader(tlsConn)
	sess := mitmSession{
		proxy:      p,
		conn:       tlsConn,
		clientAddr: r.RemoteAddr,
		host:       host,
		port:       port,
		hostPort:   net.JoinHostPort(host, strconv.Itoa(port)),
	}
	for {
		req, err := http.ReadRequest(br)
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
				p.record(r.Context(), AuditEvent{
					Action: "DENY", Mode: string(ModeMITM), Client: r.RemoteAddr,
					Host: host, Port: port, Reason: err.Error(),
				})
			}
			return
		}
		if !sess.handleRequest(r.Context(), req) {
			return
		}
	}
}

type mitmSession struct {
	proxy      *Proxy
	conn       net.Conn
	clientAddr string
	host       string
	port       int
	hostPort   string
}

func (p *Proxy) hijackMITM(w http.ResponseWriter, r *http.Request, host string) (*tls.Conn, bool) {
	if p.ca == nil {
		http.Error(w, "MITM CA not configured", http.StatusInternalServerError)
		return nil, false
	}
	leaf, err := p.ca.LeafCert(host)
	if err != nil {
		http.Error(w, "failed signing leaf cert", http.StatusInternalServerError)
		return nil, false
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijacking not supported", http.StatusInternalServerError)
		return nil, false
	}
	rawConn, _, err := hj.Hijack()
	if err != nil {
		return nil, false
	}
	if _, err := io.WriteString(rawConn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		closeCloser(rawConn)
		return nil, false
	}
	tlsConn := tls.Server(rawConn, &tls.Config{
		Certificates: []tls.Certificate{*leaf},
		NextProtos:   []string{"http/1.1"},
	})
	if err := tlsConn.HandshakeContext(r.Context()); err != nil {
		closeCloser(tlsConn)
		return nil, false
	}
	return tlsConn, true
}

func (s mitmSession) handleRequest(ctx context.Context, req *http.Request) bool {
	started := time.Now()
	// Every request answers to the policy of its moment: a rule that a
	// reload dropped may not carry what is left of its connection.
	snap := s.proxy.policy.Load()
	rule, ok := snap.cfg.MatchHostPort(s.host, s.port)
	if !ok {
		return s.deny(ctx, req, "", "host/port not allowed", "egress denied by policy\n")
	}
	if !rule.AllowsRequest(req.Method, req.URL.Path) {
		return s.deny(ctx, req, rule.Name, "method/path not allowed", "egress method or path denied by policy\n")
	}
	if own, ok := rule.localReply(req); ok {
		s.proxy.record(ctx, AuditEvent{
			Action: own.action, Mode: string(ModeMITM), Client: s.clientAddr,
			Method: req.Method, Host: s.host, Port: s.port, Path: req.URL.Path,
			Rule: rule.Name, Status: own.status, Reason: own.reason,
		})
		werr := writeResponse(s.conn, req, own.status, own.contentType, own.body)
		cerr := req.Body.Close()
		return werr == nil && cerr == nil && !req.Close
	}
	return s.forward(ctx, forwardReq{
		ctx: ctx, req: req, host: s.host, port: s.port,
		hostPort: s.hostPort, upstream: rule.Upstream, scheme: "https", mode: string(ModeMITM),
		clientAddr: s.clientAddr, rule: rule, snap: snap,
		secrets: secretsFor(snap, rule, s.host, s.port), started: started,
	})
}

func (s mitmSession) deny(ctx context.Context, req *http.Request, ruleName, reason, msg string) bool {
	s.proxy.record(ctx, AuditEvent{
		Action: "DENY", Mode: string(ModeMITM), Client: s.clientAddr,
		Method: req.Method, Host: s.host, Port: s.port, Path: req.URL.Path,
		Rule: ruleName, Status: http.StatusForbidden, Reason: reason,
	})
	werr := writeSimpleResponse(s.conn, req, http.StatusForbidden, msg)
	cerr := req.Body.Close()
	return werr == nil && cerr == nil && !req.Close
}

func (s mitmSession) forward(ctx context.Context, fr forwardReq) bool {
	resp, bindings, err := s.proxy.roundTripWithFailover(fr)
	if err != nil {
		closeCloser(fr.req.Body)
		status := http.StatusBadGateway
		if strings.Contains(err.Error(), "egress blocked:") {
			status = http.StatusForbidden
		}
		s.proxy.record(ctx, AuditEvent{
			Action: "DENY", Mode: string(ModeMITM), Client: s.clientAddr,
			Method: fr.req.Method, Host: s.host, Port: s.port, Path: fr.req.URL.Path,
			Rule: fr.rule.Name, Status: status, Reason: err.Error(),
			DurationMS: time.Since(fr.started).Milliseconds(),
		})
		replySimpleError(s.conn, fr.req, status, err.Error()+"\n")
		return false
	}

	rs, err := s.proxy.prepareResponse(fr.req, resp, bindings, fr.rule, fr.snap)
	if err != nil {
		drainResponseBody(resp)
		closeCloser(fr.req.Body)
		replySimpleError(s.conn, fr.req, http.StatusBadGateway, "failed reading upstream response\n")
		return false
	}

	recorded := false
	record := func() {
		if recorded {
			return
		}
		recorded = true
		s.proxy.recordTelemetry(ctx, AuditEvent{
			Action: "ALLOW", Mode: string(ModeMITM), Client: s.clientAddr,
			Method: fr.req.Method, Host: s.host, Port: s.port, Path: fr.req.URL.Path,
			Rule: fr.rule.Name, Status: resp.StatusCode,
			SecretsInjected: bindingSecrets(bindings), Account: primaryAccountLabel(bindings),
			Scrubbed:   rs.scrubbed(),
			DurationMS: time.Since(fr.started).Milliseconds(),
		}, bindings, rs.tokens())
	}

	writeErr := writeMITMResponse(s.conn, fr.req, resp, rs.streaming, record)
	respCloseErr := resp.Body.Close()
	reqCloseErr := fr.req.Body.Close()
	record()
	return writeErr == nil && reqCloseErr == nil && respCloseErr == nil && !fr.req.Close && !resp.Close
}

func replySimpleError(w io.Writer, req *http.Request, status int, msg string) {
	if err := writeSimpleResponse(w, req, status, msg); err != nil {
		log.Printf("egress proxy: write error response: %v", err)
	}
}

func closeCloser(c io.Closer) {
	if err := c.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		log.Printf("egress proxy: close: %v", err)
	}
}

// localReply is a response the proxy gives itself, and how to audit it.
type localReply struct {
	action, reason, contentType, body string
	status                            int
}

// localReply is the proxy's reply to a request it does not forward. A WebSocket
// upgrade cannot pass, since the Upgrade header is stripped on the way out; 426
// tells Codex to use HTTP at once instead of retrying.
func (r *Rule) localReply(req *http.Request) (localReply, bool) {
	if strings.EqualFold(req.Header.Get("Upgrade"), "websocket") {
		return localReply{
			action: "DENY", reason: "websocket not supported", status: http.StatusUpgradeRequired,
			contentType: "text/plain; charset=utf-8", body: "egress proxy carries no websockets; use HTTP\n",
		}, true
	}
	body, ok := r.answer(req.URL.Path)
	return localReply{
		action: "ALLOW", reason: "answered by the proxy", status: http.StatusOK,
		contentType: "application/json", body: body,
	}, ok
}

type forwardReq struct {
	ctx        context.Context
	req        *http.Request
	host       string
	port       int
	hostPort   string
	scheme     string
	mode       string
	clientAddr string
	rule       *Rule
	snap       *policySnapshot
	secrets    []string
	started    time.Time
	upstream   string
}

func (p *Proxy) buildOutboundRequest(fr forwardReq) *http.Request {
	outReq := fr.req.Clone(fr.ctx)
	outReq.RequestURI = ""
	outReq.URL.Scheme = fr.scheme
	outReq.URL.Host = fr.hostPort
	if fr.upstream != "" {
		outReq.URL.Scheme = "http"
		outReq.URL.Host = fr.upstream
	}
	if outReq.Host == "" {
		outReq.Host = fr.host
	}
	stripHopHeaders(outReq.Header)
	if p.cfg.ShouldScrubResponses() || fr.rule.ProtoBodies {
		// Prevent compressed reflections from bypassing plaintext scrubbing.
		outReq.Header.Del("Accept-Encoding")
		outReq.Header.Del("Connect-Accept-Encoding")
		outReq.Header.Del("Grpc-Accept-Encoding")
	}
	return outReq
}

// secretsFor is what a request through rule to host:port may swap, all from
// the one snapshot the request was matched against. A shipped rule's secrets
// are exactly the ones it names: no custom credential ever injects into
// traffic the shipped policy owns. A custom rule opens its host for every
// credential mapped onto it, since rules match first-wins and the first
// mapping's rule would otherwise shadow the rest.
func secretsFor(snap *policySnapshot, rule *Rule, host string, port int) []string {
	if rule == nil {
		return nil
	}
	out := append([]string(nil), rule.Secrets...)
	if !strings.HasPrefix(rule.Name, customRulePrefix) {
		return out
	}
	return append(out, snap.customSecretsFor(host, port)...)
}

// protoLimit is how much of a request body the proxy reads to swap the
// placeholders inside it: none unless the rule carries protobuf bodies.
func (p *Proxy) protoLimit(rule *Rule) int64 {
	if rule == nil || !rule.ProtoBodies {
		return 0
	}
	return p.maxRetryBodyBytes
}

func (p *Proxy) roundTripWithFailover(fr forwardReq) (*http.Response, []injectedBinding, error) {
	if strings.HasPrefix(fr.req.Header.Get("Authorization"), "Bearer "+workspaceCodexPrefix) {
		return p.roundTripWorkspaceCodex(fr)
	}
	engine := fr.snap.engine
	pooled, isPooled := engine.PooledSecretFor(fr.req, fr.secrets)
	if !isPooled {
		return p.roundTripSingle(fr, engine)
	}
	candidates := p.pool.candidates(pooled.name, pooled.accounts)
	return p.roundTripCandidates(fr, pooled.name, candidates)
}

func (p *Proxy) roundTripCandidates(fr forwardReq, secret string, candidates []resolvedAccount) (*http.Response, []injectedBinding, error) {
	bodyBytes, overflow, rest, err := readBoundedBody(fr.req.Body, p.maxRetryBodyBytes)
	if err != nil {
		return nil, nil, fmt.Errorf("read request body: %w", err)
	}
	if overflow {
		return p.roundTripOverflow(fr, fr.snap.engine, secret, candidates[0], io.MultiReader(bytes.NewReader(bodyBytes), rest))
	}
	return p.roundTripPool(fr, fr.snap.engine, secret, candidates, bodyBytes)
}

func (p *Proxy) roundTripSingle(fr forwardReq, engine *SecretEngine) (*http.Response, []injectedBinding, error) {
	outReq := p.buildOutboundRequest(fr)
	bindings := engine.injectRequest(outReq, fr.secrets, nil, p.protoLimit(fr.rule))
	resp, err := p.send(outReq, fr)
	if err != nil {
		return nil, bindings, err
	}
	return resp, bindings, nil
}

func (p *Proxy) roundTripOverflow(fr forwardReq, engine *SecretEngine, secretName string, cand resolvedAccount, body io.Reader) (*http.Response, []injectedBinding, error) {
	outReq := p.buildOutboundRequest(fr)
	outReq.Body = io.NopCloser(body)
	bindings := engine.injectRequest(outReq, fr.secrets, map[string]resolvedAccount{secretName: cand}, p.protoLimit(fr.rule))
	resp, err := p.send(outReq, fr)
	if err != nil {
		return nil, bindings, err
	}
	p.updatePoolOutcome(secretName, cand, resp)
	return resp, bindings, nil
}

func (p *Proxy) roundTripPool(fr forwardReq, engine *SecretEngine, secretName string, candidates []resolvedAccount, bodyBytes []byte) (*http.Response, []injectedBinding, error) {
	for i, cand := range candidates {
		outReq := p.buildOutboundRequest(fr)
		setBufferedBody(outReq, bodyBytes)
		bindings := engine.injectRequest(outReq, fr.secrets, map[string]resolvedAccount{secretName: cand}, p.protoLimit(fr.rule))
		resp, err := p.send(outReq, fr)
		if err != nil {
			return nil, bindings, err
		}
		p.updatePoolOutcome(secretName, cand, resp)
		if !shouldFailover(resp.StatusCode) || i+1 >= len(candidates) {
			return resp, bindings, nil
		}
		p.recordFailoverAttempt(fr, bindings, cand, resp)
		drainResponseBody(resp)
	}
	return nil, nil, errors.New("no accounts available in pool")
}

func (p *Proxy) updatePoolOutcome(secretName string, cand resolvedAccount, resp *http.Response) {
	if shouldFailover(resp.StatusCode) {
		p.pool.markFailure(secretName, cand, resp.StatusCode, resp.Header)
		return
	}
	if resp.StatusCode < http.StatusBadRequest {
		p.pool.markSuccess(secretName, cand)
	}
}

func (p *Proxy) recordFailoverAttempt(fr forwardReq, bindings []injectedBinding, cand resolvedAccount, resp *http.Response) {
	for _, b := range bindings {
		p.quota.observeHeaders(b.secret, b.account, b.label, resp.Header)
	}
	p.recordTelemetry(fr.ctx, AuditEvent{
		Action: "ALLOW", Mode: fr.mode, Client: fr.clientAddr,
		Method: fr.req.Method, Host: fr.host, Port: fr.port, Path: fr.req.URL.Path,
		Rule: fr.rule.Name, Status: resp.StatusCode,
		SecretsInjected: bindingSecrets(bindings), Account: cand.label,
		Failover:   true,
		DurationMS: time.Since(fr.started).Milliseconds(),
	}, bindings, TokenMetrics{})
}

func setBufferedBody(req *http.Request, bodyBytes []byte) {
	if len(bodyBytes) > 0 {
		req.Body = io.NopCloser(bytes.NewReader(bodyBytes))
		req.ContentLength = int64(len(bodyBytes))
		return
	}
	req.Body = http.NoBody
	req.ContentLength = 0
}

func drainResponseBody(resp *http.Response) {
	if resp == nil || resp.Body == nil {
		return
	}
	if _, err := io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10)); err != nil {
		if cerr := resp.Body.Close(); cerr != nil {
			return
		}
		return
	}
	if err := resp.Body.Close(); err != nil {
		return
	}
}

func readBoundedBody(body io.ReadCloser, limit int64) (buf []byte, overflow bool, rest io.Reader, err error) {
	if body == nil || body == http.NoBody {
		return nil, false, nil, nil
	}
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, false, nil, fmt.Errorf("read body: %w", err)
	}
	if int64(len(data)) > limit {
		return data, true, body, nil
	}
	return data, false, nil, nil
}

func bindingSecrets(bindings []injectedBinding) []string {
	if len(bindings) == 0 {
		return nil
	}
	out := make([]string, len(bindings))
	for i, b := range bindings {
		out[i] = b.secret
	}
	return out
}

func primaryAccountLabel(bindings []injectedBinding) string {
	if len(bindings) == 1 {
		return bindings[0].label
	}
	return ""
}

func writeSimpleResponse(w io.Writer, req *http.Request, status int, msg string) error {
	return writeResponse(w, req, status, "text/plain; charset=utf-8", msg)
}

func writeResponse(w io.Writer, req *http.Request, status int, contentType, msg string) error {
	resp := &http.Response{
		StatusCode:    status,
		Status:        fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        http.Header{"Content-Type": []string{contentType}},
		Body:          io.NopCloser(strings.NewReader(msg)),
		ContentLength: int64(len(msg)),
		Request:       req,
	}
	return resp.Write(w)
}

var hopHeaders = []string{
	"Connection",
	"Keep-Alive",
	"Proxy-Authenticate",
	"Proxy-Authorization",
	"Proxy-Connection",
	"Te",
	"Trailer",
	"Transfer-Encoding",
	"Upgrade",
}

func stripHopHeaders(h http.Header) {
	if c := h.Get("Connection"); c != "" {
		for _, f := range strings.Split(c, ",") {
			if f = strings.TrimSpace(f); f != "" {
				h.Del(f)
			}
		}
	}
	for _, k := range hopHeaders {
		h.Del(k)
	}
}

func copyHeaders(dst, src http.Header) {
	for k, vals := range src {
		for _, v := range vals {
			dst.Add(k, v)
		}
	}
}
