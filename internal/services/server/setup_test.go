package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	v1 "github.com/tmih06/nightshift/api/v1"
)

type setupFixture struct {
	settings v1.SetupSettings
}

func (f *setupFixture) State(context.Context) (v1.SetupState, error) {
	return v1.SetupState{SetupSettings: f.settings, ProbeID: "instance-marker"}, nil
}

func (f *setupFixture) Save(ctx context.Context, settings v1.SetupSettings) (v1.SetupState, error) {
	f.settings = settings
	return f.State(ctx)
}

func (f *setupFixture) Snapshots(_ context.Context, start bool) ([]v1.SetupSnapshot, error) {
	if start {
		return []v1.SetupSnapshot{{AccountID: "alpha", State: "queued"}}, nil
	}
	return []v1.SetupSnapshot{{AccountID: "alpha", State: "building"}}, nil
}

func TestSetupPublicOriginValidation(t *testing.T) {
	for _, tc := range []struct {
		input string
		want  string
		valid bool
	}{
		{"", "", true},
		{" https://nightshift.example:443/ ", "https://nightshift.example:443", true},
		{"http://nightshift.example", "", false},
		{"https://nightshift.example/path", "", false},
		{"https://nightshift.example/?", "", false},
		{"https://nightshift.example/#", "", false},
		{"https://name:password@nightshift.example", "", false},
	} {
		body, err := json.Marshal(v1.SetupSettings{PublicOrigin: tc.input})
		if err != nil {
			t.Fatal(err)
		}
		fixture := &setupFixture{}
		s, err := New(Config{Token: token, Setup: fixture})
		if err != nil {
			t.Fatal(err)
		}
		w := sendSetup(t, s, http.MethodPut, "/v1/setup", string(body))
		if (w.Code == http.StatusOK) != tc.valid || fixture.settings.PublicOrigin != tc.want {
			t.Errorf("setting %q -> %d %q; want valid=%t origin=%q", tc.input, w.Code, fixture.settings.PublicOrigin, tc.valid, tc.want)
		}
	}
}

func TestSetupProbeAndSnapshots(t *testing.T) {
	s, err := New(Config{Token: token, Setup: &setupFixture{
		settings: v1.SetupSettings{Complete: true, PublicOrigin: "https://nightshift.example"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	probe := sendSetup(t, s, http.MethodGet, "/v1/setup/probe", "")
	if probe.Code != http.StatusOK || strings.TrimSpace(probe.Body.String()) != `{"probeId":"instance-marker"}` ||
		probe.Header().Get("Access-Control-Allow-Origin") != "*" || probe.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("unexpected public probe: %d %s %v", probe.Code, probe.Body, probe.Header())
	}
	for method, state := range map[string]string{http.MethodGet: "building", http.MethodPost: "queued"} {
		response := sendSetup(t, s, method, "/v1/setup/snapshots", "")
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), state) {
			t.Errorf("%s snapshots = %d %s; want %q", method, response.Code, response.Body, state)
		}
	}
}

func sendSetup(t *testing.T, s *Server, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), method, "http://localhost"+path, strings.NewReader(body))
	if path != "/v1/setup/probe" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	return w
}
