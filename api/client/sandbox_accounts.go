package client

import (
	"context"
	"net/http"

	v1 "github.com/tmih06/nightshift/api/v1"
)

const sandboxAccountsPath = "/v1/sandbox-provider-accounts"

func (c *Client) SandboxAccounts(ctx context.Context) ([]v1.SandboxAccount, error) {
	return fetch[[]v1.SandboxAccount](ctx, c, request{method: http.MethodGet, path: sandboxAccountsPath})
}

func (c *Client) AddSandboxAccount(ctx context.Context, spec v1.SandboxAccountRequest) (v1.SandboxAccount, error) {
	return fetch[v1.SandboxAccount](ctx, c, request{method: http.MethodPost, path: sandboxAccountsPath, body: spec})
}

func (c *Client) RemoveSandboxAccount(ctx context.Context, id string) error {
	_, err := fetch[struct{}](ctx, c, request{method: http.MethodDelete, path: sandboxAccountsPath + "/" + esc(id)})
	return err
}

func (c *Client) SandboxAccountUsage(ctx context.Context, id string) (v1.SandboxAccountUsage, error) {
	return fetch[v1.SandboxAccountUsage](ctx, c, request{method: http.MethodGet, path: sandboxAccountsPath + "/" + esc(id) + "/usage"})
}
