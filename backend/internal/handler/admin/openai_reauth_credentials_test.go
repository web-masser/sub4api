package admin

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/openai"
	"github.com/MACOS-DO/sub4api/internal/reauthorize"
	"github.com/MACOS-DO/sub4api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestPersistTokensKeepsChatGPTIdentityAndStoresFullOAuthCreds(t *testing.T) {
	idToken := testReauthJWT(t, map[string]any{
		"email": "user@example.com",
		"exp":   time.Now().Add(time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": "acct-new",
			"chatgpt_user_id":    "user-new",
			"chatgpt_plan_type":  "plus",
			"organizations": []map[string]any{
				{"id": "org-new", "is_default": true},
			},
		},
	})

	adminSvc := newStubAdminService()
	adminSvc.getAccountResult = &service.Account{
		ID:       81,
		Name:     "user@example.com",
		Platform: service.PlatformOpenAI,
		Type:     service.AccountTypeOAuth,
		Status:   service.StatusActive,
		Credentials: map[string]any{
			"access_token":       "at-old",
			"refresh_token":      "rt-old",
			"chatgpt_account_id": "acct-old",
			"chatgpt_user_id":    "user-old",
			"client_id":          "old-client",
			"model_mapping":      map[string]any{"gpt-5": "gpt-5"},
		},
	}

	handler := NewReauthorizeHandler(nil, NewAccountHandler(adminSvc, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil), nil)
	err := handler.persistTokens(context.Background(), 81, "2fa", "user@example.com----pw----SECRET", reauthorize.OAuthResult{
		AccessToken:  "at-new",
		RefreshToken: "rt-new",
		ClientID:     openai.ClientID,
		TokenInfo: map[string]any{
			"access_token":  "at-new",
			"refresh_token": "rt-new",
			"id_token":      idToken,
			"expires_in":    float64(3600),
		},
		Extra: map[string]any{"pickup_method": "password_totp"},
	})
	require.NoError(t, err)
	require.NotNil(t, adminSvc.lastUpdateAccountInput)
	creds := adminSvc.lastUpdateAccountInput.Credentials
	require.Equal(t, "at-new", creds["access_token"])
	require.Equal(t, "rt-new", creds["refresh_token"])
	require.Equal(t, idToken, creds["id_token"])
	require.Equal(t, openai.ClientID, creds["client_id"])
	require.Equal(t, "acct-new", creds["chatgpt_account_id"])
	require.Equal(t, "user-new", creds["chatgpt_user_id"])
	require.Equal(t, "org-new", creds["organization_id"])
	require.Equal(t, "plus", creds["plan_type"])
	require.Equal(t, "user@example.com", creds["email"])
	require.NotEmpty(t, creds["expires_at"])
	require.Equal(t, map[string]any{"gpt-5": "gpt-5"}, creds["model_mapping"])
}

func TestPersistTokensPreservesExistingChatGPTAccountIDWhenTokenLacksIt(t *testing.T) {
	adminSvc := newStubAdminService()
	adminSvc.getAccountResult = &service.Account{
		ID:       82,
		Platform: service.PlatformOpenAI,
		Type:     service.AccountTypeOAuth,
		Status:   service.StatusActive,
		Credentials: map[string]any{
			"chatgpt_account_id": "acct-keep",
			"chatgpt_user_id":    "user-keep",
			"client_id":          openai.ClientID,
		},
	}

	svc := NewAutoReauthService(adminSvc, nil, nil, nil)
	err := svc.persistTokens(context.Background(), 82, "2fa", "user@example.com----pw----SECRET", reauthorize.OAuthResult{
		AccessToken:  "at-new",
		RefreshToken: "rt-new",
		ClientID:     openai.ClientID,
		TokenInfo: map[string]any{
			"access_token":  "at-new",
			"refresh_token": "rt-new",
		},
	})
	require.NoError(t, err)
	creds := adminSvc.lastUpdateAccountInput.Credentials
	require.Equal(t, "at-new", creds["access_token"])
	require.Equal(t, "rt-new", creds["refresh_token"])
	require.Equal(t, "acct-keep", creds["chatgpt_account_id"])
	require.Equal(t, "user-keep", creds["chatgpt_user_id"])
	require.Equal(t, openai.ClientID, creds["client_id"])
}

func TestCreateOpenAIAccountFromResultStoresFullOAuthCreds(t *testing.T) {
	idToken := testReauthJWT(t, map[string]any{
		"email": "fresh@example.com",
		"exp":   time.Now().Add(time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": "acct-fresh",
			"chatgpt_user_id":    "user-fresh",
		},
	})

	adminSvc := newStubAdminService()
	handler := NewReauthorizeHandler(nil, NewAccountHandler(adminSvc, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil), nil)
	acct, err := handler.createOpenAIAccountFromResult(context.Background(), &EmailRecord{Email: "fresh@example.com"}, "2fa", reauthorize.OAuthResult{
		AccessToken:  "at-new",
		RefreshToken: "rt-new",
		ClientID:     openai.ClientID,
		TokenInfo: map[string]any{
			"access_token":  "at-new",
			"refresh_token": "rt-new",
			"id_token":      idToken,
			"expires_in":    float64(1800),
		},
		Extra: map[string]any{
			"pickup_method":        "password_totp",
			"last_reauthorized_at": time.Now().Format(time.RFC3339),
		},
	})
	require.NoError(t, err)
	require.NotNil(t, acct)
	require.Len(t, adminSvc.createdAccounts, 1)
	creds := adminSvc.createdAccounts[0].Credentials
	require.Equal(t, "at-new", creds["access_token"])
	require.Equal(t, "rt-new", creds["refresh_token"])
	require.Equal(t, idToken, creds["id_token"])
	require.Equal(t, "acct-fresh", creds["chatgpt_account_id"])
	require.Equal(t, "user-fresh", creds["chatgpt_user_id"])
	require.Equal(t, "fresh@example.com", creds["email"])
	require.Equal(t, openai.ClientID, creds["client_id"])
	require.NotEmpty(t, creds["expires_at"])
}

func testReauthJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	payload, err := json.Marshal(claims)
	require.NoError(t, err)
	return "e30." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
}
