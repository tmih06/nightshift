package v1

import (
	"errors"
	"time"
)

// SnapshotPool is the one warm pool every sandbox comes from: the
// snapshot machine carries every agent CLI, picked inside the sandbox.
const SnapshotPool = "snapshot-pool"

// Snapshot suggestion states, the values of SnapshotSuggestion.Status.
const (
	SuggestionPending   = "pending"
	SuggestionApproved  = "approved"
	SuggestionDismissed = "dismissed"
	SuggestionApplied   = "applied"
)

// SnapshotSuggestion is one agent's request to bake a tool into the next
// snapshot build. It carries no credential.
type SnapshotSuggestion struct {
	ID        string    `json:"id"`
	Tool      string    `json:"tool"`
	Reason    string    `json:"reason,omitempty"`
	By        string    `json:"by,omitempty"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"createdAt"`
}

// SnapshotAgent is one agent the snapshot can carry, as the catalogue
// names it, with the models its CLI offers.
type SnapshotAgent struct {
	Name   string          `json:"name"`
	Label  string          `json:"label"`
	Models []SnapshotModel `json:"models,omitempty"`
}

// SnapshotModel is one model an agent's CLI offers.
type SnapshotModel struct {
	ID    string `json:"id"`
	Label string `json:"label,omitempty"`
}

// SnapshotState is the current snapshot build, its suggestion queue, and
// the agent selection the next build carries: GET /v1/snapshot. Agents
// is the saved selection (empty means every available agent);
// AvailableAgents lists what can be chosen.
type SnapshotState struct {
	Image           string               `json:"image,omitempty"`
	Hash            string               `json:"hash,omitempty"`
	BuiltAt         time.Time            `json:"builtAt,omitzero"`
	Suggestions     []SnapshotSuggestion `json:"suggestions"`
	Agents          []string             `json:"agents,omitempty"`
	AvailableAgents []SnapshotAgent      `json:"availableAgents,omitempty"`
}

// SuggestionRequest is POST /v1/snapshot/suggestions.
type SuggestionRequest struct {
	Tool   string `json:"tool"`
	Reason string `json:"reason,omitempty"`
}

// SuggestionDecide is POST /v1/snapshot/suggestions/{id}/decide.
type SuggestionDecide struct {
	// Action is "approve" or "dismiss".
	Action string `json:"action"`
}

// SelectionRequest is POST /v1/snapshot/selection: the agents the next
// snapshot build carries. An empty list means every available agent.
type SelectionRequest struct {
	Agents []string `json:"agents"`
}

// BuildRegistration is POST /v1/snapshot/builds, sent by the builder.
type BuildRegistration struct {
	Image   string    `json:"image"`
	Hash    string    `json:"hash"`
	BuiltAt time.Time `json:"builtAt"`
}

var (
	ErrInvalidSuggestion  = errors.New("invalid snapshot suggestion")
	ErrSuggestionNotFound = errors.New("snapshot suggestion not found")
	ErrInvalidSelection   = errors.New("invalid snapshot selection")
)
