package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorkeys"
	"github.com/lib/pq"
)

var _ cursorkeys.Store = (*accountRepository)(nil)

func (r *accountRepository) UpdateCursorKey(ctx context.Context, id string, edit func(*cursorkeys.Window, time.Time) bool) error {
	db, ok := r.sql.(*sql.DB)
	if !ok {
		return errors.New("Cursor key store requires a database connection")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.ExecContext(ctx, `INSERT INTO cursor_key_windows(key_hash) VALUES ($1) ON CONFLICT DO NOTHING`, id); err != nil {
		return err
	}
	var raw []byte
	var now time.Time
	// Sample the window clock after acquiring the lock, not before waiting for
	// another replica. Starts must be appended in chronological order.
	if err = tx.QueryRowContext(ctx, `WITH locked AS MATERIALIZED (
		SELECT state FROM cursor_key_windows WHERE key_hash = $1 FOR UPDATE
	) SELECT state, clock_timestamp() FROM locked`, id).Scan(&raw, &now); err != nil {
		return err
	}
	var w cursorkeys.Window
	if err = json.Unmarshal(raw, &w); err != nil {
		return err
	}
	if edit(&w, now) {
		buf, err := json.Marshal(w)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE cursor_key_windows SET state = $2::jsonb WHERE key_hash = $1`, id, string(buf)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (r *accountRepository) ReadCursorKeys(ctx context.Context, ids []string) (map[string]cursorkeys.Window, time.Time, error) {
	rows, err := r.sql.QueryContext(ctx, `SELECT key_hash, state, statement_timestamp() FROM cursor_key_windows WHERE key_hash = ANY($1)`, pq.Array(ids))
	if err != nil {
		return nil, time.Time{}, err
	}
	defer rows.Close()
	out := make(map[string]cursorkeys.Window)
	now := time.Now() // no rows means no active windows or deadlines
	for rows.Next() {
		var id string
		var raw []byte
		var w cursorkeys.Window
		if err := rows.Scan(&id, &raw, &now); err != nil {
			return nil, now, err
		}
		if err := json.Unmarshal(raw, &w); err != nil {
			return nil, now, err
		}
		out[id] = w
	}
	return out, now, rows.Err()
}
