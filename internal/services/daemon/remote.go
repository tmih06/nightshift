package daemon

import (
	"context"
	"fmt"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
	"github.com/tmih06/nightshift/internal/services/cluster"
	"github.com/tmih06/nightshift/internal/services/sandbox"
	"github.com/tmih06/nightshift/internal/services/tunnel"
)

func remoteProviders(bundleDigest string) func(context.Context, string) (sandbox.Provider, error) {
	limits := &sandbox.StartLimits{}
	return func(ctx context.Context, account string) (sandbox.Provider, error) {
		kind, token, err := cluster.SandboxAccountCredential(ctx, account)
		if err != nil {
			return nil, fmt.Errorf("load sandbox provider account: %w", err)
		}
		switch kind {
		case sandbox.CodespacesKind:
			return sandbox.NewCodespaces(token), nil
		case sandbox.InstaBoxKind:
			return sandbox.NewInstaBox(token, limits, bundleDigest), nil
		default:
			return nil, v1.ErrInvalidSandboxAccount
		}
	}
}

func remoteBootstrap(current func() sandbox.Bootstrap, registry *sandbox.Registry, tunnels *tunnel.Hub) func(context.Context, string) (bool, error) {
	return func(ctx context.Context, id string) (bool, error) {
		bootstrap := current()
		bootstrap.Rotate, bootstrap.Revoke, bootstrap.Connected = tunnels.Rotate, tunnels.Revoke, tunnels.Connected
		return registry.BootstrapWorkspace(ctx, id, bootstrap)
	}
}

func validateSandboxAccount(ctx context.Context, req v1.SandboxAccountRequest) error {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	var provider sandbox.Provider
	switch req.Provider {
	case sandbox.InstaBoxKind:
		provider = sandbox.NewInstaBox(req.Credential, &sandbox.StartLimits{}, "")
	case sandbox.CodespacesKind:
		provider = sandbox.NewCodespaces(req.Credential)
	default:
		return v1.ErrInvalidSandboxAccount
	}
	if _, err := provider.Usage(ctx, ""); err != nil {
		return fmt.Errorf("check account usage: %w", err)
	}
	return nil
}

func workspaceBootstrap(cfg Config) sandbox.Bootstrap {
	return sandbox.Bootstrap{TunnelOrigin: cfg.RemoteTunnelOrigin, BundleURL: cfg.RemoteBundleURL,
		BundleSHA256: cfg.RemoteBundleSHA256}
}
