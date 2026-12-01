package admin

import (
	"context"
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/reauthorize"
	"github.com/stretchr/testify/require"
)

// 401 自动授权（AutoReauthService.persistTokens）与手动/邮箱授权
// （ReauthorizeHandler.persistTokens）在令牌保存成功后必须把账号恢复为可调度，
// 否则账号会永久停留在“不可调度/暂停”状态。
//
// 背景：OpenAI OAuth 账号在 401 处理中可能被 SetError 置为 schedulable=false，
// 而 ClearAccountError 只清理 error / rate-limit / temp-unsched，不会重置 schedulable。
// 授权成功意味着令牌已恢复有效，账号应自动回到调度池，无需管理员手动开启调度。

func TestAutoReauthPersistTokensRestoresSchedulable(t *testing.T) {
	adminSvc := newStubAdminService()
	adminSvc.getAccountResult = openAIOAuthAccount(72)

	svc := NewAutoReauthService(adminSvc, nil, nil, nil)

	err := svc.persistTokens(context.Background(), 72, "ac", "muse.tannin-7l@icloud.com----xxx",
		reauthorize.OAuthResult{
			AccessToken:  "at-new",
			RefreshToken: "rt-new",
			Extra:        map[string]any{"pickup_method": "ac_latest"},
		})
	require.NoError(t, err)
	require.Equal(t, 1, adminSvc.setAccountSchedulableCalls, "授权成功后应恢复调度")
	require.Equal(t, int64(72), adminSvc.lastSetAccountSchedulableID)
	require.True(t, adminSvc.lastSchedulableValue, "应显式重置 schedulable=true")
}

func TestReauthorizePersistTokensRestoresSchedulable(t *testing.T) {
	adminSvc := newStubAdminService()
	adminSvc.getAccountResult = openAIOAuthAccount(73)

	accountHandler := NewAccountHandler(adminSvc, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	handler := NewReauthorizeHandler(nil, accountHandler, nil)

	err := handler.persistTokens(context.Background(), 73, "ac", "muse.tannin-7l@icloud.com----xxx",
		reauthorize.OAuthResult{
			AccessToken:  "at-new",
			RefreshToken: "rt-new",
			Extra:        map[string]any{"pickup_method": "ac_latest", "last_reauthorized_at": time.Now().Format(time.RFC3339)},
		})
	require.NoError(t, err)
	require.Equal(t, 1, adminSvc.setAccountSchedulableCalls, "授权成功后必须恢复调度")
	require.Equal(t, int64(73), adminSvc.lastSetAccountSchedulableID)
	require.True(t, adminSvc.lastSchedulableValue, "应显式重置 schedulable=true")
}
