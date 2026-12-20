package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

	v1 "github.com/tmih06/nightshift/api/v1"
	"github.com/tmih06/nightshift/internal/services/sandbox"
)

const snapshotBuilderPath = "/usr/local/libexec/nightshift/instabox-runtime-snapshot"

type setupService struct {
	registry *sandbox.Registry
	defaults sandbox.Bootstrap
	probeID  string
	bundle   *runtimeBundle
	accounts func(context.Context) ([]v1.SandboxAccount, error)
	build    func(context.Context, string, sandbox.Bootstrap) error

	mu       sync.Mutex
	settings v1.SetupSettings
	Jobs     snapshotJobs
}

func newSetup(ctx context.Context, cfg Config, registry *sandbox.Registry) (*setupService, error) {
	settings, err := registry.SetupSettings(ctx)
	if err != nil {
		return nil, fmt.Errorf("load setup settings: %w", err)
	}
	probe, err := NewToken()
	if err != nil {
		return nil, err
	}
	s := &setupService{registry: registry, defaults: workspaceBootstrap(cfg), probeID: probe,
		settings: settings, accounts: setupSandboxAccounts}
	if _, err := os.Stat(snapshotBuilderPath); err == nil {
		s.build = buildAccountSnapshot
	}
	if cfg.RemoteBundleFile != "" {
		if cfg.RemoteBundleURL != "" || cfg.RemoteBundleSHA256 != "" {
			return nil, errors.New("configure either a local runtime bundle or an external URL and checksum, not both")
		}
		s.bundle, err = openRuntimeBundle(cfg.RemoteBundleFile)
		if err != nil {
			return nil, err
		}
		s.defaults.BundleSHA256 = s.bundle.digest
	}
	if err := s.Jobs.restore(ctx, registry, strings.ToLower(s.defaults.BundleSHA256)); err != nil {
		return nil, errors.Join(err, s.bundle.close())
	}
	return s, nil
}

func (s *setupService) bootstrap() sandbox.Bootstrap {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.configuredBootstrap()
}

func (s *setupService) configuredBootstrap() sandbox.Bootstrap {
	boot := s.defaults
	if s.settings.PublicOrigin != "" {
		boot.TunnelOrigin = s.settings.PublicOrigin
	}
	if s.bundle != nil && boot.TunnelOrigin != "" {
		boot.BundleURL = strings.TrimSuffix(boot.TunnelOrigin, "/") + "/v1/setup/runtime/" + s.bundle.digest
	}
	return boot
}

func (s *setupService) state() v1.SetupState {
	settings := s.settings
	settings.PublicOrigin = s.configuredBootstrap().TunnelOrigin
	bundle := s.defaults
	bundle.TunnelOrigin = "https://nightshift.invalid"
	return v1.SetupState{SetupSettings: settings, ProbeID: s.probeID,
		BundleConfigured: s.bundle != nil || bundle.Configured(), SnapshotBuildEnabled: s.build != nil}
}

func (s *setupService) State(context.Context) (v1.SetupState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state(), nil
}

func (s *setupService) Save(ctx context.Context, input v1.SetupSettings) (v1.SetupState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	input.Complete = input.Complete || s.settings.Complete
	if err := s.registry.SaveSetupSettings(ctx, input); err != nil {
		return v1.SetupState{}, fmt.Errorf("save setup settings: %w", err)
	}
	s.settings = input
	return s.state(), nil
}

func (s *setupService) Snapshots(ctx context.Context, start bool) ([]v1.SetupSnapshot, error) {
	accounts, err := s.accounts(ctx)
	if err != nil {
		return nil, err
	}
	boot := s.bootstrap()
	boot.BundleSHA256 = strings.ToLower(boot.BundleSHA256)
	return s.Jobs.status(ctx, accounts, boot, s.build, start)
}
