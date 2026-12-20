package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
)

const remoteBundleSetup = `
set -eu
umask 077
root=$1
url=$2
digest=$3
tunnel=$4
repo=$5
ref=$6
kind=$7
download_seconds=$8
IFS= read -r token
IFS= read -r auth || true
mkdir -p "$root"
exec 9>"$root/bootstrap.lock"
flock -x 9
base="/opt/nightshift/runtime-$digest"
if [ "$kind" = instabox ] && [ ! -e "$root/runtime" ] &&
   [ -x "$base/bin/nightshift-sandbox-agent" ] &&
   [ -f "$base/t3code/apps/server/dist/bin.mjs" ]; then
  ln -s "$base" "$root/runtime"
fi
if [ ! -x "$root/runtime/bin/nightshift-sandbox-agent" ]; then
  staging=$(mktemp -d "$root/install.XXXXXXXX")
  trap 'rm -rf -- "$staging"' EXIT
  curl -fsS --max-time "$download_seconds" --proto '=https' "$url" -o "$staging/bundle.tgz"
  printf '%s  %s\n' "$digest" "$staging/bundle.tgz" | sha256sum -c --status
  mkdir "$staging/runtime"
  tar -xzf "$staging/bundle.tgz" -C "$staging/runtime"
  test -x "$staging/runtime/bin/nightshift-sandbox-agent"
  mv "$staging/runtime" "$root/runtime"
fi
if [ "$kind" = github-codespaces ]; then
  test -d "/workspaces/${repo##*/}"
  ln -sfn "/workspaces/${repo##*/}" "$root/project"
elif [ ! -d "$root/project" ]; then
  checkout=$(mktemp -d "$root/checkout.XXXXXXXX")
  export GIT_TERMINAL_PROMPT=0
  git -C "$checkout" init -q
  git -C "$checkout" fetch -q --depth 1 "https://github.com/$repo" "${ref:-HEAD}"
  git -C "$checkout" checkout -q --detach FETCH_HEAD
  mv "$checkout" "$root/project"
fi
printf '%s\n' "$token" > "$root/token.next"
mv "$root/token.next" "$root/token"
. "$root/runtime/env.sh"
export OPENCODE_DISABLE_AUTOUPDATE=true OPENCODE_API_KEY=nightshift:secret:OPENCODE_API_KEY
if [ -n "$auth" ]; then
  test -n "$CODEX_HOME"
  command -v codex >/dev/null
  mkdir -p "$CODEX_HOME"
  printf '%s\n' "$auth" > "$CODEX_HOME/auth.json.next"
  mv "$CODEX_HOME/auth.json.next" "$CODEX_HOME/auth.json"
fi
mkdir -p "$T3CODE_HOME/userdata"
settings="$T3CODE_HOME/userdata/settings.json"
if [ ! -f "$settings" ]; then
  printf '%s\n' '{"providerInstances":{"opencode":{"driver":"opencode","enabled":true,"config":{}},"codex":{"driver":"codex","enabled":true,"config":{}}}}' > "$settings"
fi
cd "$root/project"
if ! curl -s --noproxy '*' --max-time 2 http://127.0.0.1:3773/ -o /dev/null; then
  nohup node "$root/runtime/t3code/apps/server/dist/bin.mjs" serve --host 127.0.0.1 --port 3773 </dev/null >"$root/t3.log" 2>&1 9>&- &
fi
for _ in {1..20}; do
  if curl -s --noproxy '*' --max-time 1 http://127.0.0.1:3773/ -o /dev/null; then break; fi
  sleep 0.5
done
curl -s --noproxy '*' --max-time 2 http://127.0.0.1:3773/ -o /dev/null
if ! curl -s --noproxy '*' --max-time 2 http://127.0.0.1:18080/ -o /dev/null; then
  nohup nightshift-sandbox-agent --url "$tunnel" --token-file "$root/token" \
    --t3-dir "$root/runtime/t3code/apps/server/dist" </dev/null >"$root/agent.log" 2>&1 9>&- &
fi
`

const remoteBundleDownloadSeconds = "100"
const remoteBootstrapTimeout = 145 * time.Second

type Bootstrap struct {
	TunnelOrigin string
	BundleURL    string
	BundleSHA256 string
	Rotate       func(string, string) error
	Revoke       func(string)
	Connected    func(string) bool
}

func (r *Registry) BootstrapWorkspace(ctx context.Context, id string, boot Bootstrap) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, remoteBootstrapTimeout)
	defer cancel()
	item, err := r.load(ctx, id)
	if err != nil || item.Instance.Lease.AccountID == r.account {
		return false, err
	}
	if boot.Connected(id) {
		return true, nil
	}
	r.remoteMu.Lock()
	defer r.remoteMu.Unlock()
	if boot.Connected(id) {
		return true, nil
	}
	return true, r.startRemoteRuntime(ctx, item, boot)
}

func (r *Registry) startRemoteRuntime(ctx context.Context, item record, boot Bootstrap) error {
	if err := validateRemoteBundle(boot); err != nil {
		return err
	}
	p, err := r.providerForLease(ctx, item.Instance.Lease)
	if err != nil {
		return err
	}
	result, err := p.Inspect(ctx, item.Instance.Lease)
	if err != nil {
		return fmt.Errorf("inspect remote runtime: %w", err)
	}
	if _, err := p.Attach(ctx, result.Lease); err != nil {
		return fmt.Errorf("check remote runtime target: %w", err)
	}
	token, input, err := r.remoteRuntimeInput(ctx, item)
	if err != nil {
		return err
	}
	if err := boot.Rotate(item.ID, token); err != nil {
		return err
	}
	tunnelURL := "wss://" + strings.TrimPrefix(boot.TunnelOrigin, "https://") + "/v1/workspace-sessions/" + item.ID + "/tunnel"
	root := remoteRoot(result.Lease, item.ID)
	_, err = p.Exec(ctx, result.Lease, "", input, "bash", "-c", remoteBundleSetup, "nightshift",
		root, boot.BundleURL, strings.ToLower(boot.BundleSHA256), tunnelURL, item.Spec.Repo, item.Spec.Ref, p.Kind(), remoteBundleDownloadSeconds)
	if err != nil {
		boot.Revoke(item.ID)
		return fmt.Errorf("start remote Nightshift runtime: %w", err)
	}
	for !boot.Connected(item.ID) {
		if err := waitRemote(ctx, 250*time.Millisecond); err != nil {
			return v1.ErrWorkspaceNotReady
		}
	}
	return nil
}

func validateRemoteBundle(boot Bootstrap) error {
	if !remoteHTTPS(boot.TunnelOrigin, true) || !remoteHTTPS(boot.BundleURL, false) {
		return errors.New("remote workspaces require a public HTTPS tunnel origin and bundle URL")
	}
	sum, err := hex.DecodeString(boot.BundleSHA256)
	if err != nil || len(sum) != 32 {
		return errors.New("remote workspaces require a SHA-256 bundle digest")
	}
	return nil
}

func (r *Registry) remoteRuntimeInput(ctx context.Context, item record) (token string, input []byte, err error) {
	var raw [32]byte
	rand.Read(raw[:])
	token = base64.RawURLEncoding.EncodeToString(raw[:])
	input = []byte(token + "\n")
	if item.Spec.Agent == codexAgent {
		_, login, err := r.codexLogin(ctx, item.ID, item.Spec.AIAccountID)
		if err != nil {
			return "", nil, err
		}
		input = append(append(input, login...), '\n')
	}
	return token, input, nil
}

func (boot Bootstrap) Configured() bool {
	sum, err := hex.DecodeString(boot.BundleSHA256)
	return err == nil && len(sum) == 32 && remoteHTTPS(boot.TunnelOrigin, true) && remoteHTTPS(boot.BundleURL, false)
}

func remoteHTTPS(value string, origin bool) bool {
	u, err := url.Parse(value)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && u.Fragment == "" &&
		(!origin || (u.Path == "" && u.RawQuery == ""))
}

func remoteRoot(lease Lease, id string) string {
	if lease.Provider == CodespacesKind {
		return "/workspaces/.nightshift/" + id
	}
	return "/data/.nightshift/" + id
}

func (r *Registry) ProviderUsage(ctx context.Context, account string) (v1.SandboxAccountUsage, error) {
	p, err := r.providerFor(ctx, account)
	if errors.Is(err, v1.ErrInvalidSandboxAccount) {
		return v1.SandboxAccountUsage{Meters: []v1.SandboxMeter{}}, nil
	}
	if err != nil {
		return v1.SandboxAccountUsage{}, err
	}
	usage, err := p.Usage(ctx, account)
	if err != nil {
		return v1.SandboxAccountUsage{}, fmt.Errorf("read provider usage: %w", err)
	}
	return usage, nil
}

func (r *Registry) ExecRemoteWorkspace(ctx context.Context, id string, argv []string) (v1.WorkspaceExecResult, error) {
	if len(argv) == 0 || argv[0] == "" {
		return v1.WorkspaceExecResult{}, v1.ErrInvalidWorkspace
	}
	item, err := r.load(ctx, id)
	if err != nil {
		return v1.WorkspaceExecResult{}, err
	}
	lease := item.Instance.Lease
	if lease.AccountID == r.account {
		return v1.WorkspaceExecResult{}, v1.ErrInvalidWorkspace
	}
	p, err := r.providerForLease(ctx, lease)
	if err != nil {
		return v1.WorkspaceExecResult{}, err
	}
	current, err := p.Inspect(ctx, lease)
	if err != nil {
		return v1.WorkspaceExecResult{}, fmt.Errorf("inspect remote sandbox: %w", err)
	}
	if current.Lease.State != stateReady {
		return v1.WorkspaceExecResult{}, v1.ErrWorkspaceNotReady
	}
	raw, err := p.Exec(ctx, current.Lease, "", nil, argv...)
	if err != nil {
		return v1.WorkspaceExecResult{}, fmt.Errorf("execute in remote workspace: %w", err)
	}
	return v1.WorkspaceExecResult{Stdout: string(raw)}, nil
}

func (r *Registry) DeleteRemoteWorkspace(ctx context.Context, id string) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.migrate(ctx); err != nil {
		return err
	}
	item, err := r.get(ctx, id)
	if err != nil {
		return err
	}
	lease := item.Instance.Lease
	if lease.AccountID == r.account && !item.Spec.Standby {
		return v1.ErrInvalidWorkspace
	}
	p, err := r.providerForLease(ctx, lease)
	if err != nil {
		return err
	}
	if err := p.Delete(ctx, lease); err != nil {
		return fmt.Errorf("delete remote sandbox: %w", err)
	}
	if _, err := r.db.ExecContext(ctx, "DELETE FROM workspace_registry WHERE id = ?", id); err != nil {
		return fmt.Errorf("remove deleted workspace: %w", err)
	}
	return nil
}
