package v1

import (
	"errors"
	"time"
)

var (
	ErrInvalidWorkspace  = errors.New("invalid workspace session")
	ErrWorkspaceNotFound = errors.New("workspace session not found")
	ErrWorkspaceStopping = errors.New("workspace session is still stopping")
	ErrWorkspaceNotReady = errors.New("workspace sandbox is not ready")
	ErrSandboxCapacity   = errors.New("sandbox account cannot allocate a workspace")
)

type WorkspaceRequest struct {
	Name             string `json:"name"`
	Repo             string `json:"repo"`
	Ref              string `json:"ref"`
	Size             string `json:"size"`
	Agent            string `json:"agent"`
	Model            string `json:"model"`
	SandboxAccountID string `json:"sandboxAccountId,omitempty"`
	AIAccountID      string `json:"aiAccountId,omitempty"`
	Standby          bool   `json:"standby,omitempty"`
}

type WorkspaceResolution struct {
	Action     string `json:"action"`
	ExternalID string `json:"externalId,omitempty"`
}

type WorkspaceExecRequest struct {
	Argv []string `json:"argv"`
}

type WorkspaceExecResult struct {
	Stdout string `json:"stdout"`
}

type WorkspaceSize struct {
	Name   string `json:"name"`
	CPU    string `json:"cpu"`
	Memory string `json:"memory"`
}

type Workspace struct {
	ID               string           `json:"id"`
	Spec             WorkspaceRequest `json:"spec"`
	Resources        WorkspaceSize    `json:"resources"`
	Status           string           `json:"status"`
	CreatedAt        time.Time        `json:"createdAt"`
	SandboxProvider  string           `json:"sandboxProvider,omitempty"`
	SandboxAccountID string           `json:"sandboxAccountId,omitempty"`
	SandboxDecision  string           `json:"sandboxDecision,omitempty"`
}

type Workspaces struct {
	Sessions []Workspace     `json:"sessions"`
	Sizes    []WorkspaceSize `json:"sizes"`
}

type WorkspaceRename struct {
	Name string `json:"name"`
}

type WorkspaceAttachment struct {
	URL string `json:"url"`
}

type WorkspaceThreadRequest struct {
	Prompt string `json:"prompt"`
}

type WorkspaceThread struct {
	ID string `json:"id"`
}
