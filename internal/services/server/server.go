// Package server is the HTTP face of the Nightshift services: it implements
// the contract in api/openapi.yaml over whatever backends it is given, and
// knows nothing of Kubernetes.
package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"time"

	"charm.land/log/v2"

	"github.com/tmih06/nightshift/api"
	v1 "github.com/tmih06/nightshift/api/v1"
)

// maxBody bounds a request body. Nothing in the API sends more than a few
// kilobytes.
const maxBody = 1 << 20

// Config is everything a Server needs.
type Config struct {
	// Token is the bearer token every request but /v1/healthz must carry.
	Token string
	// Hosts are the Host header names, besides loopback, that requests may
	// use. It defeats DNS rebinding from a web page.
	Hosts []string
	// AnyHost accepts every Host header, for a server behind a gateway that
	// has its own names. The token is still required.
	AnyHost bool
	// Version is the server's build, for bug reports.
	Version string
	// Cluster says which cluster the services act on.
	Cluster v1.ClusterInfo
	// WatchInterval is how often a fleet watch looks; default 2s.
	WatchInterval time.Duration
	// StreamKeepAlive is how often a quiet event stream says it is still open;
	// default 15s.
	StreamKeepAlive time.Duration

	Fleet                  Fleet
	Claims                 Claims
	Checkouts              Checkouts
	Volumes                Volumes
	Terminals              Terminals
	Accounts               Accounts
	SandboxAccounts        SandboxAccounts
	ValidateSandboxAccount func(context.Context, v1.SandboxAccountRequest) error
	Setup                  Setup
	Runs                   Runs
	Roles                  Roles
	Sessions               Sessions
	Workspaces             Workspaces
	WorkspaceGateway       WorkspaceGateway
	WorkspaceTunnels       WorkspaceTunnels
	TunnelRegistry         TunnelRegistry
	RemoteBootstrap        func(context.Context, string) (bool, error)
	WorkerLinks            WorkerLinks
	RuntimeBundle          http.Handler
	Snapshot               Snapshot
	// WebDir holds the built web frontend served at / on the same origin as
	// the API. Empty leaves only the API running.
	WebDir string
}

// Server serves the API.
type Server struct {
	cfg                Config
	tokenHash          [32]byte
	hosts              map[string]bool
	workspaceTransport *http.Transport
}

type handler func(http.ResponseWriter, *http.Request) error

type route struct {
	method  string
	pattern string
	handle  handler
	public  bool
	// workers is whether a workers-scoped token may use the route. Only the
	// run worker routes and /v1/mcp carry it.
	workers bool
}

// principal is who a token speaks for. A scoped principal is a lead bound to
// one parent, minted by v1.WorkerToken; it reaches only the worker routes and
// only its own workers.
type principal struct {
	scoped bool
	parent string
}

type principalKey struct{}

// principalOf is who the request's token speaks for, as wrap authenticated it.
func principalOf(r *http.Request) principal {
	if p, ok := r.Context().Value(principalKey{}).(principal); ok {
		return p
	}
	return principal{}
}

// New returns a Server, or says what is wrong with cfg. A server without a
// token would let anyone who can reach it open a shell in a sandbox, so it
// does not exist.
func New(cfg Config) (*Server, error) {
	if cfg.Token == "" {
		return nil, errors.New("a token is required: the API can open a shell in a sandbox")
	}
	if cfg.WatchInterval <= 0 {
		cfg.WatchInterval = 2 * time.Second
	}
	if cfg.StreamKeepAlive <= 0 {
		cfg.StreamKeepAlive = 15 * time.Second
	}
	s := &Server{cfg: cfg, tokenHash: sha256.Sum256([]byte(cfg.Token)),
		workspaceTransport: newWorkspaceTransport(), hosts: map[string]bool{
			"localhost": true, "127.0.0.1": true, "::1": true,
		}}
	for _, h := range cfg.Hosts {
		s.hosts[strings.ToLower(h)] = true
	}
	return s, nil
}

// Routes lists every "METHOD /path" the server answers, which a test compares
// with the contract.
func (s *Server) Routes() []string {
	rs := s.routes()
	out := make([]string, len(rs))
	for i, r := range rs {
		out[i] = r.method + " " + r.pattern
	}
	return out
}

func (s *Server) routes() []route {
	var rs []route
	for _, group := range [][]route{s.metaRoutes(), s.fleetRoutes(), s.claimRoutes(), s.checkoutRoutes(), s.runRoutes(), s.roleRoutes(), s.sessionRoutes(), s.workspaceRoutes(), s.linkRoutes(), s.terminalRoutes(), s.accountRoutes(), s.sandboxAccountRoutes(), s.workspaceTunnelRoutes(), s.setupRoutes(), s.snapshotRoutes()} {
		rs = append(rs, group...)
	}
	return rs
}

// Handler is the whole API.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	for _, r := range s.routes() {
		mux.Handle(r.method+" "+r.pattern, s.wrap(r))
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeProblem(w, notFound("no such endpoint"))
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.hostOK(r.Host) {
			writeProblem(w, &apiError{status: http.StatusForbidden, code: v1.CodeUnauthorized, detail: "this Host is not allowed"})
			return
		}
		if id, rest, ok := splitWorkspaceRequestPath(r.URL.Path); ok {
			rw := r.Clone(r.Context())
			rw.URL.Path = rest
			rw.URL.RawPath = ""
			s.serveWorkspace(id, w, rw)
			return
		}
		if r.URL.Path != "/v1" && !strings.HasPrefix(r.URL.Path, "/v1/") {
			s.serveWeb(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// wrap puts a route behind the checks every request gets, and turns what the
// handler returns into a response.
func (s *Server) wrap(rt route) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				log.Error("handler panicked", "route", rt.method+" "+rt.pattern, "panic", v)
				writeProblem(w, errors.New("the server failed"))
			}
		}()
		if !s.hostOK(r.Host) {
			writeProblem(w, &apiError{status: http.StatusForbidden, code: v1.CodeUnauthorized, detail: "this Host is not allowed"})
			return
		}
		who, ok := s.authenticate(r)
		if !rt.public && !ok {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeProblem(w, &apiError{status: http.StatusUnauthorized, code: v1.CodeUnauthorized, detail: "send Authorization: Bearer <token>"})
			return
		}
		if !rt.public && who.scoped && !rt.workers {
			writeProblem(w, &apiError{status: http.StatusForbidden, code: v1.CodeUnauthorized, detail: "a workers token reaches only the run worker routes and /v1/mcp"})
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), principalKey{}, who))
		r.Body = http.MaxBytesReader(w, r.Body, maxBody)
		if err := rt.handle(w, r); err != nil {
			writeProblem(w, err)
		}
	})
}

func (s *Server) hostOK(host string) bool {
	if s.cfg.AnyHost {
		return true
	}
	name, _, err := net.SplitHostPort(host)
	if err != nil {
		name = strings.Trim(host, "[]")
	}
	return s.hosts[strings.ToLower(name)]
}

// authenticate is who the bearer token speaks for. The full token is
// compared in constant time over hashes so that its length does not leak; a
// workers token carries its own proof, which ParseWorkerToken checks in
// constant time.
func (s *Server) authenticate(r *http.Request) (principal, bool) {
	got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return principal{}, false
	}
	sum := sha256.Sum256([]byte(got))
	if subtle.ConstantTimeCompare(sum[:], s.tokenHash[:]) == 1 {
		return principal{}, true
	}
	if parent, ok := v1.ParseWorkerToken(got, s.cfg.Token); ok {
		return principal{scoped: true, parent: parent}, true
	}
	return principal{}, false
}

// decode reads a JSON request body into v. Fields it does not know are
// ignored, as the contract promises.
func decode(r *http.Request, v any) error {
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		return invalid("the body is not the JSON this endpoint takes: " + err.Error())
	}
	return nil
}

// need is x, or the error that says the server does not offer what it stands
// for.
func need[T any](x T, what string) (T, error) {
	if any(x) == nil {
		return x, unavailable("this server does not offer " + what)
	}
	return x, nil
}

func (s *Server) metaRoutes() []route {
	return []route{
		{method: http.MethodGet, pattern: "/v1/healthz", public: true, handle: func(w http.ResponseWriter, _ *http.Request) error {
			w.Header().Set("Content-Type", "text/plain")
			_, err := w.Write([]byte("ok\n"))
			return wrap("write the answer", err)
		}},
		{method: http.MethodGet, pattern: "/v1", handle: s.info},
		{method: http.MethodGet, pattern: "/v1/openapi.yaml", handle: func(w http.ResponseWriter, _ *http.Request) error {
			w.Header().Set("Content-Type", "application/yaml")
			_, err := w.Write(api.OpenAPI)
			return wrap("write the answer", err)
		}},
	}
}

func (s *Server) info(w http.ResponseWriter, _ *http.Request) error {
	caps := []string{}
	for _, c := range []struct {
		name string
		has  bool
	}{
		{v1.CapFleetWatch, s.cfg.Fleet != nil},
		{v1.CapAccounts, s.cfg.Accounts != nil},
		{v1.CapCheckouts, s.cfg.Checkouts != nil},
		{v1.CapTerminals, s.cfg.Terminals != nil},
		{v1.CapRuns, s.cfg.Runs != nil},
		{v1.CapSessions, s.cfg.Sessions != nil},
	} {
		if c.has {
			caps = append(caps, c.name)
		}
	}
	writeJSON(w, http.StatusOK, v1.Info{
		APIVersion:   v1.Version,
		Version:      s.cfg.Version,
		Cluster:      s.cfg.Cluster,
		Capabilities: caps,
	})
	return nil
}
