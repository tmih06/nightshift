package sandbox

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	v1 "github.com/tmih06/nightshift/api/v1"
)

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
