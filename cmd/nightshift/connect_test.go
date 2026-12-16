package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeKubectl puts a kubectl stand-in running script first on PATH.
func fakeKubectl(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	chmod := exec.CommandContext(t.Context(), "sh", "-c", `chmod 700 "$STUB_DIR/kubectl"`)
	chmod.Env = append(os.Environ(), "STUB_DIR="+dir)
	if out, err := chmod.CombinedOutput(); err != nil {
		t.Fatalf("make the stub executable: %v\n%s", err, out)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// With no server named, connect bootstraps the local cluster: the token
// from its secret, the API already answering on $PORT reused as it is.
func TestConnectBootstrapsTheLocalCluster(t *testing.T) {
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	fakeKubectl(t, "#!/bin/sh\ncase \"$*\" in\n  *get*secret*) printf 'fresh' | base64 ;;\n  *) exit 1 ;;\nesac\n")
	t.Setenv("PORT", u.Port())
	t.Setenv("NIGHTSHIFT_CONTEXT", "kind-test")

	api, cleanup, err := connect(context.Background(), options{})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if api.URL() != srv.URL {
		t.Errorf("api = %s, want %s", api.URL(), srv.URL)
	}
	if err := api.Healthy(context.Background()); err != nil {
		t.Errorf("health: %v", err)
	}
	if auth != "Bearer fresh" {
		t.Errorf("authorization = %q, want the secret's token", auth)
	}
}

// A provider health probe owns only the startup context. Cancelling that
// context after the probe must not kill the port-forward the provider will
// use for creation.
func TestLocalForwardSurvivesTheSetupContext(t *testing.T) {
	fakeKubectl(t, "#!/bin/sh\nexec sleep 30\n")
	ctx, cancel := context.WithCancel(context.Background())
	cleanup, done, _, err := launchForward(ctx, "kind-test", 17777)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case <-done:
		t.Fatal("the setup context killed the port-forward")
	case <-time.After(150 * time.Millisecond):
	}
	cleanup()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("cleanup did not stop the port-forward")
	}
}

// Without the token secret, connect says how to get one instead of dying on
// kubectl's error.
func TestConnectSaysToRunMakeUpWithoutATokenSecret(t *testing.T) {
	fakeKubectl(t, "#!/bin/sh\necho 'Error from server (NotFound): secrets \"nightshiftd-token\" not found' >&2\nexit 1\n")
	t.Setenv("NIGHTSHIFT_CONTEXT", "kind-test")
	_, _, err := connect(context.Background(), options{})
	if err == nil || !strings.Contains(err.Error(), "no API token in kind-test; run: make up") {
		t.Errorf("err = %v, want the make-up hint", err)
	}
}

// With no kubectl at all there is nothing to bootstrap from, and the error
// stays the pass--api one.
func TestConnectWithoutKubectlKeepsTheNoServerError(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	_, _, err := connect(context.Background(), options{})
	if err == nil || !strings.Contains(err.Error(), "no services server") {
		t.Errorf("err = %v, want the no-services-server error", err)
	}
}
