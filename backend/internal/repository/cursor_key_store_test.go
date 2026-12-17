package repository

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/MACOS-DO/sub4api/internal/pkg/cursorkeys"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

func TestCursorKeyStoreTransactionAndSnapshot(t *testing.T) {
	db, mock := newSQLMock(t)
	repo := &accountRepository{sql: db}
	key := cursorkeys.Config{Key: "test-secret", RequestsPerMinute: 100, MaxConcurrency: 3}
	id := key.ID()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ctx := context.Background()
	lock := func(state string) {
		mock.ExpectBegin()
		mock.ExpectExec("INSERT INTO cursor_key_windows").WithArgs(id).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectQuery("SELECT state FROM cursor_key_windows WHERE key_hash = \\$1 FOR UPDATE").
			WithArgs(id).WillReturnRows(sqlmock.NewRows([]string{"state", "clock_timestamp"}).AddRow(state, now))
	}

	lock("{}")
	mock.ExpectExec("UPDATE cursor_key_windows SET state").WithArgs(id, `{"exhausted":true}`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	require.NoError(t, repo.UpdateCursorKey(ctx, id, func(w *cursorkeys.Window, dbNow time.Time) bool {
		require.Equal(t, now, dbNow)
		w.Exhausted = true
		return true
	}))
	mock.ExpectQuery("SELECT key_hash, state, statement_timestamp").WithArgs(pq.Array([]string{id})).
		WillReturnRows(sqlmock.NewRows([]string{"key_hash", "state", "now"}).AddRow(id, `{"exhausted":true}`, now))
	rows, dbNow, err := repo.ReadCursorKeys(ctx, []string{id})
	require.NoError(t, err)
	require.Equal(t, "disabled", key.StatusAt(rows[id], dbNow).State)

	lock(`{"exhausted":true}`)
	mock.ExpectCommit() // already disabled: no write or upstream allocation
	_, _, err = cursorkeys.Acquire(ctx, repo, 1, []cursorkeys.Config{key}, time.Minute)
	require.ErrorIs(t, err, cursorkeys.ErrExhausted)
	lock(`{"leases":[]}`)
	mock.ExpectRollback() // corrupt state must not silently reopen a credential
	_, _, err = cursorkeys.Acquire(ctx, repo, 1, []cursorkeys.Config{key}, time.Minute)
	require.Error(t, err)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestCursorKeyStoredRowAttributionDoesNotGuessLegacyOwners(t *testing.T) {
	db, mock := newSQLMock(t)
	repo := &accountRepository{sql: db}
	key := cursorkeys.Config{Key: "credential-one", RequestsPerMinute: 3, MaxConcurrency: 2}
	other := cursorkeys.Config{Key: "credential-two", RequestsPerMinute: 3, MaxConcurrency: 2}
	ids := []string{key.ID(), other.ID()}
	now := time.Unix(1700000000, 0)
	ms, until := now.UnixMilli(), now.Add(2*time.Minute).UnixMilli()
	// One legacy start/lease and one from each account. 11 must not match 1.
	raw := fmt.Sprintf(`{"starts":[%[1]d,%[1]d,%[1]d],"account_starts":{"1":[%[1]d],"11":[%[1]d]},"leases":{"legacy":%[2]d,"11:uuid":%[2]d}}`, ms, until)
	mock.ExpectQuery("SELECT key_hash, state, statement_timestamp").WithArgs(pq.Array(ids)).
		WillReturnRows(sqlmock.NewRows([]string{"key_hash", "state", "now"}).
			AddRow(other.ID(), `{"exhausted":true}`, now).AddRow(key.ID(), raw, now))
	windows, at, err := repo.ReadCursorKeys(t.Context(), ids)
	require.NoError(t, err)
	w := windows[key.ID()]
	first, second := key.AccountStatusAt(w, at, 1), key.AccountStatusAt(w, at, 11)
	require.Equal(t, cursorkeys.Counts{RequestsLastMin: 1}, first.Counts)
	require.Equal(t, cursorkeys.Counts{RequestsLastMin: 1, ActiveConcurrency: 1}, second.Counts)
	require.Equal(t, &cursorkeys.Counts{RequestsLastMin: 3, ActiveConcurrency: 2}, first.KeyTotals)
	require.Equal(t, "cooling", first.State)
	require.Equal(t, "disabled", other.AccountStatusAt(windows[other.ID()], at, 1).State)
	expired := key.AccountStatusAt(w, at.Add(time.Minute), 11)
	require.Zero(t, expired.RequestsLastMin)
	require.Equal(t, 1, expired.ActiveConcurrency)
	require.Equal(t, "busy", expired.State)
	require.NoError(t, mock.ExpectationsWereMet())
}
