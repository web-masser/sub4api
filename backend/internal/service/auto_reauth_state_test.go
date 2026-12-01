//go:build unit

package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type autoReauthStateRepo struct {
	mockAccountRepoForGemini
	events             *[]string
	schedulable        bool
	tempErr            error
	schedulableErr     error
	rejectCanceledRead bool
}

func (r *autoReauthStateRepo) GetByID(ctx context.Context, id int64) (*Account, error) {
	if r.rejectCanceledRead && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return r.mockAccountRepoForGemini.GetByID(ctx, id)
}

func (r *autoReauthStateRepo) SetSchedulable(_ context.Context, id int64, value bool) error {
	if r.events != nil {
		*r.events = append(*r.events, "schedulable")
	}
	if r.schedulableErr != nil {
		return r.schedulableErr
	}
	if account := r.accountsByID[id]; account != nil {
		account.Schedulable = value
	}
	r.schedulable = value
	return nil
}

func (r *autoReauthStateRepo) SetTempUnschedulable(_ context.Context, id int64, until time.Time, reason string) error {
	if r.events != nil {
		*r.events = append(*r.events, "temp")
	}
	if r.tempErr != nil {
		return r.tempErr
	}
	if account := r.accountsByID[id]; account != nil {
		account.TempUnschedulableUntil = &until
		account.TempUnschedulableReason = reason
	}
	return nil
}

type autoReauthStateTrigger struct {
	events  *[]string
	account *Account
}

func (t *autoReauthStateTrigger) TriggerOnOAuth401(_ context.Context, account *Account) {
	if t.events != nil {
		*t.events = append(*t.events, "trigger")
	}
	t.account = account
}

func TestBeginOAuth401AutoReauthQuarantinesBeforeQueueing(t *testing.T) {
	events := []string{}
	account := &Account{
		ID:          901,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Status:      StatusActive,
		Schedulable: true,
		Credentials: map[string]any{
			"access_token":  "old-access",
			"refresh_token": "old-refresh",
		},
		Extra: map[string]any{AutoReauthEnabledExtraKey: true},
	}
	repo := &autoReauthStateRepo{
		mockAccountRepoForGemini: mockAccountRepoForGemini{accountsByID: map[int64]*Account{account.ID: account}},
		events:                   &events,
	}
	trigger := &autoReauthStateTrigger{events: &events}

	started := beginOAuth401AutoReauth(context.Background(), repo, nil, account, trigger, nil)

	require.True(t, started)
	require.Equal(t, []string{"schedulable", "temp", "trigger"}, events)
	require.False(t, account.Schedulable)
	require.NotNil(t, account.TempUnschedulableUntil)
	require.True(t, account.TempUnschedulableUntil.After(time.Now()))
	require.Same(t, account, trigger.account)
}

func TestBeginOAuth401AutoReauthDoesNotRequireExistingRefreshToken(t *testing.T) {
	events := []string{}
	account := &Account{
		ID:          904,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Status:      StatusActive,
		Schedulable: true,
		Credentials: map[string]any{"access_token": "expired-access"},
		Extra:       map[string]any{AutoReauthEnabledExtraKey: true},
	}
	repo := &autoReauthStateRepo{
		mockAccountRepoForGemini: mockAccountRepoForGemini{accountsByID: map[int64]*Account{account.ID: account}},
		events:                   &events,
	}
	trigger := &autoReauthStateTrigger{events: &events}

	started := beginOAuth401AutoReauth(context.Background(), repo, nil, account, trigger, nil)

	require.True(t, started)
	require.Equal(t, []string{"schedulable", "temp", "trigger"}, events)
	require.False(t, account.Schedulable)
}

func TestBeginOAuth401AutoReauthSkipsLateOldToken401(t *testing.T) {
	accountSnapshot := &Account{
		ID:          902,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Status:      StatusActive,
		Schedulable: true,
		Credentials: map[string]any{
			"access_token":   "old-access",
			"refresh_token":  "old-refresh",
			"_token_version": int64(4),
		},
	}
	latest := &Account{
		ID:          accountSnapshot.ID,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Status:      StatusActive,
		Schedulable: true,
		Credentials: map[string]any{
			"access_token":   "new-access",
			"refresh_token":  "new-refresh",
			"_token_version": int64(5),
		},
	}
	events := []string{}
	repo := &autoReauthStateRepo{
		mockAccountRepoForGemini: mockAccountRepoForGemini{accountsByID: map[int64]*Account{accountSnapshot.ID: latest}},
		events:                   &events,
		rejectCanceledRead:       true,
	}
	trigger := &autoReauthStateTrigger{events: &events}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	started := beginOAuth401AutoReauth(ctx, repo, nil, accountSnapshot, trigger, nil)

	require.False(t, started)
	require.Empty(t, events)
	require.Nil(t, trigger.account)
}

func TestPrepareOAuth401AutoReauthUsesTempIsolationWhenSchedulableWriteFails(t *testing.T) {
	events := []string{}
	account := &Account{
		ID:          903,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Status:      StatusActive,
		Schedulable: true,
		Credentials: map[string]any{"refresh_token": "refresh"},
		Extra:       map[string]any{AutoReauthEnabledExtraKey: true},
	}
	repo := &autoReauthStateRepo{
		mockAccountRepoForGemini: mockAccountRepoForGemini{accountsByID: map[int64]*Account{account.ID: account}},
		events:                   &events,
		schedulableErr:           errors.New("write failed"),
	}

	started := prepareOAuth401AutoReauthLocked(context.Background(), repo, nil, account)

	require.True(t, started)
	require.Equal(t, []string{"schedulable", "temp"}, events)
	require.NotNil(t, account.TempUnschedulableUntil)
}
