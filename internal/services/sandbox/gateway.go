package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
)

const t3CLI = "/opt/t3code/apps/server/dist/bin.mjs"
const t3Project = "/home/node/workspace/project"

func (r *Registry) WorkspaceTarget(ctx context.Context, id string) (address, generation string, err error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	item, err := r.load(ctx, id)
	if err != nil {
		return "", "", err
	}
	p, err := r.providerForLease(ctx, item.Instance.Lease)
	if err != nil {
		return "", "", err
	}
	target, err := p.Attach(ctx, item.Instance.Lease)
	if err != nil {
		return "", "", fmt.Errorf("attach sandbox: %w", err)
	}
	return target.Address, target.Generation, nil
}

func (r *Registry) WorkspacePair(ctx context.Context, id, generation string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	item, err := r.load(ctx, id)
	if err != nil {
		return "", err
	}
	p, err := r.providerForLease(ctx, item.Instance.Lease)
	if err != nil {
		return "", err
	}
	if err := r.prepareCodexAccount(ctx, item, p, generation); err != nil {
		return "", err
	}
	return Pair(ctx, p.Exec, item.Instance.Lease, generation)
}

type ExecFunc func(context.Context, Lease, string, []byte, ...string) ([]byte, error)

func Pair(ctx context.Context, exec ExecFunc, lease Lease, generation string) (string, error) {
	if generation == "" {
		return "", v1.ErrWorkspaceNotReady
	}
	raw, err := exec(ctx, lease, generation, nil, "node", t3CLI, "auth", "pairing", "create", "--ttl", "2m", "--json")
	if err != nil {
		return "", fmt.Errorf("issue T3 pairing: %w", err)
	}
	var result struct{ Credential string }
	if json.Unmarshal(raw, &result) != nil || result.Credential == "" {
		return "", errors.New("T3 did not return a pairing credential")
	}
	return result.Credential, nil
}

func (r *Registry) WorkspaceThread(ctx context.Context, id, prompt string) (v1.WorkspaceThread, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	item, err := r.load(ctx, id)
	if err != nil {
		return v1.WorkspaceThread{}, err
	}
	p, err := r.providerForLease(ctx, item.Instance.Lease)
	if err != nil {
		return v1.WorkspaceThread{}, err
	}
	if item.Instance.Lease.AccountID != r.account {
		return StartThread(ctx, remoteT3Exec(p.Exec, remoteRoot(item.Instance.Lease, id)), item.Instance.Lease, item.Spec, prompt)
	}
	if err := r.prepareCodexAccount(ctx, item, p, ""); err != nil {
		return v1.WorkspaceThread{}, err
	}
	return StartThread(ctx, p.Exec, item.Instance.Lease, item.Spec, prompt)
}

func remoteT3Exec(exec ExecFunc, root string) ExecFunc {
	return func(ctx context.Context, lease Lease, generation string, stdin []byte, argv ...string) ([]byte, error) {
		for i, arg := range argv {
			switch arg {
			case t3CLI:
				argv[i] = root + "/runtime/t3code/apps/server/dist/bin.mjs"
			case t3Project:
				argv[i] = root + "/project"
			}
		}
		cmd := make([]string, 0, 5+len(argv))
		cmd = append(cmd, "bash", "-c", `set -eu; root=$1; shift; . "$root/runtime/env.sh"; exec "$@"`, "nightshift", root)
		return exec(ctx, lease, generation, stdin, append(cmd, argv...)...)
	}
}

func StartThread(ctx context.Context, exec ExecFunc, lease Lease, spec v1.WorkspaceRequest, prompt string) (v1.WorkspaceThread, error) {
	if _, err := exec(ctx, lease, "", nil, "node", t3CLI, "project", "add", t3Project); err != nil &&
		!strings.Contains(err.Error(), "An active project already exists") {
		return v1.WorkspaceThread{}, fmt.Errorf("register T3 project: %w", err)
	}
	argv := []string{"node", t3CLI, "thread", "start", "--json"}
	if spec.Agent != "" {
		argv = append(argv, "--provider", spec.Agent)
	}
	if spec.Model != "" {
		argv = append(argv, "--model", spec.Model)
	}
	argv = append(argv, t3Project, "-")
	raw, err := exec(ctx, lease, "", []byte(prompt), argv...)
	if err != nil {
		return v1.WorkspaceThread{}, fmt.Errorf("start T3 thread: %w", err)
	}
	var result struct {
		ThreadID string `json:"threadId"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return v1.WorkspaceThread{}, fmt.Errorf("decode T3 thread: %w", err)
	}
	return v1.WorkspaceThread{ID: result.ThreadID}, nil
}
