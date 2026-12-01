//go:build unit

package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

type autoReauthProbeSwitchRepo struct {
	openAIAccountTestRepo
	reads    int
	disabled *Account
}

func (r *autoReauthProbeSwitchRepo) GetByID(ctx context.Context, id int64) (*Account, error) {
	r.reads++
	if r.reads > 1 {
		if r.disabled == nil {
			return nil, errors.New("account not found")
		}
		return r.disabled, nil
	}
	return r.openAIAccountTestRepo.GetByID(ctx, id)
}

func newAutoReauthProbeAccount(id int64, enabled *bool) *Account {
	extra := map[string]any{}
	if enabled != nil {
		extra[AutoReauthEnabledExtraKey] = *enabled
	}
	return &Account{
		ID:          id,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Status:      StatusActive,
		Schedulable: true,
		Credentials: map[string]any{"access_token": "access", "refresh_token": "refresh"},
		Extra:       extra,
	}
}

func TestProbeOpenAIOAuth401TriggersOnlyForEnabledAccount(t *testing.T) {
	enabled := true
	account := newAutoReauthProbeAccount(1201, &enabled)
	repo := &openAIAccountTestRepo{
		mockAccountRepoForGemini: mockAccountRepoForGemini{
			accountsByID: map[int64]*Account{account.ID: account},
		},
	}
	upstream := &queuedHTTPUpstream{responses: []*http.Response{
		newJSONResponse(http.StatusUnauthorized, `{"error":"unauthorized"}`),
	}}
	trigger := &fakeAutoReauthTrigger{}
	svc := &AccountTestService{accountRepo: repo, httpUpstream: upstream, autoReauth: trigger}

	svc.ProbeOpenAIOAuth401(context.Background(), account.ID)

	require.Len(t, upstream.requests, 1)
	require.Equal(t, []int64{account.ID}, trigger.calls)
}

func TestProbeOpenAIOAuth401TriggersWhenAccessTokenIsMissing(t *testing.T) {
	enabled := true
	account := newAutoReauthProbeAccount(1204, &enabled)
	delete(account.Credentials, "access_token")
	repo := &openAIAccountTestRepo{
		mockAccountRepoForGemini: mockAccountRepoForGemini{
			accountsByID: map[int64]*Account{account.ID: account},
		},
	}
	upstream := &queuedHTTPUpstream{responses: []*http.Response{
		newJSONResponse(http.StatusUnauthorized, `{"error":"unauthorized"}`),
	}}
	trigger := &fakeAutoReauthTrigger{}
	svc := &AccountTestService{accountRepo: repo, httpUpstream: upstream, autoReauth: trigger}

	svc.ProbeOpenAIOAuth401(context.Background(), account.ID)

	require.Len(t, upstream.requests, 1)
	require.Equal(t, "Bearer", strings.TrimSpace(upstream.requests[0].Header.Get("Authorization")))
	require.Equal(t, []int64{account.ID}, trigger.calls)
}

func TestProbeOpenAIOAuth401HandlesMissingSwitchAndNon401(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		enabled *bool
		request int
		calls   int
	}{
		{name: "missing switch defaults on", status: http.StatusUnauthorized, enabled: nil, request: 1, calls: 1},
		{name: "explicitly disabled", status: http.StatusUnauthorized, enabled: autoReauthBoolPtr(false), request: 0, calls: 0},
		{name: "healthy response", status: http.StatusOK, enabled: autoReauthBoolPtr(true), request: 1, calls: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			account := newAutoReauthProbeAccount(1202, tt.enabled)
			repo := &openAIAccountTestRepo{
				mockAccountRepoForGemini: mockAccountRepoForGemini{
					accountsByID: map[int64]*Account{account.ID: account},
				},
			}
			resp := newJSONResponse(tt.status, "")
			resp.Body = io.NopCloser(strings.NewReader(""))
			upstream := &queuedHTTPUpstream{responses: []*http.Response{resp}}
			trigger := &fakeAutoReauthTrigger{}
			svc := &AccountTestService{accountRepo: repo, httpUpstream: upstream, autoReauth: trigger}

			svc.ProbeOpenAIOAuth401(context.Background(), account.ID)

			require.Len(t, upstream.requests, tt.request)
			require.Len(t, trigger.calls, tt.calls)
		})
	}
}

func TestProbeOpenAIOAuth401DoesNotTriggerAfterSwitchIsDisabled(t *testing.T) {
	enabled := true
	disabled := false
	account := newAutoReauthProbeAccount(1203, &enabled)
	repo := &autoReauthProbeSwitchRepo{
		openAIAccountTestRepo: openAIAccountTestRepo{
			mockAccountRepoForGemini: mockAccountRepoForGemini{
				accountsByID: map[int64]*Account{account.ID: account},
			},
		},
		disabled: newAutoReauthProbeAccount(account.ID, &disabled),
	}
	upstream := &queuedHTTPUpstream{responses: []*http.Response{
		newJSONResponse(http.StatusUnauthorized, `{"error":"unauthorized"}`),
	}}
	trigger := &fakeAutoReauthTrigger{}
	svc := &AccountTestService{accountRepo: repo, httpUpstream: upstream, autoReauth: trigger}

	svc.ProbeOpenAIOAuth401(context.Background(), account.ID)

	require.Len(t, upstream.requests, 1)
	require.Empty(t, trigger.calls)
}

func autoReauthBoolPtr(value bool) *bool {
	return &value
}
