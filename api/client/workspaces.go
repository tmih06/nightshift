package client

import (
	"context"
	"net/http"

	v1 "github.com/tmih06/nightshift/api/v1"
)

const workspacesPath = "/v1/workspace-sessions"

func (c *Client) ResolveWorkspace(ctx context.Context, id string, resolution v1.WorkspaceResolution) (v1.Workspace, error) {
	return fetch[v1.Workspace](ctx, c, request{method: http.MethodPost, path: workspacesPath + "/" + esc(id) + "/resolve", body: resolution})
}

func (c *Client) ExecRemoteWorkspace(ctx context.Context, id string, argv []string) (v1.WorkspaceExecResult, error) {
	return fetch[v1.WorkspaceExecResult](ctx, c, request{method: http.MethodPost, path: workspacesPath + "/" + esc(id) + "/exec", body: v1.WorkspaceExecRequest{Argv: argv}})
}

func (c *Client) DeleteRemoteWorkspace(ctx context.Context, id string) error {
	_, err := fetch[struct{}](ctx, c, request{method: http.MethodDelete, path: workspacesPath + "/" + esc(id)})
	return err
}

func (c *Client) Workspaces(ctx context.Context) (v1.Workspaces, error) {
	return fetch[v1.Workspaces](ctx, c, request{method: http.MethodGet, path: workspacesPath})
}

func (c *Client) CreateWorkspace(ctx context.Context, spec v1.WorkspaceRequest) (v1.Workspace, error) {
	return fetch[v1.Workspace](ctx, c, request{method: http.MethodPost, path: workspacesPath, body: spec})
}

func (c *Client) Workspace(ctx context.Context, id string) (v1.Workspace, error) {
	return fetch[v1.Workspace](ctx, c, request{method: http.MethodGet, path: workspacesPath + "/" + esc(id)})
}

func (c *Client) RenameWorkspace(ctx context.Context, id, name string) (v1.Workspace, error) {
	return fetch[v1.Workspace](ctx, c, request{method: http.MethodPatch, path: workspacesPath + "/" + esc(id), body: v1.WorkspaceRename{Name: name}})
}

func (c *Client) StopWorkspace(ctx context.Context, id string) (v1.Workspace, error) {
	return fetch[v1.Workspace](ctx, c, request{method: http.MethodPost, path: workspacesPath + "/" + esc(id) + "/stop"})
}

func (c *Client) ReopenWorkspace(ctx context.Context, id string) (v1.Workspace, error) {
	return fetch[v1.Workspace](ctx, c, request{method: http.MethodPost, path: workspacesPath + "/" + esc(id) + "/reopen"})
}

func (c *Client) AttachWorkspace(ctx context.Context, id string) (v1.WorkspaceAttachment, error) {
	return fetch[v1.WorkspaceAttachment](ctx, c, request{method: http.MethodPost, path: workspacesPath + "/" + esc(id) + "/attach"})
}

func (c *Client) StartWorkspaceThread(ctx context.Context, id, prompt string) (v1.WorkspaceThread, error) {
	return fetch[v1.WorkspaceThread](ctx, c, request{method: http.MethodPost, path: workspacesPath + "/" + esc(id) + "/threads", body: v1.WorkspaceThreadRequest{Prompt: prompt}})
}
