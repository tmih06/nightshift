package server

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	v1 "github.com/tmih06/nightshift/api/v1"
)

type Setup interface {
	State(context.Context) (v1.SetupState, error)
	Save(context.Context, v1.SetupSettings) (v1.SetupState, error)
	Snapshots(context.Context, bool) ([]v1.SetupSnapshot, error)
}

func (s *Server) setupRoutes() []route {
	return []route{
		{method: http.MethodGet, pattern: "/v1/setup", handle: s.setupState},
		{method: http.MethodPut, pattern: "/v1/setup", handle: s.saveSetup},
		{method: http.MethodGet, pattern: "/v1/setup/probe", public: true, handle: s.setupProbe},
		{method: http.MethodGet, pattern: "/v1/setup/snapshots", handle: s.setupSnapshots},
		{method: http.MethodPost, pattern: "/v1/setup/snapshots", handle: s.setupSnapshots},
		{method: http.MethodGet, pattern: "/v1/setup/runtime/{id}", public: true, handle: s.setupRuntime},
	}
}

func (s *Server) setupRuntime(w http.ResponseWriter, r *http.Request) error {
	if s.cfg.RuntimeBundle == nil {
		return notFound("no runtime bundle is served here")
	}
	s.cfg.RuntimeBundle.ServeHTTP(w, r)
	return nil
}

func (s *Server) setupState(w http.ResponseWriter, r *http.Request) error {
	setup, err := need(s.cfg.Setup, "Nightshift setup")
	if err != nil {
		return err
	}
	out, err := setup.State(r.Context())
	if err != nil {
		return fmt.Errorf("read setup: %w", err)
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

func (s *Server) saveSetup(w http.ResponseWriter, r *http.Request) error {
	setup, err := need(s.cfg.Setup, "Nightshift setup")
	if err != nil {
		return err
	}
	var input v1.SetupSettings
	if err := decode(r, &input); err != nil {
		return err
	}
	input.PublicOrigin = strings.TrimSuffix(strings.TrimSpace(input.PublicOrigin), "/")
	if input.PublicOrigin != "" && !isSetupOrigin(input.PublicOrigin) {
		return invalid("enter an HTTPS public origin without a path, query, or credentials")
	}
	out, err := setup.Save(r.Context(), input)
	if err != nil {
		return fmt.Errorf("save setup: %w", err)
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

func isSetupOrigin(origin string) bool {
	u, err := url.Parse(origin)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil &&
		u.Path == "" && !u.ForceQuery && u.RawQuery == "" && !strings.Contains(origin, "#")
}

func (s *Server) setupProbe(w http.ResponseWriter, r *http.Request) error {
	setup, err := need(s.cfg.Setup, "Nightshift setup")
	if err != nil {
		return err
	}
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Cache-Control", "no-store")
	out, err := setup.State(r.Context())
	if err != nil {
		return fmt.Errorf("read setup probe: %w", err)
	}
	writeJSON(w, http.StatusOK, map[string]string{"probeId": out.ProbeID})
	return nil
}

func (s *Server) setupSnapshots(w http.ResponseWriter, r *http.Request) error {
	setup, err := need(s.cfg.Setup, "Nightshift setup")
	if err != nil {
		return err
	}
	out, err := setup.Snapshots(r.Context(), r.Method == http.MethodPost)
	if err != nil {
		return fmt.Errorf("read setup snapshots: %w", err)
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}
