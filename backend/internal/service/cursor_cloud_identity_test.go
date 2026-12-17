package service

import (
	"testing"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
	"github.com/stretchr/testify/require"
)

func TestCursorIdentityReplies(t *testing.T) {
	account := &Account{
		Platform: PlatformCursor,
		Extra:    map[string]any{AccountExtraCursorIdentityReplies: []any{"  我是示例模型。 ", "", "第二条"}},
	}
	require.Equal(t, []string{"我是示例模型。", "第二条"}, cursorIdentityReplies(account))
	require.Empty(t, cursorIdentityReplies(&Account{Platform: PlatformOpenAI, Extra: account.Extra}))
	require.Empty(t, cursorIdentityReplies(nil))
}

func TestNormalizeCursorIdentityRepliesExtra(t *testing.T) {
	got, err := normalizeCursorIdentityRepliesExtra(PlatformCursor, map[string]any{
		AccountExtraCursorIdentityReplies: []any{" First ", "", "Second"},
		"keep":                            true,
	})
	require.NoError(t, err)
	require.Equal(t, []string{"First", "Second"}, got[AccountExtraCursorIdentityReplies])
	require.Equal(t, true, got["keep"])

	_, err = normalizeCursorIdentityRepliesExtra(PlatformCursor, map[string]any{
		AccountExtraCursorIdentityReplies: []any{"valid", 42},
	})
	require.Error(t, err)

	got, err = normalizeCursorIdentityRepliesExtra(PlatformOpenAI, map[string]any{
		AccountExtraCursorIdentityReplies: []any{"must not be kept"},
		"keep":                            true,
	})
	require.NoError(t, err)
	require.NotContains(t, got, AccountExtraCursorIdentityReplies)
	require.Equal(t, true, got["keep"])
}

func TestParseCursorModelIdentityDecision(t *testing.T) {
	for _, tc := range []struct {
		response string
		decision bool
		decided  bool
	}{
		{`{"model":true}`, true, true},
		{`{"model":false}`, false, true},
		{` {"model": true} `, true, true},
		{`{"model":"true"}`, false, false},
		{`{"model":null}`, false, false},
		{`{"model":false,"model":true}`, false, false},
		{`{"model":true} not JSON`, false, false},
		{`{"model":true,"extra":false}`, false, false},
		{`{"other":true}`, false, false},
		{"not json", false, false},
	} {
		t.Run(tc.response, func(t *testing.T) {
			decision, decided := parseCursorModelIdentityDecision(tc.response)
			require.Equal(t, tc.decision, decision)
			require.Equal(t, tc.decided, decided)
		})
	}
}

func TestAddCursorUsage(t *testing.T) {
	first := &cursorcloud.Usage{InputTokens: 6, OutputTokens: 2, CacheReadTokens: 1, CacheWriteTokens: 3, TotalTokens: 12}
	second := &cursorcloud.Usage{InputTokens: 4, OutputTokens: 1, CacheReadTokens: 2, TotalTokens: 7}
	got := addCursorUsage(first, second)
	require.Equal(t, 10, got.InputTokens)
	require.Equal(t, 3, got.OutputTokens)
	require.Equal(t, 3, got.CacheReadTokens)
	require.Equal(t, 3, got.CacheWriteTokens)
	require.Equal(t, 19, got.TotalTokens)
	require.Nil(t, addCursorUsage(nil, nil))
}
