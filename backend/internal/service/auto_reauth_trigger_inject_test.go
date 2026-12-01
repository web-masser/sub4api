//go:build unit

package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// fakeAutoReauthTrigger records TriggerOnOAuth401 calls for tests.
type fakeAutoReauthTrigger struct {
	calls []int64
}

func (f *fakeAutoReauthTrigger) TriggerOnOAuth401(_ context.Context, account *Account) {
	if account != nil {
		f.calls = append(f.calls, account.ID)
	}
}

func TestTriggerAutoReauthOn401_FiresForOpenAIOAuthEnabled(t *testing.T) {
	t.Parallel()

	svc := &AccountTestService{}
	trigger := &fakeAutoReauthTrigger{}
	svc.autoReauth = trigger

	acct := &Account{ID: 72, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
		Extra: map[string]any{AutoReauthEnabledExtraKey: true}}
	svc.triggerAutoReauthOn401(context.Background(), acct)

	require.Equal(t, []int64{72}, trigger.calls)
}

func TestTriggerAutoReauthOn401_DefaultsToEnabled(t *testing.T) {
	t.Parallel()

	svc := &AccountTestService{}
	trigger := &fakeAutoReauthTrigger{}
	svc.autoReauth = trigger

	// Missing account configuration uses the enabled-by-default behavior.
	acct := &Account{ID: 73, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Extra: map[string]any{}}
	svc.triggerAutoReauthOn401(context.Background(), acct)

	require.Equal(t, []int64{73}, trigger.calls)
}

func TestTriggerAutoReauthOn401_SkipsExplicitlyDisabled(t *testing.T) {
	t.Parallel()

	svc := &AccountTestService{}
	trigger := &fakeAutoReauthTrigger{}
	svc.autoReauth = trigger

	acct := &Account{ID: 74, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
		Extra: map[string]any{AutoReauthEnabledExtraKey: false}}
	svc.triggerAutoReauthOn401(context.Background(), acct)

	require.Empty(t, trigger.calls)
}

func TestTriggerAutoReauthOn401_SkipsNonOpenAI(t *testing.T) {
	t.Parallel()

	svc := &AccountTestService{}
	trigger := &fakeAutoReauthTrigger{}
	svc.autoReauth = trigger

	acct := &Account{ID: 75, Platform: PlatformAnthropic, Type: AccountTypeOAuth}
	svc.triggerAutoReauthOn401(context.Background(), acct)

	require.Empty(t, trigger.calls)
}

func TestTriggerAutoReauthOn401_SkipsAPIKeyAccount(t *testing.T) {
	t.Parallel()

	svc := &AccountTestService{}
	trigger := &fakeAutoReauthTrigger{}
	svc.autoReauth = trigger

	acct := &Account{ID: 76, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
	svc.triggerAutoReauthOn401(context.Background(), acct)

	require.Empty(t, trigger.calls)
}

func TestTriggerAutoReauthOn401_NoopWhenNotWired(t *testing.T) {
	t.Parallel()

	svc := &AccountTestService{} // autoReauth == nil
	acct := &Account{ID: 77, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
	svc.triggerAutoReauthOn401(context.Background(), acct)
	// 不触发即不崩溃，已有测试路径保持原行为。
}
