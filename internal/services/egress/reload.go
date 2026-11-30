package egress

import (
	"context"
	"fmt"
	"time"
)

// noEnvironment resolves no variable: object mode never falls back to the
// environment, which a pod start froze.
func noEnvironment(string) string { return "" }

// policyReader is how one load resolves secret files, and whether the
// environment may back bindings that name no file. The object is the truth
// when it can be read; the volume mirror and the environment are the
// fallback while it cannot.
func policyReader(ctx context.Context, source SecretObjectSource, getenv func(string) string) (read func(string) ([]byte, error), env func(string) string, err error) {
	if source == nil {
		return fileSecretsReader(), getenv, nil
	}
	fetchCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	data, err := source.SecretData(fetchCtx)
	cancel()
	if err != nil {
		return nil, nil, fmt.Errorf("read the secret object: %w", err)
	}
	return objectSecretsReader(data), noEnvironment, nil
}

// loadInitialSecrets builds the first policy. With a secret source it tries
// the object and falls back to the volume files when the read fails, so the
// proxy still boots while the API is down; the watch retries every interval.
func loadInitialSecrets(cfg Config, opts Options) (*policySnapshot, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	read, getenv, err := policyReader(ctx, opts.SecretSource, opts.Getenv)
	cancel()
	if err != nil {
		read, getenv = fileSecretsReader(), opts.Getenv
	}
	return buildPolicy(cfg, read, getenv)
}

// ReloadSecrets re-reads every secret binding and the custom mappings, and
// swaps the new policy in when either changed. File-backed bindings let a
// refresher replace a short-lived OAuth access token without restarting the
// proxy, and the custom mappings let a person open egress to their own hosts
// the same way. With a secret source the values come from the API object,
// which a write reaches at once; the volume mirror lags it by minutes. A
// failed read keeps the current policy: falling back to the volume could
// resurrect an older token. It reports whether the policy changed.
func (p *Proxy) ReloadSecrets(ctx context.Context) (bool, error) {
	read, getenv, err := policyReader(ctx, p.secretSource, p.getenv)
	if err != nil {
		return false, fmt.Errorf("reload secrets: %w", err)
	}
	next, err := buildPolicy(p.cfg, read, getenv)
	if err != nil {
		return false, fmt.Errorf("reload secrets: %w", err)
	}
	current := p.policy.Load()
	if next.signature() == current.signature() {
		return false, nil
	}
	p.policy.Store(next)
	return true, nil
}

// WatchSecrets re-reads the secrets every interval, reporting through
// onChange when they changed and onError when a reload failed. It returns
// when ctx is done.
func (p *Proxy) WatchSecrets(ctx context.Context, interval time.Duration, onChange func(), onError func(error)) {
	if interval <= 0 {
		interval = 15 * time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			changed, err := p.ReloadSecrets(ctx)
			switch {
			case err != nil && onError != nil:
				onError(err)
			case changed && onChange != nil:
				onChange()
			}
		}
	}
}
