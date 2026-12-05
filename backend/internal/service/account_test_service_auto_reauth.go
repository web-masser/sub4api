package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/openai"
)

const autoReauthEnableProbeTimeout = 15 * time.Second

// ProbeOpenAIOAuth401 performs one background request after the per-account
// auto-reauth switch is enabled. Only an upstream HTTP 401 can start the
// existing reauthorization flow; successful and unrelated responses are
// ignored.
func (s *AccountTestService) ProbeOpenAIOAuth401(ctx context.Context, accountID int64) {
	if s == nil || s.accountRepo == nil || s.httpUpstream == nil || s.autoReauth == nil || accountID <= 0 {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), autoReauthEnableProbeTimeout)
	defer cancel()

	account, err := s.accountRepo.GetByID(probeCtx, accountID)
	if err != nil || account == nil {
		slog.Warn("auto_reauth_enable_probe_load_account_failed", "account_id", accountID, "error", err)
		return
	}
	if account.Platform != PlatformOpenAI || !account.IsOAuth() || !autoReauthEnabled(account) {
		return
	}

	credentialAccount := account
	if account.IsShadow() {
		credentialAccount, err = resolveCredentialAccount(probeCtx, s.accountRepo, account)
		if err != nil || credentialAccount == nil || !autoReauthEnabled(credentialAccount) {
			s.setAutoReauthProbeStatus(probeCtx, accountID, AutoReauthStatusCheckFailed)
			return
		}
	}
	// Do not skip an account that has already lost its cached access token.
	// The probe deliberately sends the empty bearer token upstream; a 401 then
	// enters the same full reauthorization flow as an expired access token.
	// Full reauthorization uses the pickup configuration, not the old token.

	req, err := s.newOpenAIAutoReauthProbeRequest(probeCtx, credentialAccount)
	if err != nil {
		slog.Warn("auto_reauth_enable_probe_build_request_failed", "account_id", accountID, "error", err)
		s.setAutoReauthProbeStatus(probeCtx, accountID, AutoReauthStatusCheckFailed)
		return
	}

	proxyURL := ""
	if credentialAccount.ProxyID != nil && credentialAccount.Proxy != nil {
		proxyURL = credentialAccount.Proxy.URL()
	}
	var resp *http.Response
	if s.tlsFPProfileService != nil {
		resp, err = s.httpUpstream.DoWithTLS(
			req,
			proxyURL,
			credentialAccount.ID,
			credentialAccount.Concurrency,
			s.tlsFPProfileService.ResolveTLSProfile(credentialAccount),
		)
	} else {
		resp, err = s.httpUpstream.DoWithTLS(req, proxyURL, credentialAccount.ID, credentialAccount.Concurrency, nil)
	}
	if err != nil {
		slog.Warn("auto_reauth_enable_probe_request_failed", "account_id", accountID, "error", err)
		s.setAutoReauthProbeStatus(probeCtx, accountID, AutoReauthStatusCheckFailed)
		return
	}
	if resp == nil {
		slog.Warn("auto_reauth_enable_probe_empty_response", "account_id", accountID)
		s.setAutoReauthProbeStatus(probeCtx, accountID, AutoReauthStatusCheckFailed)
		return
	}
	if resp.Body != nil {
		defer func() { _ = resp.Body.Close() }()
	}
	if resp.StatusCode != http.StatusUnauthorized {
		s.setAutoReauthProbeStatus(probeCtx, accountID, AutoReauthStatusNone)
		return
	}
	if resp.Body != nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	}

	// Re-read the record after the network call. This closes the small race in
	// which an administrator disables the switch while the probe is in flight.
	latest, err := s.accountRepo.GetByID(probeCtx, accountID)
	if err != nil {
		s.setAutoReauthProbeStatus(probeCtx, accountID, AutoReauthStatusCheckFailed)
		return
	}
	if latest == nil || latest.Platform != PlatformOpenAI || !latest.IsOAuth() || !autoReauthEnabled(latest) {
		return
	}
	authAccount := latest
	if latest.IsShadow() {
		authAccount, err = resolveCredentialAccount(probeCtx, s.accountRepo, latest)
		if err != nil || authAccount == nil || !autoReauthEnabled(authAccount) {
			s.setAutoReauthProbeStatus(probeCtx, accountID, AutoReauthStatusCheckFailed)
			return
		}
	}
	if s.triggerAutoReauthOn401(probeCtx, authAccount) {
		slog.Info("auto_reauth_enable_probe_triggered", "account_id", authAccount.ID)
	} else {
		// Keep a failed quarantine/queue transition from leaving the UI stuck at
		// "checking" forever. If another flow won the race, the guarded status
		// writer below will preserve its queued/running state.
		s.setAutoReauthProbeStatus(probeCtx, accountID, AutoReauthStatusCheckFailed)
		slog.Warn("auto_reauth_enable_probe_trigger_failed", "account_id", authAccount.ID)
	}
}

func (s *AccountTestService) setAutoReauthProbeStatus(ctx context.Context, accountID int64, status string) {
	if s == nil || s.accountRepo == nil || accountID <= 0 {
		return
	}
	statusCtx := context.Background()
	if ctx != nil {
		statusCtx = context.WithoutCancel(ctx)
	}
	statusCtx, cancel := context.WithTimeout(statusCtx, 5*time.Second)
	defer cancel()

	// The probe runs concurrently with real traffic. Once a 401 has already
	// moved the account to queued/running/success/failed, a late probe result
	// must not hide that state. The enable handler always writes checking before
	// starting the probe, so only that transitional state may be finalized here.
	latest, err := s.accountRepo.GetByID(statusCtx, accountID)
	if err != nil {
		slog.Warn("auto_reauth_enable_probe_read_status_failed", "account_id", accountID, "status", status, "error", err)
		return
	}
	if latest == nil || !autoReauthEnabled(latest) {
		return
	}
	if latest.Extra != nil {
		if current, ok := latest.Extra[AutoReauthStatusExtraKey].(string); ok && current != "" && current != AutoReauthStatusChecking {
			return
		}
	}
	if err := s.accountRepo.UpdateExtra(statusCtx, accountID, map[string]any{
		AutoReauthStatusExtraKey: status,
	}); err != nil {
		slog.Warn("auto_reauth_enable_probe_update_status_failed", "account_id", accountID, "status", status, "error", err)
	}
}

func (s *AccountTestService) newOpenAIAutoReauthProbeRequest(ctx context.Context, account *Account) (*http.Request, error) {
	payloadBytes, err := json.Marshal(createOpenAITestPayload(openai.CodexUsageProbeModel, true))
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, chatgptCodexAPIURL, bytes.NewReader(payloadBytes))
	if err != nil {
		return nil, err
	}
	req = req.WithContext(WithHTTPUpstreamProfile(req.Context(), HTTPUpstreamProfileOpenAI))
	req.Host = "chatgpt.com"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("OpenAI-Beta", "responses=experimental")

	if account.IsOpenAIAgentIdentity() {
		authHeaders, err := buildAgentIdentityAuthenticationHeaders(ctx, s.accountRepo, s.agentIdentityWS, &s.agentIdentityTaskMu, account)
		if err != nil {
			return nil, err
		}
		for key, values := range authHeaders {
			for _, value := range values {
				req.Header.Add(key, value)
			}
		}
	} else {
		req.Header.Set("Authorization", "Bearer "+account.GetOpenAIAccessToken())
	}

	canonical := resolveCodexOutboundIdentity("")
	req.Header.Set("Originator", canonical.originator)
	if customUA := strings.TrimSpace(account.GetOpenAIUserAgent()); customUA != "" {
		req.Header.Set("User-Agent", customUA)
	} else {
		req.Header.Set("User-Agent", canonical.userAgent)
	}
	setOpenAIChatGPTAccountHeaders(req.Header, account)
	enforceCodexIdentityHeadersWithUA(req.Header, account.GetOpenAIUserAgent())
	account.ApplyHeaderOverrides(req.Context(), req.Header)
	return req, nil
}
