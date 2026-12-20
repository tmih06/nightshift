package sandbox

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
)

const CodespacesKind = "github-codespaces"
const codespacePath = "/user/codespaces"

var ErrCreateUnresolved = errors.New("provider create unresolved; adopt or abandon it")

type Codespaces struct {
	http remoteHTTP
	exec func(context.Context, string, []byte, ...string) ([]byte, error)
}

func NewCodespaces(token string) *Codespaces {
	p := &Codespaces{http: providerHTTP("https://api.github.com", token)}
	p.exec = p.ssh
	return p
}

func (*Codespaces) Kind() string { return CodespacesKind }

func (*Codespaces) Capabilities() Capabilities {
	return Capabilities{PrivateAttach: true, PrivatePorts: true}
}

type codespace struct {
	Name        string     `json:"name"`
	DisplayName string     `json:"display_name"`
	State       string     `json:"state"`
	IdleMinutes int        `json:"idle_timeout_minutes"`
	DeleteAt    *time.Time `json:"retention_expires_at"`
	Repository  struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
	Machine struct {
		CPUs   int `json:"cpus"`
		Memory int `json:"memory_in_bytes"`
	} `json:"machine"`
}

func (p *Codespaces) instance(account string, row codespace) Instance {
	state := "starting"
	switch row.State {
	case "Available", "InUse":
		state = stateReady
	case "Shutdown", "Archived":
		state = stateStopped
	case "ShuttingDown":
		state = stateStopping
	case "Failed", "Deleted":
		state = stateFailed
	}
	return Instance{
		Lease: Lease{Provider: p.Kind(), AccountID: account, ExternalID: row.Name, State: state, ExpiresAt: row.DeleteAt,
			Capabilities: p.Capabilities(), Persistence: "codespace-retained", Tunnel: true, IdleTimeout: time.Duration(row.IdleMinutes) * time.Minute},
		Resources: v1.WorkspaceSize{CPU: strconv.Itoa(row.Machine.CPUs), Memory: fmt.Sprintf("%dMi", row.Machine.Memory>>20)},
	}
}

func (p *Codespaces) Create(ctx context.Context, req Provision) (Instance, error) {
	if !repositoryName.MatchString(req.Spec.Repo) || !remoteName.MatchString(req.IdempotencyKey) {
		return Instance{}, v1.ErrInvalidWorkspace
	}
	body := struct {
		Ref         string `json:"ref,omitempty"`
		DisplayName string `json:"display_name"`
		OptOut      bool   `json:"multi_repo_permissions_opt_out"`
	}{Ref: req.Spec.Ref, DisplayName: req.IdempotencyKey, OptOut: true}
	var row codespace
	// GitHub has no idempotency header. Only the first durable attempt can POST.
	err := p.http.do(ctx, remoteRequest{method: http.MethodPost, path: "/repos/" + req.Spec.Repo + "/codespaces", body: body}, &row)
	if errors.Is(err, v1.ErrWorkspaceNotFound) || codespacesRejected(err) {
		return Instance{}, fmt.Errorf("%w: Codespaces refused creation", v1.ErrInvalidWorkspace)
	}
	if err != nil || row.Name == "" {
		return p.RecoverCreate(ctx, req)
	}
	return p.instance(req.AccountID, row), nil
}

func codespacesRejected(err error) bool {
	var status remoteStatus
	return errors.As(err, &status) && status.code >= 400 && status.code < 500
}

func (p *Codespaces) RecoverCreate(ctx context.Context, req Provision) (Instance, error) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	for attempt := 0; attempt < 4; attempt++ {
		var matches []codespace
		err := p.each(ctx, func(row codespace) {
			if row.DisplayName == req.IdempotencyKey && strings.EqualFold(row.Repository.FullName, req.Spec.Repo) {
				matches = append(matches, row)
			}
		})
		if err == nil && len(matches) == 1 && matches[0].Name != "" {
			return p.instance(req.AccountID, matches[0]), nil
		}
		if err != nil || len(matches) > 1 || attempt == 3 || waitRemote(ctx, time.Second) != nil {
			break
		}
	}
	return Instance{}, ErrCreateUnresolved
}

func (p *Codespaces) AdoptCreate(ctx context.Context, req Provision, id string) (Instance, error) {
	var row codespace
	if err := p.get(ctx, id, &row); err != nil {
		return Instance{}, err
	}
	if row.Name != id || !strings.EqualFold(row.Repository.FullName, req.Spec.Repo) {
		return Instance{}, v1.ErrInvalidWorkspace
	}
	return p.instance(req.AccountID, row), nil
}

func (p *Codespaces) get(ctx context.Context, id string, out *codespace) error {
	path, err := remotePath(codespacePath+"/", id)
	if err != nil {
		return err
	}
	return p.http.do(ctx, remoteRequest{method: http.MethodGet, path: path}, out)
}

func (p *Codespaces) Inspect(ctx context.Context, lease Lease) (Instance, error) {
	var row codespace
	err := p.get(ctx, lease.ExternalID, &row)
	return p.instance(lease.AccountID, row), err
}

func (p *Codespaces) Start(ctx context.Context, lease Lease) (Instance, error) {
	return p.change(ctx, lease, actionStart)
}

func (p *Codespaces) Stop(ctx context.Context, lease Lease) (Instance, error) {
	return p.change(ctx, lease, "stop")
}

func (*Codespaces) Suspend(context.Context, Lease) (Instance, error) {
	return Instance{}, ErrSuspendUnsupported
}

func (p *Codespaces) Resume(ctx context.Context, lease Lease) (Instance, error) {
	return p.Start(ctx, lease)
}

func (p *Codespaces) change(ctx context.Context, lease Lease, action string) (Instance, error) {
	current, err := p.Inspect(ctx, lease)
	if err != nil || (action == actionStart && current.Lease.State == stateReady) || (action == "stop" && current.Lease.State == stateStopped) {
		return current, err
	}
	path, err := remotePath(codespacePath+"/", lease.ExternalID)
	if err != nil {
		return Instance{}, err
	}
	var row codespace
	err = p.http.do(ctx, remoteRequest{method: http.MethodPost, path: path + "/" + action}, &row)
	return p.instance(lease.AccountID, row), err
}

func (p *Codespaces) Delete(ctx context.Context, lease Lease) error {
	path, err := remotePath(codespacePath+"/", lease.ExternalID)
	if err != nil {
		return err
	}
	err = p.http.do(ctx, remoteRequest{method: http.MethodDelete, path: path}, nil)
	if errors.Is(err, v1.ErrWorkspaceNotFound) {
		return nil
	}
	return err
}

func (p *Codespaces) each(ctx context.Context, visit func(codespace)) error {
	for page := 1; ; page++ {
		var out struct {
			Total      int         `json:"total_count"`
			Codespaces []codespace `json:"codespaces"`
		}
		path := fmt.Sprintf("%s?per_page=100&page=%d", codespacePath, page)
		if err := p.http.do(ctx, remoteRequest{method: http.MethodGet, path: path}, &out); err != nil {
			return err
		}
		for _, row := range out.Codespaces {
			visit(row)
		}
		if len(out.Codespaces) < 100 || page*100 >= out.Total {
			return nil
		}
	}
}

func (p *Codespaces) Discover(ctx context.Context, account string) ([]Instance, error) {
	var out []Instance
	err := p.each(ctx, func(row codespace) { out = append(out, p.instance(account, row)) })
	return out, err
}

func (p *Codespaces) Usage(ctx context.Context, account string) (v1.SandboxAccountUsage, error) {
	rows, err := p.Discover(ctx, account)
	if err != nil {
		return v1.SandboxAccountUsage{}, err
	}
	billing := p.billingUsage(ctx)
	meters := make([]v1.SandboxMeter, 1, 1+len(billing))
	meters[0] = v1.SandboxMeter{Name: "codespaces", Unit: meterCount, Used: float64(len(rows))}
	active := 0
	for i := range rows {
		switch rows[i].Lease.State {
		case stateStopped, stateFailed:
		default:
			active++
		}
	}
	return v1.SandboxAccountUsage{Available: true, Active: &active, Meters: append(meters, billing...)}, nil
}

func (p *Codespaces) billingUsage(ctx context.Context) []v1.SandboxMeter {
	var user struct {
		Login string `json:"login"`
	}
	if err := p.http.do(ctx, remoteRequest{method: http.MethodGet, path: "/user"}, &user); err != nil || !remoteName.MatchString(user.Login) {
		return nil
	}
	now := time.Now().UTC()
	path := fmt.Sprintf("/users/%s/settings/billing/usage?year=%d&month=%d", user.Login, now.Year(), now.Month())
	var report struct {
		Items []struct {
			Product  string  `json:"product"`
			SKU      string  `json:"sku"`
			Unit     string  `json:"unitType"`
			Quantity float64 `json:"quantity"`
		} `json:"usageItems"`
	}
	// The enhanced billing endpoint can be unavailable to a Codespaces token.
	if err := p.http.do(ctx, remoteRequest{method: http.MethodGet, path: path}, &report); err != nil {
		return nil
	}
	meters := make([]v1.SandboxMeter, 0, len(report.Items))
	for _, item := range report.Items {
		if !strings.EqualFold(item.Product, "codespaces") {
			continue
		}
		i := slices.IndexFunc(meters, func(m v1.SandboxMeter) bool { return m.Name == item.SKU && m.Unit == item.Unit })
		if i == -1 {
			meters = append(meters, v1.SandboxMeter{Name: item.SKU, Unit: item.Unit, Used: item.Quantity})
		} else {
			meters[i].Used += item.Quantity
		}
	}
	return meters
}

func (p *Codespaces) Exec(ctx context.Context, lease Lease, generation string, stdin []byte, argv ...string) ([]byte, error) {
	if !remoteName.MatchString(lease.ExternalID) || (generation != "" && generation != lease.ExternalID) || len(argv) == 0 {
		return nil, v1.ErrInvalidWorkspace
	}
	return p.exec(ctx, lease.ExternalID, stdin, argv...)
}

func (p *Codespaces) ssh(ctx context.Context, id string, stdin []byte, argv ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, remoteExecTimeout)
	defer cancel()
	escaped := make([]string, len(argv))
	for i, arg := range argv {
		escaped[i] = "'" + strings.ReplaceAll(arg, "'", "'\"'\"'") + "'"
	}
	encoded := base64.StdEncoding.EncodeToString(stdin)
	script := "set -o pipefail\nprintf %s '" + encoded + "' | base64 -d | " + strings.Join(escaped, " ") + "\n"
	cmd := exec.CommandContext(ctx, "gh")
	cmd.Args = append(cmd.Args, "codespace", "ssh", "--codespace", id, "--", "-T", "bash", "-s")
	cmd.Env = append(os.Environ(), "GH_TOKEN="+p.http.token, "GH_HOST=github.com", "GH_PROMPT_DISABLED=1")
	cmd.Stdin = strings.NewReader(script)
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("execute in Codespace: %w", err)
	}
	return out, nil
}

func (*Codespaces) Attach(_ context.Context, lease Lease) (Endpoint, error) {
	return remoteAttach(lease)
}
