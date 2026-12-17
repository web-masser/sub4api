package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorkeys"
	infraerrors "github.com/MACOS-DO/sub4api/internal/pkg/errors"
)

const cursorAPIKeysField = "cursor_api_keys"

func cursorKeyConfigs(credentials map[string]any) ([]cursorkeys.Config, error) {
	defaults := cursorkeys.Config{MaxConcurrency: cursorkeys.DefaultConcurrency, RequestsPerMinute: cursorkeys.DefaultRPM}
	raw, pool := credentials[cursorAPIKeysField]
	if !pool {
		key, _ := credentials["api_key"].(string)
		if !cursorkeys.ValidKey(key) {
			return nil, infraerrors.BadRequest("CURSOR_INVALID_KEY", "Cursor requires a valid API key")
		}
		defaults.Key = strings.TrimSpace(key)
		return []cursorkeys.Config{defaults}, nil
	}
	data, err := json.Marshal(raw)
	var rows []json.RawMessage
	if err != nil || json.Unmarshal(data, &rows) != nil || len(rows) == 0 || len(rows) > cursorkeys.MaxKeys {
		return nil, infraerrors.BadRequest("CURSOR_INVALID_KEYS", "Provide between 1 and 64 Cursor keys")
	}
	configs := make([]cursorkeys.Config, 0, len(rows))
	seen := make(map[string]bool, len(rows))
	for _, row := range rows {
		cfg := defaults
		if json.Unmarshal(row, &cfg) != nil || !cursorkeys.ValidKey(cfg.Key) ||
			cfg.MaxConcurrency < 1 || cfg.MaxConcurrency > 1000 || cfg.RequestsPerMinute < 1 || cfg.RequestsPerMinute > 10000 {
			return nil, infraerrors.BadRequest("CURSOR_INVALID_KEYS", "Each Cursor key needs a valid credential, 1–1000 in-flight slots and 1–10000 requests/minute")
		}
		cfg.Key = strings.TrimSpace(cfg.Key)
		if seen[cfg.Key] {
			return nil, infraerrors.BadRequest("CURSOR_DUPLICATE_KEY", "Duplicate Cursor key")
		}
		seen[cfg.Key] = true
		configs = append(configs, cfg)
	}
	return configs, nil
}

// Called only on owned save payloads, never while reading a scheduler snapshot.
func prepareCursorCredentials(platform, typ string, creds map[string]any) error {
	configs, err := validatedCursorKeys(platform, typ, creds)
	if err != nil {
		return err
	}
	if _, pool := creds[cursorAPIKeysField]; platform == PlatformCursor && pool {
		creds["api_key"] = configs[0].Key // existing read-only probes use the primary key
		creds[cursorAPIKeysField] = configs
	}
	return nil
}

func mergeCursorCredentials(existing, incoming map[string]any) (map[string]any, error) {
	if existing[cursorAPIKeysField] != nil && incoming[cursorAPIKeysField] == nil {
		primary, _ := existing["api_key"].(string)
		if key, present := incoming["api_key"]; present && key != primary {
			return nil, infraerrors.BadRequest("CURSOR_EDIT_POOL", "Edit the Cursor key pool to replace a key")
		}
	}
	return MergePreservingSensitiveCreds(existing, incoming), nil
}

// CursorKeysForEdit is for the separately authorized credential-read endpoint.
// Ordinary account details, list responses and usage polling must remain secret-free.
func CursorKeysForEdit(a *Account) ([]cursorkeys.Config, error) {
	if a == nil || a.Platform != PlatformCursor || a.Type != AccountTypeAPIKey {
		return nil, infraerrors.BadRequest("NOT_CURSOR_ACCOUNT", "Not a Cursor API key account")
	}
	return validatedCursorKeys(a.Platform, a.Type, a.Credentials)
}

// CursorKeyStatusReader does not expose credentials or consult Cursor. A page
// of accounts shares a single local database read.
type CursorKeyStatusReader interface {
	CursorKeyStatuses(context.Context, []*Account) (map[int64][]cursorkeys.Status, error)
}

func (s *adminServiceImpl) CursorKeyStatuses(ctx context.Context, accounts []*Account) (map[int64][]cursorkeys.Status, error) {
	store, ok := s.accountRepo.(cursorkeys.Store)
	if !ok {
		return nil, errors.New("Cursor key store unavailable")
	}
	out := make(map[int64][]cursorkeys.Status)
	configs := make(map[int64][]cursorkeys.Config)
	var ids []string
	for _, a := range accounts {
		if a == nil || a.Platform != PlatformCursor || a.Type != AccountTypeAPIKey {
			continue
		}
		keys, err := cursorKeyConfigs(a.Credentials)
		if err != nil {
			continue // malformed legacy row must not hide all other accounts' keys
		}
		configs[a.ID] = keys
		for _, key := range keys {
			ids = append(ids, key.ID())
		}
	}
	if len(ids) == 0 {
		return out, nil
	}
	windows, now, err := store.ReadCursorKeys(ctx, ids)
	if err != nil {
		return nil, err
	}
	for accountID, keys := range configs {
		for _, key := range keys {
			out[accountID] = append(out[accountID], key.AccountStatusAt(windows[key.ID()], now, accountID))
		}
	}
	return out, nil
}
