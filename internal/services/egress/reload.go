package egress

import (
	"context"
	"fmt"
	"time"
)

// loadInitialSecrets builds the first engine. With a secret source it tries
// the object and falls back to the volume files when the read fails, so the
// proxy still boots while the API is down; the watch retries every interval.
func loadInitialSecrets(cfg Config, opts Options) (*SecretEngine, error) {
	if opts.SecretSource != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		data, err := opts.SecretSource.SecretData(ctx)
		cancel()
		if err == nil {
			return newSecretEngine(cfg.Secrets, data, opts.Getenv)
		}
	}
	return NewSecretEngine(cfg.Secrets, opts.Getenv)
}

// ReloadSecrets re-reads every secret binding and swaps the new engine in
// when any value changed. File-backed bindings let a refresher replace a
// short-lived OAuth access token without restarting the proxy. With a secret
// source the values come from the API object, which a write reaches at once;
// the volume mirror lags it by minutes. A failed read keeps the current
// secrets: falling back to the volume could resurrect an older token. It
// reports whether the loaded secrets changed.
func (p *Proxy) ReloadSecrets(ctx context.Context) (bool, error) {
	var (
		next *SecretEngine
		err  error
	)
	if p.secretSource != nil {
		fetchCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		data, ferr := p.secretSource.SecretData(fetchCtx)
		cancel()
		if ferr != nil {
			return false, fmt.Errorf("reload secrets: %w", ferr)
		}
		next, err = newSecretEngine(p.cfg.Secrets, data, p.getenv)
	} else {
		next, err = NewSecretEngine(p.cfg.Secrets, p.getenv)
	}
	if err != nil {
		return false, fmt.Errorf("reload secrets: %w", err)
	}
	if next.signature() == p.secrets.Load().signature() {
		return false, nil
	}
	p.secrets.Store(next)
	p.pool.onReload(next)
	return true, nil
}

// WatchSecrets reloads secrets every interval until ctx ends. It calls
// onChange (when non-nil) after each reload that changed anything, and
// onError for a failed reload; the previous secrets stay active on error.
func (p *Proxy) WatchSecrets(ctx context.Context, interval time.Duration, onChange func(), onError func(error)) {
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
