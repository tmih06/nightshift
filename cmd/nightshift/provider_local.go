package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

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

func (p *localSandboxProvider) CreateFlags() []provider.OptionFlag {
	return []provider.OptionFlag{
		{Name: "pool", Usage: "Local warm pool", Default: defaultShellPool},
		{Name: localOptionAttach, Usage: "attach to a Local sandbox instead of claiming one"},
		{Name: localOptionDestroyVolume, Usage: "delete a Local repository volume on exit", Bool: true},
	}
}

func (p *localSandboxProvider) Available(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	if err := p.connect(ctx); err != nil {
		return err
	}
	if err := p.api.Healthy(ctx); err != nil {
		return fmt.Errorf("probe the Local services: %w", err)
	}
	return nil
}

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
	return boolValue(req.Options, name)
}

func boolValue(options map[string]string, name string) (bool, error) {
	text := options[name]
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

// List exposes the claimed Local fleet through the provider-neutral sandbox
// shape. The primary name stays the pod name; a claim name is kept as an
// alternate because `sbx ssh` and `sbx stop` accepted it before providers.
func (p *localSandboxProvider) List(ctx context.Context) ([]provider.Sandbox, error) {
	if err := p.connect(ctx); err != nil {
		return nil, err
	}
	fleet, err := p.api.Fleet(ctx)
	if err != nil {
		return nil, fmt.Errorf("list the Local sandboxes: %w", err)
	}
	claimed := claimedPods(&fleet)
	sandboxes := make([]provider.Sandbox, 0, len(claimed))
	for i := range claimed {
		pod := &claimed[i]
		sandbox := provider.Sandbox{
			Name:         pod.Name,
			Template:     pod.Template,
			Phase:        pod.Phase,
			Volume:       pod.Volume,
			OwnerKind:    pod.Owner.Kind,
			OwnerName:    pod.Owner.Name,
			ReattachHint: "nsh sbx ssh " + pod.Name,
			StopHint:     "nsh sbx stop " + pod.Name,
		}
		if pod.Target != nil {
			sandbox.Target = targetText(pod.Target)
		}
		if pod.Owner.Kind == "SandboxClaim" && pod.Owner.Name != "" && pod.Owner.Name != pod.Name {
			sandbox.AlternateNames = []string{pod.Owner.Name}
		}
		sandboxes = append(sandboxes, sandbox)
	}
	return sandboxes, nil
}

func (p *localSandboxProvider) StopFlags() []provider.OptionFlag {
	return []provider.OptionFlag{
		{Name: localOptionDestroyVolume, Usage: "delete a Local repository volume too", Bool: true},
	}
}

// Stop preserves the existing Local semantics: claim-kept sandboxes end by
// deleting their claim; checkout sandboxes end directly and only delete their
// volume when the flag or confirmation says so.
func (p *localSandboxProvider) Stop(ctx context.Context, sandbox *provider.Sandbox, req *provider.StopRequest) error {
	if err := p.connect(ctx); err != nil {
		return err
	}
	destroyVolume, err := boolValue(req.Options, localOptionDestroyVolume)
	if err != nil {
		return err
	}
	destroyVolume, err = confirmLocalVolumeDestruction(sandbox, destroyVolume, req.Interactive)
	if err != nil {
		return err
	}
	return p.deleteStoppedSandbox(ctx, sandbox, destroyVolume)
}

func confirmLocalVolumeDestruction(sandbox *provider.Sandbox, destroyVolume, interactive bool) (bool, error) {
	if !interactive || sandbox.Volume == "" || destroyVolume {
		return destroyVolume, nil
	}
	yes, cancelled, err := pickConfirm(fmt.Sprintf("Delete volume %s (its clone and unpushed work)?", sandbox.Volume))
	if err != nil {
		return false, err
	}
	if cancelled {
		return false, provider.ErrUserCancelled
	}
	return yes, nil
}

func (p *localSandboxProvider) deleteStoppedSandbox(ctx context.Context, sandbox *provider.Sandbox, destroyVolume bool) error {
	switch {
	case sandbox.OwnerKind == "SandboxClaim":
		if err := p.api.DeleteClaim(ctx, sandbox.OwnerName); err != nil {
			return fmt.Errorf("stop %s: %w", sandbox.Name, err)
		}
	case sandbox.Volume != "":
		if err := p.api.DeleteSandbox(ctx, sandbox.Name, destroyVolume); err != nil {
			return fmt.Errorf("stop %s: %w", sandbox.Name, err)
		}
	default:
		return fmt.Errorf("%s is not a claimed sandbox; nothing to stop", sandbox.Name)
	}
	return nil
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
