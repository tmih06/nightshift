package sandbox

import (
	"context"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
)

type Capabilities struct {
	Suspend        bool
	PrivateAttach  bool
	EnforcedEgress bool
}

type Lease struct {
	Provider     string
	AccountID    string
	ExternalID   string
	State        string
	ExpiresAt    *time.Time
	Persistence  string
	Capabilities Capabilities
	Tunnel       bool
}

type Provision struct {
	AccountID      string
	IdempotencyKey string
	Spec           v1.WorkspaceRequest
}

type Instance struct {
	Lease     Lease
	Resources v1.WorkspaceSize
}

type Endpoint struct {
	Address    string
	Generation string
}

type LegacyWorkspace struct {
	ID        string
	Spec      v1.WorkspaceRequest
	CreatedAt time.Time
	Instance  Instance
}

// Provider owns sandbox operations. An idempotency key identifies the same
// allocation on repeated calls to Create for a given account.
type Provider interface {
	Kind() string
	Capabilities() Capabilities
	Create(context.Context, Provision) (Instance, error)
	Inspect(context.Context, Lease) (Instance, error)
	Start(context.Context, Lease) (Instance, error)
	Stop(context.Context, Lease) (Instance, error)
	Suspend(context.Context, Lease) (Instance, error)
	Resume(context.Context, Lease) (Instance, error)
	Delete(context.Context, Lease) error
	Discover(context.Context, string) ([]Instance, error)
	Exec(context.Context, Lease, string, []byte, ...string) ([]byte, error)
	Attach(context.Context, Lease) (Endpoint, error)
	Usage(context.Context, string) (v1.SandboxAccountUsage, error)
}
