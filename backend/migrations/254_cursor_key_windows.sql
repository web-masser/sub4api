-- Independent of editable account credentials. Even a stale form, a duplicate
-- account or a gateway restart must not re-enable an exhausted credential.
CREATE TABLE IF NOT EXISTS cursor_key_windows (
    key_hash TEXT PRIMARY KEY,
    state JSONB NOT NULL DEFAULT '{}'
);
