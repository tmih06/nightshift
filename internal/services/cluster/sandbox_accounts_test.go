package cluster

import (
	"context"
	"encoding/json"
	"errors"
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
	raw, err := json.Marshal(sandboxAccountData{
		SandboxAccount: v1.SandboxAccount{ID: id, Name: "fixture", Provider: "instabox"}, Credential: "fixture-key",
	})
	if err != nil {
		t.Errorf("marshal sandbox account fixture: %v", err)
	}
	secret, err := json.Marshal(map[string]map[string][]byte{"data": {id: raw}})
	if err != nil {
		t.Errorf("marshal Secret fixture: %v", err)
	}
	return string(secret)
}
