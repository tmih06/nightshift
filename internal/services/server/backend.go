package server

import (
	"context"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
)

// The server speaks only in the contract's types. What stands behind each
// interface is the services' business: the cluster in production, a fake in
// tests. A nil interface means the server does not offer that part, and says
// so in its capabilities.

// Include says which extras a fleet read gathers.
type Include struct {
	Configs   bool
	Live      bool
	Versions  bool
	Terminals bool
}

// Fleet reads the sandbox fleet.
type Fleet interface {
	Fleet(ctx context.Context, inc Include) (v1.Fleet, error)
	PodLogs(ctx context.Context, namespace, pod string, tail int) ([]string, error)
}

// Claims makes and releases claims on warm pools.
type Claims interface {
	Claim(ctx context.Context, pool string) (v1.Claim, error)
	// Claimed returns the claim, waiting up to wait for it to have a sandbox.
	Claimed(ctx context.Context, name string, wait time.Duration) (v1.Claim, error)
	DeleteClaim(ctx context.Context, name string) error
}

// Checkouts runs checkouts in the background.
type Checkouts interface {
	Start(req v1.CheckoutRequest) (v1.Checkout, error)
	Get(id string) (v1.Checkout, error)
	Follow(ctx context.Context, id string, fn func(v1.CheckoutEvent) error) error
}

// Runs hands tasks to coding agents and follows them.
type Runs interface {
	Create(req v1.RunRequest) (v1.Run, error)
	List(externalRef string) ([]v1.Run, error)
	// Watch is where a run stands, and a channel that closes when that changes.
	Watch(id string) (v1.Run, <-chan struct{}, error)
	// WatchWorkers calls fn with each worker change for parent at or after a
	// Kubernetes resourceVersion, until ctx ends or fn fails.
	WatchWorkers(ctx context.Context, parent, after string, fn func(v1.Run) error) error
	Message(id string, req v1.RunMessageRequest) (v1.RunMessage, error)
	Transcript(ctx context.Context, id string, query v1.TranscriptQuery) (v1.RunTranscript, error)
	Diff(id string, stat bool) (v1.RunDiff, error)
	// Wait blocks until any or all of ids are waiting, moving, done, or failed.
	// The caller's context carries the timeout.
	Wait(ctx context.Context, ids []string, all bool) ([]v1.Run, error)
	// Delete stops a run. keep leaves its volume, and so its transcript.
	Delete(id string, keep bool) error
}

// Roles is the user's mapping from a lead's roles to agents, models, and
// efforts. A change applies to the next spawn.
type Roles interface {
	Roles(ctx context.Context) ([]v1.Role, error)
	SetRoles(ctx context.Context, roles []v1.Role) error
}

// Sessions reads what the workers of a session committed.
type Sessions interface {
	Sessions(ctx context.Context) ([]v1.Session, error)
	// Thread is one page of the thread of a parent's workers after a cursor.
	Thread(ctx context.Context, parent, after string) (v1.SessionThread, error)
}

// WorkerLinks is the dial-out endpoint used by resident workers. The bool is
// false when the bearer token does not belong to the named worker.
type WorkerLinks interface {
	Link(ctx context.Context, worker, token string, req v1.LinkRequest) (v1.LinkResponse, bool, error)
}

// Volumes keeps what checkouts leave behind.
type Volumes interface {
	Volumes(ctx context.Context) ([]v1.Volume, error)
	DeleteVolume(ctx context.Context, name string) error
	DeleteSandbox(ctx context.Context, name string, deleteVolume bool) error
}

// ScreenQuery is what a viewer asks of a terminal's screen.
type ScreenQuery struct {
	Viewer string
	Cols   int
	Rows   int
	Resize bool
	Wait   time.Duration
	// Scroll is how many lines back from the live screen's bottom the
	// viewport sits: 0 is the live screen.
	Scroll int
}

// Terminals drives the terminals inside claimed sandboxes.
type Terminals interface {
	Terminals(ctx context.Context, pod string) ([]v1.Terminal, error)
	OpenTerminal(ctx context.Context, pod string, req v1.TerminalRequest) (v1.Terminal, error)
	CloseTerminal(ctx context.Context, pod, address string) error
	Screen(ctx context.Context, pod, address string, q ScreenQuery) (v1.Screen, error)
	Input(ctx context.Context, pod, address, viewer string, keys []v1.Key) error
}

// Accounts manages the coding-agent accounts.
type Accounts interface {
	Accounts(ctx context.Context) (v1.Accounts, error)
	StartLogin(ctx context.Context, provider, method string) (v1.Login, error)
	CompleteLogin(ctx context.Context, id string, c v1.LoginCompletion) (v1.LoginProgress, error)
	CancelLogin(ctx context.Context, id, provider string) error
	SetDisabled(ctx context.Context, name string, disabled bool) error
	Remove(ctx context.Context, name string) error
	Refresh(ctx context.Context, name string) error
	SetActive(ctx context.Context, provider, name string) error
	SetChain(ctx context.Context, provider string, names []string) error
	SetMapping(ctx context.Context, name string, in v1.CustomMappingInput) error
	RemoveMapping(ctx context.Context, name string) error
	Publish(ctx context.Context) (string, error)
	RefreshQuotas(ctx context.Context) error
}
