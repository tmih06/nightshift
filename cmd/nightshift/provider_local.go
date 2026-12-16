package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/tmih06/nightshift/api/client"
	"github.com/tmih06/nightshift/internal/sandbox/provider"
)

// localSandboxProvider adapts Nightshift's existing Kubernetes fleet to the
// provider contract. It stays in the terminal for now because Local attach is
// Nightshift's Herdr terminal UI; external providers live under internal/.
type localSandboxProvider struct {
	w           *workerOptions
	api         *client.Client
	stopForward func()
}

const (
	localOptionAttach        = "attach"
	localOptionDestroyVolume = "destroy-volume"
)

func newLocalSandboxProvider(w *workerOptions) *localSandboxProvider {
	return &localSandboxProvider{w: w, stopForward: func() {}}
}

func (p *localSandboxProvider) Descriptor() provider.Descriptor {
	return provider.Descriptor{
		ID:     "local",
		Name:   "Local",
		Detail: "Nightshift Kubernetes fleet",
	}
}

func (p *localSandboxProvider) CreateFlags() []provider.CreateFlag {
	return []provider.CreateFlag{
		{Name: "pool", Usage: "Local warm pool", Default: defaultShellPool},
		{Name: localOptionAttach, Usage: "attach to a Local sandbox instead of claiming one"},
		{Name: localOptionDestroyVolume, Usage: "delete a Local repository volume on exit", Bool: true},
	}
}

func (p *localSandboxProvider) Available(context.Context) error { return nil }

func (p *localSandboxProvider) ValidateCreate(req *provider.CreateRequest) error {
	if req.Option(localOptionAttach) != "" && req.Repository != "" {
		return errors.New("sbx new --attach takes no repository (use sbx ssh SANDBOX)")
	}
	destroyVolume, err := boolOption(req, localOptionDestroyVolume)
	if err != nil {
		return err
	}
	if destroyVolume && req.Repository == "" {
		return errors.New("--destroy-volume only applies to a repository checkout")
	}
	return nil
}

func boolOption(req *provider.CreateRequest, name string) (bool, error) {
	text := req.Option(name)
	if text == "" {
		return false, nil
	}
	value, err := strconv.ParseBool(text)
	if err != nil {
		return false, fmt.Errorf("--%s: %w", name, err)
	}
	return value, nil
}

func (p *localSandboxProvider) connect(ctx context.Context) error {
	if p.api != nil {
		return nil
	}
	api, stopForward, err := shellClient(ctx, p.w)
	if err != nil {
		return err
	}
	p.api = api
	p.stopForward = stopForward
	return nil
}

// Close ends the local API port-forward, when this command started one.
func (p *localSandboxProvider) Close() {
	p.stopForward()
	p.api = nil
	p.stopForward = func() {}
}

func (p *localSandboxProvider) Create(ctx context.Context, req *provider.CreateRequest) (*provider.Session, error) {
	if err := p.connect(ctx); err != nil {
		return nil, err
	}
	destroyVolume, err := boolOption(req, localOptionDestroyVolume)
	if err != nil {
		return nil, err
	}
	lo := localCreateArgs{
		pool:          defaultShellPool,
		branch:        req.Branch,
		repo:          req.Repository,
		keep:          req.Keep,
		destroyOnExit: req.DestroyOnExit,
		destroyVolume: destroyVolume,
	}
	if pool := req.Option("pool"); pool != "" {
		lo.pool = pool
	}
	lo.attach = req.Option(localOptionAttach)
	sandbox, cleanup, err := lo.setup(ctx, p.api)
	if err != nil {
		return nil, err
	}
	return &provider.Session{
		Name:         sandbox,
		Cleanup:      cleanup,
		ReattachHint: "nsh sbx ssh " + sandbox,
		StopHint:     "nsh sbx stop " + sandbox,
	}, nil
}

func (p *localSandboxProvider) Attach(ctx context.Context, session *provider.Session) (provider.AttachOutcome, error) {
	if err := p.connect(ctx); err != nil {
		return provider.AttachOutcome{}, err
	}
	term, err := shellTerminal(ctx, p.api, session.Name)
	if err != nil {
		return provider.AttachOutcome{}, err
	}
	outcome := runShellTerminal(p.api, session.Name, term)
	return provider.AttachOutcome{
		Detached: outcome.detached,
		Ended:    outcome.ended,
	}, outcome.err
}
