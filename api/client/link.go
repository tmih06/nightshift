package client

import (
	"context"
	"net/http"
	"net/url"

	v1 "github.com/tmih06/nightshift/api/v1"
)

// DoLink exchanges durable worker events and inbox messages with Nightshift.
// The worker token is separate from the frontend API token.
func (c *Client) DoLink(ctx context.Context, worker, token string, req v1.LinkRequest) (v1.LinkResponse, error) {
	path := "/v1/link/" + url.PathEscape(worker)
	return fetch[v1.LinkResponse](ctx, c, request{
		method: http.MethodPost, path: path, body: req, bearer: token,
	})
}
