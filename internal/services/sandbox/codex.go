package sandbox

import (
	"context"
	"fmt"

	v1 "github.com/tmih06/nightshift/api/v1"
)

const codexAgent = "codex"
const codexWorkspaceModel = "gpt-6-luna"

type CodexLogin func(ctx context.Context, workspace, account string) (name string, login []byte, err error)

func (r *Registry) SetCodexLogin(login CodexLogin) { r.codexLogin = login }

func (r *Registry) resolveCodexAccount(ctx context.Context, id string, spec *v1.WorkspaceRequest) error {
	if spec.Agent != codexAgent {
		if spec.AIAccountID != "" {
			return fmt.Errorf("%w: AI account selection is only supported for Codex", v1.ErrInvalidWorkspace)
		}
		return nil
	}
	if spec.Model != codexWorkspaceModel {
		return fmt.Errorf("%w: unsupported Codex model", v1.ErrInvalidWorkspace)
	}
	if r.codexLogin == nil {
		return fmt.Errorf("%w: Codex workspace login is unavailable", v1.ErrSandboxCapacity)
	}
	account, _, err := r.codexLogin(ctx, id, spec.AIAccountID)
	if err != nil {
		return err
	}
	spec.AIAccountID = account
	return nil
}

const installCodexLogin = `
command -v codex >/dev/null
test -n "$CODEX_HOME"
umask 077
mkdir -p "$CODEX_HOME"
tmp=$(mktemp "$CODEX_HOME/auth.XXXXXXXX")
trap 'rm -f "$tmp"' EXIT
cat > "$tmp"
if ! cmp -s "$tmp" "$CODEX_HOME/auth.json"; then
  mv "$tmp" "$CODEX_HOME/auth.json"
fi
`

func (r *Registry) prepareCodexAccount(ctx context.Context, item record, p Provider, generation string) error {
	if item.Spec.Agent != codexAgent {
		return nil
	}
	if r.codexLogin == nil || item.Spec.AIAccountID == "" {
		return v1.ErrWorkspaceNotReady
	}
	_, login, err := r.codexLogin(ctx, item.ID, item.Spec.AIAccountID)
	if err != nil {
		return err
	}
	if _, err := p.Exec(ctx, item.Instance.Lease, generation, login, "sh", "-ec", installCodexLogin); err != nil {
		return fmt.Errorf("install Codex workspace login: %w", err)
	}
	return nil
}
