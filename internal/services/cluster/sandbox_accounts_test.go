package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"

	v1 "github.com/tmih06/nightshift/api/v1"
)

func TestSandboxAccountCredentialsStayInTheSecret(t *testing.T) {
	const id = "aaaaaaaaaaaaaaaaaaaaaaaa"
	t.Setenv("SANDBOX_ACCOUNT_PATCH", t.TempDir()+"/patch")
	t.Setenv("SANDBOX_ACCOUNT_SECRET", fakeSandboxAccountSecret(t, id))
	stubKubectl(t, `
case " $* " in
  *" get secret nightshift-sandbox-accounts "*) printf '%s' "$SANDBOX_ACCOUNT_SECRET" ;;
  *" patch secret nightshift-sandbox-accounts "*) cat > "$SANDBOX_ACCOUNT_PATCH" ;;
  *) exit 1 ;;
esac
`)
	accounts := SandboxAccounts{RemoteUsage: func(_ context.Context, account string) (v1.SandboxAccountUsage, error) {
		if account != id {
			t.Errorf("unexpected usage account: %q", account)
		}
		return v1.SandboxAccountUsage{Available: true}, nil
	}}
	ctx := t.Context()
	provider, credential, err := SandboxAccountCredential(ctx, id)
	if err != nil || provider != "instabox" || credential != "fixture-key" {
		t.Errorf("Secret account did not load: provider=%q err=%v", provider, err)
	}
	items, err := accounts.SandboxAccounts(ctx)
	if err != nil || len(items) != 2 || items[0].ID != id || items[0].Name != "fixture" {
		t.Errorf("metadata listing: %+v, %v", items, err)
	}
	usage, err := accounts.SandboxAccountUsage(ctx, id)
	if err != nil || !usage.Available {
		t.Errorf("remote usage: %+v, %v", usage, err)
	}
	if _, _, err := SandboxAccountCredential(ctx, "not-found"); !errors.Is(err, v1.ErrSandboxAccountNotFound) {
		t.Errorf("unknown credential: %v", err)
	}
	added, err := accounts.AddSandboxAccount(ctx, v1.SandboxAccountRequest{Provider: "instabox", Name: " added ", Credential: "fixture-key"})
	if err != nil || added.ID == "" || added.Name != "added" {
		t.Errorf("add account: %+v, %v", added, err)
	}
	if err := accounts.RemoveSandboxAccount(ctx, added.ID); err != nil {
		t.Errorf("remove account: %v", err)
	}
}

func fakeSandboxAccountSecret(t *testing.T, id string) string {
	t.Helper()
	return fakeSandboxAccountEntries(t, sandboxAccountData{
		SandboxAccount: v1.SandboxAccount{ID: id, Name: "fixture", Provider: "instabox"}, Credential: "fixture-key",
	})
}

func fakeSandboxAccountEntries(t *testing.T, accounts ...sandboxAccountData) string {
	t.Helper()
	entries := make(map[string][]byte, len(accounts))
	for _, account := range accounts {
		raw, err := json.Marshal(account)
		if err != nil {
			t.Errorf("marshal sandbox account fixture: %v", err)
		}
		entries[account.ID] = raw
	}
	secret, err := json.Marshal(map[string]map[string][]byte{sandboxSecretDataField: entries})
	if err != nil {
		t.Errorf("marshal Secret fixture: %v", err)
	}
	return string(secret)
}

func TestSandboxAccountsOfSameProviderStayIndependent(t *testing.T) {
	accounts := []sandboxAccountData{
		{SandboxAccount: v1.SandboxAccount{ID: "aaaaaaaaaaaaaaaaaaaaaaaa", Name: "Alpha", Provider: "instabox"}, Credential: "fixture-alpha"},
		{SandboxAccount: v1.SandboxAccount{ID: "bbbbbbbbbbbbbbbbbbbbbbbb", Name: "Beta", Provider: "instabox"}, Credential: "fixture-beta"},
		{SandboxAccount: v1.SandboxAccount{ID: "cccccccccccccccccccccccc", Name: "Gamma", Provider: "instabox"}, Credential: "fixture-gamma"},
	}
	t.Setenv("SANDBOX_ACCOUNT_SECRET", fakeSandboxAccountEntries(t, accounts...))
	dir := t.TempDir()
	t.Setenv("SANDBOX_ACCOUNT_PATCH", dir+"/patch")
	stubKubectl(t, `
case " $* " in
  *" get secret nightshift-sandbox-accounts "*) printf '%s' "$SANDBOX_ACCOUNT_SECRET" ;;
  *" patch secret nightshift-sandbox-accounts "*) cat > "$SANDBOX_ACCOUNT_PATCH" ;;
  *) exit 1 ;;
esac
`)
	store := SandboxAccounts{}
	list, err := store.SandboxAccounts(t.Context())
	if err != nil || len(list) != 4 {
		t.Errorf("list should include three InstaBox connections and local Kubernetes: %+v, %v", list, err)
		return
	}
	for i, account := range accounts {
		provider, credential, err := SandboxAccountCredential(t.Context(), account.ID)
		if err != nil || provider != account.Provider || credential != account.Credential || list[i] != account.SandboxAccount {
			t.Errorf("metadata or credential mismatched for %s: %v", account.Name, err)
		}
	}
	id := accounts[1].ID
	if err := store.RemoveSandboxAccount(t.Context(), id); err != nil {
		t.Errorf("remove second connection: %v", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Errorf("open patch directory: %v", err)
		return
	}
	t.Cleanup(func() {
		if err := root.Close(); err != nil {
			t.Errorf("close patch directory: %v", err)
		}
	})
	raw, err := root.ReadFile("patch")
	var patch struct{ Data map[string]*string }
	if err != nil {
		t.Errorf("read remove patch: %v", err)
		return
	}
	if err := json.Unmarshal(raw, &patch); err != nil {
		t.Errorf("decode remove patch: %v", err)
		return
	}
	if value, ok := patch.Data[id]; !ok || value != nil || len(patch.Data) != 1 {
		t.Errorf("remove must target only the second connection")
	}
}
