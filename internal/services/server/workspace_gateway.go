package server

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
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
	WorkspaceThread(context.Context, string, string) error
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
	_, uid, err := s.cfg.WorkspaceGateway.WorkspaceTarget(r.Context(), id)
	if err != nil {
		return writeWorkspace(w, 0, v1.Workspace{}, err)
	}
	pair, err := s.cfg.WorkspaceGateway.WorkspacePair(r.Context(), id, uid)
	if err != nil {
		return fmt.Errorf("pair with workspace: %w", err)
	}
	ticket := s.signWorkspace("attach", id, time.Now().Add(attachTTL))
	query := url.Values{"ticket": {ticket}, "pair": {pair}}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, v1.WorkspaceAttachment{URL: s.workspaceOrigin(id) + gatewayBootstrap + "#" + query.Encode()})
	return nil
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
	if err := gateway.WorkspaceThread(r.Context(), r.PathValue("id"), in.Prompt); err != nil {
		return writeWorkspace(w, 0, v1.Workspace{}, fmt.Errorf("start workspace thread: %w", err))
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) serveWorkspace(id string, w http.ResponseWriter, r *http.Request) {
	if !gatewayID.MatchString(id) || s.cfg.WorkspaceGateway == nil {
		writeProblem(w, notFound("no such workspace session"))
		return
	}
	if r.URL.Path == gatewayBootstrap {
		s.serveWorkspaceBootstrap(id, w, r)
		return
	}
	if r.URL.Path == gatewayBootstrap+".js" && r.Method == http.MethodGet {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		writeWorkspaceAsset(w, workspaceBootstrapJS)
		return
	}
	s.proxyWorkspace(id, w, r)
}

func writeWorkspaceAsset(w http.ResponseWriter, body []byte) {
	if _, err := w.Write(body); err != nil {
		slog.Debug("write workspace asset", "error", err)
	}
}

func (s *Server) proxyWorkspace(id string, w http.ResponseWriter, r *http.Request) {
	origin := s.workspaceOrigin(id)
	if from := r.Header.Get("Origin"); (from != "" && from != origin) ||
		(strings.EqualFold(r.Header.Get("Upgrade"), "websocket") && from != origin) {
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
	address, _, err := s.cfg.WorkspaceGateway.WorkspaceTarget(r.Context(), id)
	if err != nil {
		writeProblem(w, workspaceUnavailable())
		return
	}
	ctx, cancel := context.WithDeadline(r.Context(), expiry)
	defer cancel()
	s.workspaceProxy(address).ServeHTTP(w, r.WithContext(ctx))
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
			p.Out.Header.Del("Authorization")
			p.Out.Header.Del("Cookie")
			for _, cookie := range p.In.Cookies() {
				if cookie.Name != gatewayCookie {
					p.Out.AddCookie(cookie)
				}
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Del("X-Frame-Options")
			csp := resp.Header.Get("Content-Security-Policy")
			if csp == "frame-ancestors 'none'" {
				resp.Header.Set("Content-Security-Policy", "frame-ancestors "+s.workspaceBase.String())
			}
			for _, cookie := range resp.Cookies() {
				if cookie.Name == gatewayCookie || cookie.Domain != "" {
					return errors.New("workspace issued a disallowed cookie")
				}
			}
			resp.Header.Set("Cache-Control", "no-store")
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) { writeProblem(w, workspaceUnavailable()) },
	}
}

func newWorkspaceTransport() *http.Transport {
	return &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ResponseHeaderTimeout: 30 * time.Second,
		IdleConnTimeout:       30 * time.Second,
	}
}
