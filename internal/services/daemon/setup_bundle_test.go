package daemon

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	v1 "github.com/tmih06/nightshift/api/v1"
)

func TestRuntimeBundleServesOnlyItsVerifiedDigest(t *testing.T) {
	payload := []byte("test archive")
	path := filepath.Join(t.TempDir(), "runtime.tgz")
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	bundle, err := openRuntimeBundle(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := bundle.close(); err != nil {
			t.Error(err)
		}
	})
	want := fmt.Sprintf("%x", sha256.Sum256(payload))
	if bundle.digest != want {
		t.Errorf("computed digest %q, want %q", bundle.digest, want)
	}
	const origin = "https://nightshift.example"
	s := setupService{bundle: bundle, settings: v1.SetupSettings{PublicOrigin: origin}}
	s.defaults.BundleSHA256 = bundle.digest
	if boot := s.bootstrap(); !boot.Configured() || boot.BundleURL != origin+"/v1/setup/runtime/"+want {
		t.Errorf("bootstrap config = %+v", boot)
	}
	for _, tc := range []struct {
		id, rangeHeader, body string
		code                  int
	}{
		{want, "", string(payload), http.StatusOK},
		{want, "bytes=0-3", "test", http.StatusPartialContent},
		{"wrong", "", "404 page not found\n", http.StatusNotFound},
	} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
		r.SetPathValue("id", tc.id)
		r.Header.Set("Range", tc.rangeHeader)
		w := httptest.NewRecorder()
		bundle.handler().ServeHTTP(w, r)
		if w.Code != tc.code || w.Body.String() != tc.body {
			t.Errorf("download %q %q = %d %q; want %d %q", tc.id, tc.rangeHeader, w.Code, w.Body, tc.code, tc.body)
		}
	}
}
