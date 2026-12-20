package sandbox

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	v1 "github.com/tmih06/nightshift/api/v1"
)

func (s store) SetupSnapshotJobs(ctx context.Context, digest string) (map[string]v1.SetupSnapshot, error) {
	var payload []byte
	err := s.db.QueryRowContext(ctx, "SELECT payload FROM setup_snapshot_jobs WHERE digest = ?", digest).Scan(&payload)
	jobs := make(map[string]v1.SetupSnapshot)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return jobs, nil
	case err != nil:
		return nil, fmt.Errorf("read snapshot jobs: %w", err)
	}
	if err := json.Unmarshal(payload, &jobs); err != nil {
		return nil, fmt.Errorf("decode snapshot jobs: %w", err)
	}
	return jobs, nil
}

func (s store) SaveSetupSnapshotJobs(ctx context.Context, digest string, jobs map[string]v1.SetupSnapshot) error {
	payload, err := json.Marshal(jobs)
	if err != nil {
		return fmt.Errorf("encode snapshot jobs: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO setup_snapshot_jobs VALUES (?, ?)
		ON CONFLICT(digest) DO UPDATE SET payload = excluded.payload`, digest, payload); err != nil {
		return fmt.Errorf("save snapshot jobs: %w", err)
	}
	return nil
}

func (s store) SetupSettings(ctx context.Context) (v1.SetupSettings, error) {
	var out v1.SetupSettings
	err := s.db.QueryRowContext(ctx, "SELECT complete, public_origin FROM workspace_setup WHERE singleton = 1").
		Scan(&out.Complete, &out.PublicOrigin)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return out, fmt.Errorf("read setup settings: %w", err)
	}
	return out, nil
}

func (s store) SaveSetupSettings(ctx context.Context, input v1.SetupSettings) error {
	if _, err := s.db.ExecContext(ctx, `INSERT INTO workspace_setup VALUES (1, ?, ?)
		ON CONFLICT(singleton) DO UPDATE SET complete = excluded.complete, public_origin = excluded.public_origin`,
		input.Complete, input.PublicOrigin); err != nil {
		return fmt.Errorf("save setup settings: %w", err)
	}
	return nil
}
