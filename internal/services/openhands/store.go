// Package openhands adapts the OpenHands Agent Server API onto Nightshift's
// sandbox fleet. Its HTTP face routes server-global state to one control
// sandbox and each conversation to the sandbox that owns it.
package openhands

import "context"

// Sandbox is one running Agent Server pod behind the facade.
type Sandbox struct {
	Claim           string
	Pod             string
	IP              string
	ConversationIDs []string
	Control         bool
}

// Store is the sandbox control plane the facade needs. The production
// implementation uses Kubernetes claims; tests use a fake.
type Store interface {
	// Control returns the running control sandbox, claiming one if needed.
	Control(ctx context.Context) (Sandbox, error)
	// EnsureConversation returns the sandbox for id, claiming one if needed.
	// created is true when this call made the claim.
	EnsureConversation(ctx context.Context, id string) (sandbox Sandbox, created bool, err error)
	// Lookup returns the sandbox that owns id.
	Lookup(ctx context.Context, id string) (Sandbox, bool, error)
	// List returns every conversation sandbox, not the control sandbox.
	List(ctx context.Context) ([]Sandbox, error)
	// CopyState copies Agent Server user state (settings, secrets and profiles)
	// from one sandbox to another.
	CopyState(ctx context.Context, from, to Sandbox) error
	// Associate records that the claim's sandbox also owns id.
	Associate(ctx context.Context, claim, id string) error
	// RemoveConversation forgets id and returns how many conversations remain.
	RemoveConversation(ctx context.Context, claim, id string) (remaining int, err error)
	// Delete removes the claim and, through its shutdown policy, its sandbox.
	Delete(ctx context.Context, claim string) error
}
