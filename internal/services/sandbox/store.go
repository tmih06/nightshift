package sandbox

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
	_ "modernc.org/sqlite"
)

type record struct {
	ID        string
	Spec      v1.WorkspaceRequest
	CreatedAt time.Time
	Instance  Instance
	Intent    *Provision `json:",omitempty"`
}

type store struct{ db *sql.DB }

func openStore(path string) (store, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return store{}, fmt.Errorf("open workspace database: %w", err)
	}
	db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err = db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS workspace_registry (id TEXT PRIMARY KEY, payload TEXT NOT NULL);
		CREATE TABLE IF NOT EXISTS workspace_migrations (name TEXT PRIMARY KEY);
		CREATE TABLE IF NOT EXISTS workspace_setup (singleton INTEGER PRIMARY KEY CHECK(singleton = 1),
			complete BOOLEAN NOT NULL, public_origin TEXT NOT NULL);
		CREATE TABLE IF NOT EXISTS setup_snapshot_jobs (digest TEXT PRIMARY KEY, payload TEXT NOT NULL);`)
	if err != nil {
		return store{}, errors.Join(fmt.Errorf("initialize workspace database: %w", err), db.Close())
	}
	return store{db: db}, nil
}

func (s store) get(ctx context.Context, id string) (record, error) {
	item, err := s.getRecord(ctx, id)
	if err == nil && item.Intent != nil {
		return record{}, v1.ErrWorkspaceNotFound
	}
	return item, err
}

func (s store) getRecord(ctx context.Context, id string) (record, error) {
	var raw []byte
	err := s.db.QueryRowContext(ctx, "SELECT payload FROM workspace_registry WHERE id = ?", id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return record{}, v1.ErrWorkspaceNotFound
	}
	if err != nil {
		return record{}, fmt.Errorf("read workspace: %w", err)
	}
	return decodeRecord(raw)
}

func (s store) list(ctx context.Context, pending bool) (_ []record, resultErr error) {
	rows, err := s.db.QueryContext(ctx, `SELECT payload FROM workspace_registry
		WHERE (json_extract(payload, '$.Intent') IS NOT NULL) = ?`, pending)
	if err != nil {
		return nil, fmt.Errorf("list workspaces: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("close workspace rows: %w", err))
		}
	}()
	var result []record
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, fmt.Errorf("scan workspace: %w", err)
		}
		r, err := decodeRecord(raw)
		if err != nil {
			return nil, err
		}
		result = append(result, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("scan workspaces: %w", err)
	}
	return result, nil
}

func decodeRecord(raw []byte) (record, error) {
	var r record
	if err := json.Unmarshal(raw, &r); err != nil {
		return record{}, fmt.Errorf("decode workspace: %w", err)
	}
	return r, nil
}

type writer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func saveRecord(ctx context.Context, db writer, r record) error {
	raw, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("encode workspace: %w", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO workspace_registry (id, payload) VALUES (?, ?)
		ON CONFLICT(id) DO UPDATE SET payload = excluded.payload`, r.ID, string(raw)); err != nil {
		return fmt.Errorf("save workspace: %w", err)
	}
	return nil
}

func (s store) migrated(ctx context.Context) (bool, error) {
	var migrated bool
	err := s.db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM workspace_migrations WHERE name = 'legacy-pvcs')").Scan(&migrated)
	if err != nil {
		return false, fmt.Errorf("read workspace migration: %w", err)
	}
	return migrated, nil
}

func (s store) importLegacy(ctx context.Context, rows []LegacyWorkspace) (resultErr error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("start workspace migration: %w", err)
	}
	defer func() {
		if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			resultErr = errors.Join(resultErr, fmt.Errorf("roll back workspace migration: %w", err))
		}
	}()
	for i := range rows {
		ws := &rows[i]
		if err := saveRecord(ctx, tx, record{ID: ws.ID, Spec: ws.Spec, CreatedAt: ws.CreatedAt, Instance: ws.Instance}); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO workspace_migrations (name) VALUES ('legacy-pvcs')"); err != nil {
		return fmt.Errorf("mark workspace migration: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit workspace migration: %w", err)
	}
	return nil
}
