package service

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
	"github.com/MACOS-DO/sub4api/internal/pkg/cursorkeys"
	infraerrors "github.com/MACOS-DO/sub4api/internal/pkg/errors"
	"github.com/gin-gonic/gin"
)

var errCursorBearerUnsupported = errors.New("Cursor API keys are only available to the Cursor Cloud adapter")

// Validate on save and again before transmission: imported or legacy rows must
// not bypass the API-key-only and fixed-origin constraints.
func validateCursorAccount(platform, typ string, credentials map[string]any) error {
	_, err := validatedCursorKeys(platform, typ, credentials)
	return err
}

func validatedCursorKeys(platform, typ string, credentials map[string]any) ([]cursorkeys.Config, error) {
	if platform != PlatformCursor {
		if _, exists := credentials[cursorAPIKeysField]; exists {
			return nil, infraerrors.BadRequest("NOT_CURSOR_ACCOUNT", "A Cursor key pool is only valid on a Cursor account")
		}
		return nil, nil
	}
	if typ != AccountTypeAPIKey {
		return nil, infraerrors.BadRequest("CURSOR_INVALID_KEY", "Cursor Cloud Agents requires an API key account")
	}
	if value, ok := credentials["base_url"]; ok {
		base, ok := value.(string)
		base = strings.TrimRight(strings.TrimSpace(base), "/")
		if !ok || (base != "" && base != cursorcloud.BaseURL && base != cursorcloud.BaseURL+"/v1") {
			return nil, infraerrors.BadRequest("CURSOR_INVALID_BASE_URL", "Cursor accounts only support https://api.cursor.com")
		}
	}
	return cursorKeyConfigs(credentials)
}

func cursorAccountClient(account *Account, upstream HTTPUpstream, validateURL func(string) (string, error)) (*cursorcloud.Client, error) {
	if account == nil {
		return nil, errors.New("Cursor account transport is unavailable")
	}
	keys, err := CursorKeysForEdit(account)
	if err != nil {
		return nil, err
	}
	return cursorAccountClientWithKey(account, upstream, validateURL, keys[0].Key)
}

func cursorAccountClientWithKey(account *Account, upstream HTTPUpstream, validateURL func(string) (string, error), key string) (*cursorcloud.Client, error) {
	if account == nil || account.Platform != PlatformCursor || upstream == nil || validateURL == nil {
		return nil, errors.New("Cursor account transport is unavailable")
	}
	if _, err := validateURL(cursorcloud.BaseURL); err != nil {
		return nil, errors.New("Cursor upstream is not allowed by URL policy")
	}
	proxy := upstreamModelsProxyURL(account)
	return cursorcloud.NewClient(func(req *http.Request) (*http.Response, error) {
		return upstream.Do(req.WithContext(WithHTTPUpstreamRedirectsDisabled(req.Context())), proxy, account.ID, account.Concurrency)
	}, key)
}

func (s *AccountTestService) testCursorConnection(c *gin.Context, account *Account) error {
	// A credential check must never create a durable (billable) agent run.
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("X-Accel-Buffering", "no")
	client, err := cursorAccountClient(account, s.httpUpstream, s.validateUpstreamBaseURL)
	if err != nil {
		return s.sendErrorAndEnd(c, err.Error())
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 15*time.Second)
	defer cancel()
	s.sendEvent(c, TestEvent{Type: "test_start", Model: "Cursor API key"})
	if err = client.CheckKey(ctx); err != nil {
		return s.sendErrorAndEnd(c, err.Error())
	}
	s.sendEvent(c, TestEvent{Type: "content", Text: "Cursor API key verified via GET /v1/me (no agent run created)."})
	s.sendEvent(c, TestEvent{Type: "test_complete", Success: true})
	return nil
}

func (s *AccountTestService) cursorCatalog(ctx context.Context, account *Account) (*UpstreamModelCatalog, error) {
	c, err := cursorAccountClient(account, s.httpUpstream, s.validateUpstreamBaseURL)
	if err != nil {
		return nil, newUpstreamModelSyncConfigError(err.Error(), nil)
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	list, err := c.Models(ctx)
	if err != nil {
		return nil, newUpstreamModelSyncUpstreamError("Failed to read Cursor model list", err)
	}
	var ids []string
	for _, m := range list.Items {
		if strings.TrimSpace(m.ID) != "" {
			ids = append(ids, m.ID)
			ids = append(ids, m.Aliases...)
		}
	}
	if len(ids) == 0 {
		return nil, newUpstreamModelSyncUpstreamError("Cursor returned no supported models", nil)
	}
	// No model price or token limit is implied by a listing entry or alias.
	return &UpstreamModelCatalog{Models: dedupeAndSortModelIDs(ids), DiscoverySource: "upstream"}, nil
}

// CursorPublicModelIDs is the admin view of a saved account, not a live
// upstream probe. Mapping targets and wildcard patterns are not public IDs.
func (a *Account) CursorPublicModelIDs() []string {
	if a == nil || a.Platform != PlatformCursor || a.Type != AccountTypeAPIKey {
		return nil
	}
	mapping := a.GetModelMapping()
	ids := make([]string, 0, len(mapping))
	for id := range mapping {
		if strings.TrimSpace(id) != "" && !strings.Contains(id, "*") {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 && (len(mapping) == 0 || a.IsModelSupported(cursorcloud.DefaultModel)) {
		return []string{cursorcloud.DefaultModel}
	}
	return dedupeAndSortModelIDs(ids)
}
