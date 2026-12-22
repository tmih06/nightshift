package providers

import (
	"context"
	"errors"
	"strings"
)

// OpenCode's sign-in: an API key from the OpenCode console (the Go
// subscription's key). The OpenCode CLI reads it from OPENCODE_API_KEY or
// from its auth.json; the egress proxy swaps the sandbox's placeholder for
// the real key on opencode.ai's inference paths. Keys do not expire, so
// there is nothing to renew.
const methodKey = "key"

type opencode struct{}

// opencodeEnv is the egress secret OpenCode's key travels as.
const opencodeEnv = "OPENCODE_API_KEY"

func newOpenCode() Provider { return &opencode{} }

func (*opencode) Info() Info {
	return Info{
		ID: "opencode", Name: "OpenCode", Secret: opencodeEnv,
		Pool: snapshotPool, LoginFile: ".local/share/opencode/auth.json",
		Hosts: []string{"opencode.ai"},
		Methods: []Method{{
			ID: methodKey, Label: "OpenCode Go API key", Kind: KindPaste,
			Hint: "Create a key at https://opencode.ai/auth and paste it here.",
		}},
	}
}

func (c *opencode) Begin(_ context.Context, id string) (Pending, error) {
	m, err := method(c, id)
	if err != nil {
		return Pending{}, err
	}
	return Pending{Provider: c.Info().ID, Method: m}, nil
}

func (*opencode) Finish(_ context.Context, _ Pending, input string) (Credential, error) {
	key := strings.TrimSpace(input)
	if key == "" || strings.ContainsAny(key, " \t\r\n") {
		return Credential{}, errors.New("paste an OpenCode API key on one line")
	}
	return Credential{Access: key}, nil
}

func (*opencode) Refresh(context.Context, Credential) (Credential, error) {
	return Credential{}, ErrNoRefresh
}

// SandboxLogin is the auth.json the OpenCode CLI reads for the Go provider.
func (*opencode) SandboxLogin(_ Credential, placeholder string) ([]byte, error) {
	return marshal(map[string]any{
		"opencode-go": map[string]any{"type": "api", "key": placeholder},
	})
}

func (*opencode) Companions(Credential) map[string]string { return nil }
