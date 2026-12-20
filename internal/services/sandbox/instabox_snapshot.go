package sandbox

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
)

const instaSnapshotPrefix = "nightshift-runtime-v1-"
const instaSnapshotDescription = "Nightshift runtime base v1 (root only)"

var runtimeSnapshotDigest = regexp.MustCompile(`^[a-f0-9]{64}$`)

type instaSnapshot struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Status      string `json:"status"`
	Visibility  string `json:"visibility"`
	DataBytes   *int64 `json:"dataSizeBytes"`
}

func (p *InstaBox) runtimeSnapshot(ctx context.Context) string {
	if !runtimeSnapshotDigest.MatchString(p.bundleDigest) {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var out struct {
		Snapshots []instaSnapshot `json:"snapshots"`
	}
	if err := p.http.do(ctx, remoteRequest{method: http.MethodGet, path: "/v1/snapshots"}, &out); err != nil {
		return ""
	}
	name := instaSnapshotPrefix + p.bundleDigest
	var id string
	for _, row := range out.Snapshots {
		if row.Name == name && row.Status == "ready" && row.Description == instaSnapshotDescription &&
			row.DataBytes == nil && (row.Visibility == "" || row.Visibility == "private") && remoteName.MatchString(row.ID) {
			if id != "" {
				return ""
			}
			id = row.ID
		}
	}
	return id
}

func (p *InstaBox) createFromSnapshot(ctx context.Context, req Provision) (instaMachine, error) {
	body := map[string]any{"name": req.IdempotencyKey, "snapshotId": req.SnapshotID, "failFast": true, instaVaultField: false}
	return p.operation(ctx, remoteRequest{method: http.MethodPost, path: instaMachines, body: body,
		headers: map[string]string{instaIdempotency: req.IdempotencyKey + "-snapshot"}})
}

func snapshotCreateRejected(err error) bool {
	var rejected instaOperationRejected
	if !errors.As(err, &rejected) {
		return false
	}
	if errors.Is(err, v1.ErrWorkspaceNotFound) {
		return true
	}
	var status remoteStatus
	return errors.As(err, &status) && status.code == http.StatusBadRequest
}
