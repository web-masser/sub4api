package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sync"
	"time"
)

const modelTraceBankSettingKey = "codex_modeltrace_bank_v1"
const modelTraceCommitEndpoint = "https://api.github.com/repos/xqy2006/ModelTrace/git/ref/heads/main"
const modelTraceRawEndpoint = "https://raw.githubusercontent.com/xqy2006/ModelTrace/"

// A V6 bank is several MB. Bound the whole update, not each source request
// to the old 20-second limit that cut off a valid download on slower links.
const modelTraceRefreshTimeout = 2 * time.Minute

var (
	ErrModelTraceFingerprintSourceUnavailable  = errors.New("ModelTrace fingerprint source unavailable")
	ErrModelTraceFingerprintSourceIncompatible = errors.New("ModelTrace fingerprint source incompatible")
)

var modelTraceCommitPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
var modelTraceUpdateMu sync.Mutex

type modelTraceSavedBank struct {
	Commit string          `json:"commit"`
	Data   json.RawMessage `json:"data"`
}

func (s *SettingService) LoadModelTraceBank(ctx context.Context) error {
	if s == nil || s.settingRepo == nil {
		return ErrSettingNotFound
	}
	// A cold V6 restore can take longer than a refresh. Publish these in order
	// so an old persisted snapshot cannot overwrite a newly checked bank.
	modelTraceUpdateMu.Lock()
	defer modelTraceUpdateMu.Unlock()
	raw, err := s.settingRepo.GetValue(ctx, modelTraceBankSettingKey)
	if err != nil {
		return err
	}
	var saved modelTraceSavedBank
	if err := json.Unmarshal([]byte(raw), &saved); err != nil {
		return err
	}
	if !modelTraceCommitPattern.MatchString(saved.Commit) {
		return errors.New("invalid saved fingerprint commit")
	}
	bank, err := parseModelTraceBank(saved.Data)
	if err != nil {
		return err
	}
	modelTraceActive.Store(&modelTraceVersion{bank: bank, commit: saved.Commit})
	return nil
}

func (s *SettingService) RefreshModelTraceBank(ctx context.Context) (string, error) {
	if s == nil || s.settingRepo == nil {
		return "", ErrSettingNotFound
	}
	ctx, cancel := context.WithTimeout(ctx, modelTraceRefreshTimeout)
	defer cancel()
	modelTraceUpdateMu.Lock()
	defer modelTraceUpdateMu.Unlock()
	return s.refreshModelTraceBank(ctx, modelTraceCommitEndpoint, modelTraceRawEndpoint, http.DefaultClient)
}

func (s *SettingService) refreshModelTraceBank(ctx context.Context, commitEndpoint, rawEndpoint string, client *http.Client) (string, error) {
	fetch := func(url string) ([]byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, fmt.Errorf("%w: create source request: %w", ErrModelTraceFingerprintSourceUnavailable, err)
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		response, err := client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("%w: fetch source: %w", ErrModelTraceFingerprintSourceUnavailable, err)
		}
		defer func() { _ = response.Body.Close() }()
		if response.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("%w: fingerprint source HTTP %d", ErrModelTraceFingerprintSourceUnavailable, response.StatusCode)
		}
		data, err := io.ReadAll(io.LimitReader(response.Body, 4<<20))
		if err != nil {
			return nil, fmt.Errorf("%w: read source response: %w", ErrModelTraceFingerprintSourceUnavailable, err)
		}
		if len(data) >= 4<<20 {
			return nil, fmt.Errorf("%w: fingerprint source exceeds limit", ErrModelTraceFingerprintSourceUnavailable)
		}
		return data, nil
	}
	metadata, err := fetch(commitEndpoint)
	if err != nil {
		return "", err
	}
	// Fetch only the branch ref, not the full commit and its file patches.
	var ref struct {
		Ref    string `json:"ref"`
		Object struct {
			Type string `json:"type"`
			SHA  string `json:"sha"`
		} `json:"object"`
	}
	if err := json.Unmarshal(metadata, &ref); err != nil {
		return "", fmt.Errorf("%w: decode commit metadata: %w", ErrModelTraceFingerprintSourceIncompatible, err)
	}
	commit := ref.Object
	if ref.Ref != "refs/heads/main" || commit.Type != "commit" || !modelTraceCommitPattern.MatchString(commit.SHA) {
		return "", fmt.Errorf("%w: invalid fingerprint source commit", ErrModelTraceFingerprintSourceIncompatible)
	}
	current, err := currentModelTraceBank()
	if err == nil && current.commit == commit.SHA {
		return current.commit, nil
	}
	data, err := fetch(rawEndpoint + commit.SHA + "/data/unified_bank.json")
	if err != nil {
		return "", err
	}
	bank, err := parseModelTraceBank(data)
	if err != nil {
		return "", fmt.Errorf("%w: parse fingerprint bank: %w", ErrModelTraceFingerprintSourceIncompatible, err)
	}
	// V6 parsing includes a scoring preflight. If the request was cancelled
	// while it ran, leave both the stored and active versions intact.
	if err := ctx.Err(); err != nil {
		return "", err
	}
	saved, err := json.Marshal(modelTraceSavedBank{Commit: commit.SHA, Data: data})
	if err != nil {
		return "", err
	}
	if err := s.settingRepo.Set(ctx, modelTraceBankSettingKey, string(saved)); err != nil {
		return "", err
	}
	modelTraceActive.Store(&modelTraceVersion{bank: bank, commit: commit.SHA})
	return commit.SHA, nil
}
