package server

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
)

const gatewayBootstrap = "/_nightshift/attach"
const gatewayCookie = "__Host-nightshift-workspace"
const httpsScheme = "https"
const workspaceSessionTTL = 15 * time.Minute
const attachTTL = time.Minute

var gatewayID = regexp.MustCompile(`^workspace-[a-f0-9]{24}$`)
var gatewayDomain = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)

type WorkspaceGateway interface {
	WorkspaceTarget(context.Context, string) (address, podUID string, err error)
	WorkspacePair(context.Context, string, string) (string, error)
	WorkspaceThread(context.Context, string, string) (v1.WorkspaceThread, error)
}

func parseWorkspaceOrigin(raw string) (*url.URL, error) {
	if raw == "" {
		return nil, nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" ||
		!gatewayDomain.MatchString(u.Hostname()) || net.ParseIP(u.Hostname()) != nil {
		return nil, errors.New("workspace origin must be an HTTP(S) origin with a DNS hostname")
	}
	if u.Scheme != httpsScheme && (u.Scheme != "http" || !strings.HasSuffix(u.Hostname(), ".localhost")) {
		return nil, errors.New("workspace origin must use HTTPS except under .localhost")
	}
	return u, nil
}

func (s *Server) workspaceOrigin(id string) string {
	return s.workspaceBase.Scheme + "://" + id + "." + s.workspaceBase.Host
}

func (s *Server) workspaceHost(host string) (string, bool) {
	if s.workspaceBase == nil {
		return "", false
	}
	id, ok := strings.CutSuffix(strings.ToLower(host), "."+s.workspaceBase.Host)
	return id, ok
}

func (s *Server) signWorkspace(kind, scope string, expiry time.Time) string {
	var nonce [16]byte
	rand.Read(nonce[:])
	payload := strconv.FormatInt(expiry.Unix(), 10) + "." + base64.RawURLEncoding.EncodeToString(nonce[:])
	return payload + "." + s.workspaceMAC(kind, scope, payload)
}

func (s *Server) workspaceMAC(kind, scope, payload string) string {
	h := hmac.New(sha256.New, s.tokenHash[:])
	if _, err := h.Write([]byte("nightshift-workspace\x00" + kind + "\x00" + scope + "\x00" + payload)); err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(h.Sum(nil))
}

func (s *Server) verifyWorkspace(kind, scope, value string, now time.Time) (time.Time, bool) {
	at := strings.LastIndexByte(value, '.')
	if at < 0 || !hmac.Equal([]byte(value[at+1:]), []byte(s.workspaceMAC(kind, scope, value[:at]))) {
		return time.Time{}, false
	}
	timestamp, _, _ := strings.Cut(value[:at], ".")
	deadline, err := strconv.ParseInt(timestamp, 10, 64)
	expiry := time.Unix(deadline, 0)
	return expiry, err == nil && now.Before(expiry)
}

func (s *Server) attachWorkspace(w http.ResponseWriter, r *http.Request) error {
	if s.workspaceBase == nil || s.cfg.WorkspaceGateway == nil {
		return notFound("workspace gateway is not enabled")
	}
	id := r.PathValue("id")
	if !gatewayID.MatchString(id) {
		return notFound("no such workspace session")
	}
	pair, err := s.workspacePair(r.Context(), id)
	if err != nil {
		return writeWorkspace(w, 0, v1.Workspace{}, err)
	}
	ticket := s.signWorkspace("attach", id, time.Now().Add(attachTTL))
	query := url.Values{"ticket": {ticket}, "pair": {pair}}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, v1.WorkspaceAttachment{URL: s.workspaceOrigin(id) + gatewayBootstrap + "#" + query.Encode()})
	return nil
}

func (s *Server) workspacePair(ctx context.Context, id string) (string, error) {
	tunneled, err := s.tunnelMode(ctx, id)
	if err != nil {
		return "", err
	}
	if tunneled {
		return s.tunneledWorkspacePair(ctx, id)
	}
	_, uid, err := s.cfg.WorkspaceGateway.WorkspaceTarget(ctx, id)
	if err != nil {
		return "", fmt.Errorf("resolve workspace target: %w", err)
	}
	pair, err := s.cfg.WorkspaceGateway.WorkspacePair(ctx, id, uid)
	if err != nil {
		return "", fmt.Errorf("pair with workspace: %w", err)
	}
	return pair, nil
}

func (s *Server) tunneledWorkspacePair(ctx context.Context, id string) (string, error) {
	if s.cfg.WorkspaceTunnels == nil {
		return "", v1.ErrWorkspaceNotReady
	}
	if s.cfg.RemoteBootstrap != nil {
		if _, err := s.cfg.RemoteBootstrap(ctx, id); err != nil {
			return "", fmt.Errorf("bootstrap remote workspace: %w", err)
		}
	}
	pair, err := s.cfg.WorkspaceTunnels.Pair(ctx, id)
	if err != nil {
		return "", v1.ErrWorkspaceNotReady
	}
	return pair, nil
}

func (s *Server) runWorkspaceThread(w http.ResponseWriter, r *http.Request) error {
	gateway, err := need(s.cfg.WorkspaceGateway, "workspace thread launch")
	if err != nil {
		return err
	}
	var in v1.WorkspaceThreadRequest
	if err := decode(r, &in); err != nil {
		return err
	}
	if strings.TrimSpace(in.Prompt) == "" || len(in.Prompt) > 24000 {
		return invalid("prompt must contain 1 to 24000 bytes")
	}
	if s.cfg.RemoteBootstrap != nil {
		if _, err := s.cfg.RemoteBootstrap(r.Context(), r.PathValue("id")); err != nil {
			return writeWorkspace(w, 0, v1.Workspace{}, fmt.Errorf("bootstrap remote workspace: %w", err))
		}
	}
	thread, err := gateway.WorkspaceThread(r.Context(), r.PathValue("id"), in.Prompt)
	if err != nil {
		return writeWorkspace(w, 0, v1.Workspace{}, fmt.Errorf("start workspace thread: %w", err))
	}
	writeJSON(w, http.StatusCreated, thread)
	return nil
}

func (s *Server) serveWorkspace(id string, w http.ResponseWriter, r *http.Request) {
	if !gatewayID.MatchString(id) || s.cfg.WorkspaceGateway == nil {
		writeProblem(w, notFound("no such workspace session"))
		return
	}
	origin := r.Header.Get("Origin")
	if origin == s.workspaceBase.String() {
		headers := w.Header()
		headers.Set("Access-Control-Allow-Origin", origin)
		headers.Set("Access-Control-Allow-Credentials", "true")
		headers.Set("Access-Control-Expose-Headers", "WWW-Authenticate, DPoP-Nonce, ETag")
		headers.Add("Vary", "Origin")
		if r.Method == http.MethodOptions {
			headers.Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
			headers.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Content-Encoding, DPoP, X-Nightshift-Attach, Traceparent, Tracestate, B3, If-None-Match, If-Modified-Since, X-T3-Orchestration-Protocol")
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}
	if r.URL.Path == gatewayBootstrap {
		s.serveWorkspaceBootstrap(id, w, r)
		return
	}
	s.proxyWorkspace(id, w, r)
}

func (s *Server) proxyWorkspace(id string, w http.ResponseWriter, r *http.Request) {
	from := r.Header.Get("Origin")
	if from != s.workspaceOrigin(id) && from != s.workspaceBase.String() &&
		(from != "" || strings.EqualFold(r.Header.Get("Upgrade"), "websocket")) {
		writeProblem(w, workspaceUnauthorized())
		return
	}
	cookie, err := r.Cookie(gatewayCookie)
	if err != nil {
		writeProblem(w, workspaceUnauthorized())
		return
	}
	expiry, ok := s.verifyWorkspace("browser", id, cookie.Value, time.Now())
	if !ok {
		writeProblem(w, workspaceUnauthorized())
		return
	}
	proxy, err := s.proxyForWorkspace(r.Context(), id)
	if err != nil {
		writeProblem(w, workspaceUnavailable())
		return
	}
	ctx, cancel := context.WithDeadline(r.Context(), expiry)
	defer cancel()
	proxy.ServeHTTP(w, r.WithContext(ctx))
}

func (s *Server) proxyForWorkspace(ctx context.Context, id string) (*httputil.ReverseProxy, error) {
	tunneled, err := s.tunnelMode(ctx, id)
	if err != nil {
		return nil, err
	}
	if tunneled {
		if s.cfg.WorkspaceTunnels == nil {
			return nil, v1.ErrWorkspaceNotReady
		}
		proxy := s.workspaceProxy("127.0.0.1:3773")
		transport := newWorkspaceTransport()
		transport.DisableKeepAlives = true
		transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			conn, err := s.cfg.WorkspaceTunnels.DialT3(ctx, id)
			if err != nil {
				return nil, fmt.Errorf("dial workspace tunnel: %w", err)
			}
			return conn, nil
		}
		proxy.Transport = transport
		return proxy, nil
	}
	address, _, err := s.cfg.WorkspaceGateway.WorkspaceTarget(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("resolve workspace target: %w", err)
	}
	return s.workspaceProxy(address), nil
}

func workspaceUnauthorized() error {
	return &apiError{status: http.StatusUnauthorized, code: v1.CodeUnauthorized, detail: "workspace attachment required"}
}

func workspaceUnavailable() error {
	return &apiError{status: http.StatusServiceUnavailable, code: v1.CodeUnavailable, detail: "workspace sandbox is not ready"}
}

func (s *Server) workspaceProxy(address string) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Transport: s.workspaceTransport,
		Rewrite: func(p *httputil.ProxyRequest) {
			p.SetURL(&url.URL{Scheme: "http", Host: address})
			p.Out.Host = p.In.Host
			p.SetXForwarded()
			p.Out.Header.Set("X-Forwarded-Proto", s.workspaceBase.Scheme)
			if _, isNightshiftCredential := s.authenticate(p.In); isNightshiftCredential || p.In.Header.Get("Origin") != s.workspaceBase.String() {
				p.Out.Header.Del("Authorization")
			}
			p.Out.Header.Del("Cookie")
			for _, cookie := range p.In.Cookies() {
				if cookie.Name != gatewayCookie {
					p.Out.AddCookie(cookie)
				}
			}
		},
		ModifyResponse: filterWorkspaceResponse,
		ErrorHandler:   func(w http.ResponseWriter, _ *http.Request, _ error) { writeProblem(w, workspaceUnavailable()) },
	}
}

func filterWorkspaceResponse(resp *http.Response) error {
	for name := range resp.Header {
		if strings.HasPrefix(strings.ToLower(name), "access-control-") {
			resp.Header.Del(name)
		}
	}
	for _, cookie := range resp.Cookies() {
		if cookie.Name == gatewayCookie || cookie.Domain != "" {
			return errors.New("workspace issued a disallowed cookie")
		}
	}
	resp.Header.Set("Cache-Control", "no-store")
	return nil
}

func newWorkspaceTransport() *http.Transport {
	return &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ResponseHeaderTimeout: 30 * time.Second,
		IdleConnTimeout:       30 * time.Second,
	}
}
