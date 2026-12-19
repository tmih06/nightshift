package server

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/tmih06/nightshift/api/client"
	v1 "github.com/tmih06/nightshift/api/v1"
)

type testSandboxAccounts struct {
	meta v1.SandboxAccount
	body v1.SandboxAccountRequest
}

func (a *testSandboxAccounts) SandboxAccounts(context.Context) ([]v1.SandboxAccount, error) {
	return []v1.SandboxAccount{a.meta}, nil
}

func (a *testSandboxAccounts) AddSandboxAccount(_ context.Context, req v1.SandboxAccountRequest) (v1.SandboxAccount, error) {
	a.body = req
	a.meta = v1.SandboxAccount{ID: "account", Name: req.Name, Provider: req.Provider}
	return a.meta, nil
}

func (a *testSandboxAccounts) RemoveSandboxAccount(_ context.Context, id string) error {
	if a.meta.ID != id {
		return v1.ErrSandboxAccountNotFound
	}
	a.meta = v1.SandboxAccount{}
	return nil
}

func (a *testSandboxAccounts) SandboxAccountUsage(_ context.Context, id string) (v1.SandboxAccountUsage, error) {
	if a.meta.ID != id {
		return v1.SandboxAccountUsage{}, v1.ErrSandboxAccountNotFound
	}
	return v1.SandboxAccountUsage{Meters: []v1.SandboxMeter{}}, nil
}

func TestSandboxAccountAPIKeepsCredentialsWriteOnly(t *testing.T) {
	ctx := t.Context()
	accounts := &testSandboxAccounts{}
	s, err := New(Config{Token: token, SandboxAccounts: accounts})
	if err != nil {
		t.Fatalf("create server: %v", err)
	}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	checkSandboxAccountWrite(t, ts.URL)
	c, err := client.New(ts.URL, token)
	if err != nil {
		t.Fatalf("create client: %v", err)
	}
	list, err := c.SandboxAccounts(ctx)
	if err != nil || len(list) != 1 || list[0].Name != "test" || accounts.body.Credential != "example-secret" {
		t.Errorf("list: %+v, %v; credential reached store: %t", list, err, accounts.body.Credential == "example-secret")
	}
	if usage, err := c.SandboxAccountUsage(ctx, "account"); err != nil || usage.Available {
		t.Errorf("unavailable usage: %+v, %v", usage, err)
	}
	if err := c.RemoveSandboxAccount(ctx, "account"); err != nil || accounts.meta.ID != "" {
		t.Errorf("remove: %v; metadata: %+v", err, accounts.meta)
	}
}

func checkSandboxAccountWrite(t *testing.T, base string) {
	t.Helper()
	for _, authorized := range []bool{false, true} {
		input := bytes.NewBufferString(`{"provider":"instabox","name":"test","credential":"example-secret"}`)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+sandboxAccountsPath, input)
		if err != nil {
			t.Fatalf("create request: %v", err)
		}
		want := http.StatusUnauthorized
		if authorized {
			req.Header.Set("Authorization", "Bearer "+token)
			want = http.StatusCreated
		}
		resp, raw := do(t, req)
		if resp.StatusCode != want || bytes.Contains(raw, []byte("example-secret")) || bytes.Contains(raw, []byte("\"credential\"")) {
			t.Errorf("account response: status %d, want %d; credential present: %t", resp.StatusCode, want, bytes.Contains(raw, []byte("example-secret")))
		}
	}
}
