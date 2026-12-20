package sandbox

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
)

const InstaBoxKind = "instabox"
const instaMachines = "/v1/machines"
const instaRunning = "running"
const instaSuspended = "suspended"
const instaIdempotency = "Idempotency-Key"
const instaVaultField = "vault"

type InstaBox struct {
	http         remoteHTTP
	starts       *StartLimits
	bundleDigest string
}

type StartLimits struct {
	mu     sync.Mutex
	recent map[string][]time.Time
}

func (l *StartLimits) take(account string, now time.Time) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	times := l.recent[account]
	day, available := instaStartWindowBudget(times, now)
	if !available {
		return errors.New("InstaBox account start budget exhausted; wait before retrying")
	}
	if l.recent == nil {
		l.recent = make(map[string][]time.Time)
	}
	l.recent[account] = append(times[len(times)-day:], now)
	return nil
}

func instaStartWindowBudget(times []time.Time, now time.Time) (int, bool) {
	minute, hour, day := 0, 0, 0
	for _, t := range times {
		age := now.Sub(t)
		if age < time.Minute {
			minute++
		}
		if age < time.Hour {
			hour++
		}
		if age < 24*time.Hour {
			day++
		}
	}
	return day, minute < 3 && hour < 50 && day < 100
}

func NewInstaBox(token string, limits *StartLimits, bundleDigest string) *InstaBox {
	return &InstaBox{http: providerHTTP("https://api.instabox.sh", token), starts: limits, bundleDigest: strings.ToLower(bundleDigest)}
}

func (p *InstaBox) CanStart(account string) bool {
	p.starts.mu.Lock()
	defer p.starts.mu.Unlock()
	_, available := instaStartWindowBudget(p.starts.recent[account], time.Now())
	return available
}

func (*InstaBox) Kind() string { return InstaBoxKind }
func (*InstaBox) Capabilities() Capabilities {
	return Capabilities{Suspend: true, PrivateAttach: true, PrivatePorts: true}
}

type instaMachine struct {
	ID          string     `json:"id"`
	Name        string     `json:"name"`
	State       string     `json:"state"`
	DeleteAt    *time.Time `json:"deleteAt"`
	IdleSeconds int        `json:"autoSuspendAfterSeconds"`
	Suspendable *bool      `json:"suspendable"`
	Spec        struct {
		CPUs   int `json:"vcpus"`
		Memory int `json:"memMiB"`
	} `json:"spec"`
}

func (p *InstaBox) instance(account string, row instaMachine) Instance {
	state := row.State
	switch state {
	case instaRunning:
		state = stateReady
	case instaSuspended:
		state = stateStopped
	case "error", "deleted":
		state = stateFailed
	}
	caps := p.Capabilities()
	if row.Suspendable != nil {
		caps.Suspend = *row.Suspendable
	}
	return Instance{Lease: Lease{Provider: p.Kind(), AccountID: account, ExternalID: row.ID,
		State: state, ExpiresAt: row.DeleteAt, IdleTimeout: time.Duration(row.IdleSeconds) * time.Second,
		Persistence: "persistent-data", Tunnel: true, Capabilities: caps},
		Resources: v1.WorkspaceSize{CPU: strconv.Itoa(row.Spec.CPUs), Memory: fmt.Sprintf("%dMi", row.Spec.Memory)}}
}

func (p *InstaBox) Create(ctx context.Context, req Provision) (Instance, error) {
	if !repositoryName.MatchString(req.Spec.Repo) || !remoteName.MatchString(req.IdempotencyKey) {
		return Instance{}, v1.ErrInvalidWorkspace
	}
	if err := p.starts.take(req.AccountID, time.Now()); err != nil {
		return Instance{}, err
	}
	if req.SnapshotID != "" {
		row, err := p.createFromSnapshot(ctx, req)
		if !snapshotCreateRejected(err) {
			return p.instance(req.AccountID, row), err
		}
	}
	body := map[string]any{"name": req.IdempotencyKey, "templateId": "agent-browser", "failFast": true, instaVaultField: false}
	row, err := p.operation(ctx, remoteRequest{method: http.MethodPost, path: instaMachines, body: body,
		headers: map[string]string{instaIdempotency: req.IdempotencyKey}})
	return p.instance(req.AccountID, row), err
}

func (p *InstaBox) RecoverCreate(ctx context.Context, req Provision) (Instance, error) {
	var matches []instaMachine
	err := p.each(ctx, func(row instaMachine) {
		if row.Name == req.IdempotencyKey {
			matches = append(matches, row)
		}
	})
	if err == nil && len(matches) == 1 {
		return p.instance(req.AccountID, matches[0]), nil
	}
	return Instance{}, ErrCreateUnresolved
}

func (p *InstaBox) AdoptCreate(ctx context.Context, req Provision, id string) (Instance, error) {
	row, err := p.machine(ctx, id)
	if err == nil && row.Name != req.IdempotencyKey {
		return Instance{}, v1.ErrInvalidWorkspace
	}
	return p.instance(req.AccountID, row), err
}

type instaOperation struct {
	ID        string        `json:"id"`
	MachineID string        `json:"machineId"`
	State     string        `json:"state"`
	Machine   *instaMachine `json:"machine"`
	Error     *struct {
		Code string `json:"code"`
	} `json:"error"`
}

type instaOperationRejected struct{ error }

func (e instaOperationRejected) Unwrap() error { return e.error }

func (p *InstaBox) operation(ctx context.Context, req remoteRequest) (instaMachine, error) {
	ctx, cancel := context.WithTimeout(ctx, 58*time.Second)
	defer cancel()
	var op instaOperation
	if err := p.http.do(ctx, req, &op); err != nil {
		return instaMachine{}, instaOperationRejected{err}
	}
	for op.State == "queued" || op.State == instaRunning {
		path, err := remotePath("/v1/operations/", op.ID)
		if err != nil {
			return instaMachine{}, err
		}
		op = instaOperation{}
		if err := p.http.do(ctx, remoteRequest{method: http.MethodGet, path: path + "?wait=5s"}, &op); err != nil {
			return instaMachine{}, err
		}
		if err := waitRemote(ctx, 200*time.Millisecond); err != nil {
			return instaMachine{}, err
		}
	}
	if op.State != "succeeded" {
		return instaMachine{}, errors.New("InstaBox lifecycle operation did not succeed")
	}
	if req.method == http.MethodDelete {
		return instaMachine{}, nil
	}
	if op.Machine != nil {
		return *op.Machine, nil
	}
	return p.machine(ctx, op.MachineID)
}

func (p *InstaBox) machine(ctx context.Context, id string) (instaMachine, error) {
	var row instaMachine
	path, err := remotePath(instaMachines+"/", id)
	if err != nil {
		return row, err
	}
	err = p.http.do(ctx, remoteRequest{method: http.MethodGet, path: path}, &row)
	return row, err
}

func (p *InstaBox) Inspect(ctx context.Context, lease Lease) (Instance, error) {
	row, err := p.machine(ctx, lease.ExternalID)
	return p.instance(lease.AccountID, row), err
}

func (p *InstaBox) Start(ctx context.Context, lease Lease) (Instance, error) {
	return p.change(ctx, lease, actionStart)
}
func (p *InstaBox) Stop(ctx context.Context, lease Lease) (Instance, error) {
	return p.change(ctx, lease, "stop")
}
func (p *InstaBox) Suspend(ctx context.Context, lease Lease) (Instance, error) {
	return p.change(ctx, lease, "suspend")
}
func (p *InstaBox) Resume(ctx context.Context, lease Lease) (Instance, error) {
	return p.change(ctx, lease, actionResume)
}

func (p *InstaBox) change(ctx context.Context, lease Lease, action string) (Instance, error) {
	path, err := remotePath(instaMachines+"/", lease.ExternalID)
	if err != nil {
		return Instance{}, err
	}
	row, err := p.machine(ctx, lease.ExternalID)
	if err != nil {
		return Instance{}, err
	}
	if action == actionStart && row.State == instaSuspended {
		action = actionResume
	}
	if instaAlreadyInState(action, row.State) {
		return p.instance(lease.AccountID, row), nil
	}
	if action == actionStart || action == actionResume {
		if err := p.starts.take(lease.AccountID, time.Now()); err != nil {
			return Instance{}, err
		}
	}
	headers := map[string]string{instaIdempotency: workspaceKey()}
	var body any
	if action == actionStart || action == actionResume {
		body = map[string]bool{instaVaultField: false}
	}
	row, err = p.operation(ctx, remoteRequest{method: http.MethodPost, path: path + "/" + action, headers: headers, body: body})
	return p.instance(lease.AccountID, row), err
}

func instaAlreadyInState(action, state string) bool {
	switch action {
	case actionStart, actionResume:
		return state == instaRunning
	case "stop":
		return state == stateStopped
	case "suspend":
		return state == instaSuspended
	default:
		return false
	}
}

func (p *InstaBox) Delete(ctx context.Context, lease Lease) error {
	path, err := remotePath(instaMachines+"/", lease.ExternalID)
	if err != nil {
		return err
	}
	headers := map[string]string{instaIdempotency: workspaceKey(), "X-Confirm-Delete": lease.ExternalID}
	_, err = p.operation(ctx, remoteRequest{method: http.MethodDelete, path: path, headers: headers})
	if errors.Is(err, v1.ErrWorkspaceNotFound) {
		return nil
	}
	return err
}

func (p *InstaBox) each(ctx context.Context, visit func(instaMachine)) error {
	cursor := ""
	for {
		var out struct {
			Machines   []instaMachine `json:"machines"`
			NextCursor string         `json:"nextCursor"`
		}
		if err := p.http.do(ctx, remoteRequest{method: http.MethodGet, path: instaMachines + "?cursor=" + url.QueryEscape(cursor)}, &out); err != nil {
			return err
		}
		for _, row := range out.Machines {
			visit(row)
		}
		if out.NextCursor == "" {
			return nil
		}
		if out.NextCursor == cursor {
			return errors.New("InstaBox repeated a pagination cursor")
		}
		cursor = out.NextCursor
	}
}

func (p *InstaBox) Discover(ctx context.Context, account string) ([]Instance, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var out []Instance
	err := p.each(ctx, func(row instaMachine) { out = append(out, p.instance(account, row)) })
	return out, err
}

func (p *InstaBox) Usage(ctx context.Context, _ string) (v1.SandboxAccountUsage, error) {
	var out struct {
		Machines  float64  `json:"machines"`
		Stored    float64  `json:"storedBytes"`
		Snapshots *float64 `json:"snapshots"`
		Org       struct {
			Tier string `json:"tier"`
		} `json:"org"`
		Cost struct {
			Amount  *float64 `json:"costUSD"`
			Running *int     `json:"running"`
			Starts  struct {
				Windows []instaStartWindow `json:"windows"`
			} `json:"starts"`
		} `json:"cost"`
		Limits struct {
			Machines  *float64 `json:"maxMachines"`
			Storage   *float64 `json:"maxStoredGiB"`
			Snapshots *float64 `json:"maxSnapshots"`
			Unlimited []string `json:"unlimited"`
		} `json:"limits"`
	}
	if err := p.http.do(ctx, remoteRequest{method: http.MethodGet, path: "/v1/usage"}, &out); err != nil {
		return v1.SandboxAccountUsage{}, err
	}
	if slices.Contains(out.Limits.Unlimited, "maxMachines") {
		out.Limits.Machines = nil
	}
	if slices.Contains(out.Limits.Unlimited, "maxStoredGiB") {
		out.Limits.Storage = nil
	}
	usage := v1.SandboxAccountUsage{Available: true, Active: out.Cost.Running, MonthlyCostUSD: out.Cost.Amount, Meters: []v1.SandboxMeter{
		{Name: "sandboxes", Unit: meterCount, Used: out.Machines, Limit: out.Limits.Machines},
		{Name: "storage", Unit: "GiB", Used: out.Stored / (1 << 30), Limit: out.Limits.Storage},
	}}
	if out.Snapshots != nil {
		if slices.Contains(out.Limits.Unlimited, "maxSnapshots") {
			out.Limits.Snapshots = nil
		}
		usage.Meters = append(usage.Meters, v1.SandboxMeter{Name: "snapshots", Unit: meterCount, Used: *out.Snapshots, Limit: out.Limits.Snapshots})
	}
	switch out.Org.Tier {
	case costFree:
		usage.Cost = costFree
	case "pro", "builder", "team", "enterprise":
		usage.Cost = costPaid
	}
	for i := range out.Cost.Starts.Windows {
		window := &out.Cost.Starts.Windows[i]
		usage.Meters = append(usage.Meters, v1.SandboxMeter{Name: "starts/" + window.Name, Unit: meterCount,
			Used: window.Used, Limit: window.Limit, ResetAt: window.ResetAt})
	}
	return usage, nil
}

type instaStartWindow struct {
	Name    string     `json:"window"`
	Used    float64    `json:"used"`
	Limit   *float64   `json:"max"`
	ResetAt *time.Time `json:"freesAt"`
}

func (p *InstaBox) Exec(ctx context.Context, lease Lease, generation string, stdin []byte, argv ...string) ([]byte, error) {
	path, err := remotePath(instaMachines+"/", lease.ExternalID)
	if err != nil {
		return nil, err
	}
	if len(argv) == 0 || (generation != "" && generation != lease.ExternalID) {
		return nil, v1.ErrInvalidWorkspace
	}
	body := map[string]any{"argv": argv, "stdin": string(stdin), "noHistory": true, "timeoutSeconds": int(remoteCommandTimeout / time.Second)}
	var out struct {
		Stdout    string `json:"stdout"`
		ExitCode  int    `json:"exitCode"`
		TimedOut  bool   `json:"timedOut"`
		Truncated bool   `json:"truncated"`
	}
	if err := p.http.do(ctx, remoteRequest{method: http.MethodPost, path: path + "/exec", body: body, timeout: remoteExecTimeout}, &out); err != nil {
		return nil, err
	}
	if out.TimedOut || out.Truncated || out.ExitCode != 0 {
		return nil, fmt.Errorf("InstaBox exec failed (exit %d)", out.ExitCode)
	}
	return []byte(out.Stdout), nil
}

func (*InstaBox) Attach(_ context.Context, lease Lease) (Endpoint, error) {
	return remoteAttach(lease)
}
