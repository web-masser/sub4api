package service

import (
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/openai"
	"github.com/stretchr/testify/require"
)

func TestOpenAITokenInfoFromOAuthPayload_ParsesIDTokenIdentity(t *testing.T) {
	idToken := testOpenAIJWT(t, map[string]any{
		"email": "user@example.com",
		"exp":   time.Now().Add(time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": "acct-123",
			"chatgpt_user_id":    "user-123",
			"chatgpt_plan_type":  "plus",
			"organizations": []map[string]any{
				{"id": "org-1", "is_default": true},
			},
		},
	})

	info := OpenAITokenInfoFromOAuthPayload(map[string]any{
		"access_token":  "at-new",
		"refresh_token": "rt-new",
		"id_token":      idToken,
		"expires_in":    float64(3600),
	}, "app_test_client")

	require.Equal(t, "at-new", info.AccessToken)
	require.Equal(t, "rt-new", info.RefreshToken)
	require.Equal(t, idToken, info.IDToken)
	require.Equal(t, int64(3600), info.ExpiresIn)
	require.Greater(t, info.ExpiresAt, time.Now().Unix())
	require.Equal(t, "app_test_client", info.ClientID)
	require.Equal(t, "user@example.com", info.Email)
	require.Equal(t, "acct-123", info.ChatGPTAccountID)
	require.Equal(t, "user-123", info.ChatGPTUserID)
	require.Equal(t, "org-1", info.OrganizationID)
	require.Equal(t, "plus", info.PlanType)
}

func TestBuildOpenAIAccountCredentials_MatchesBuiltInOAuthFieldSet(t *testing.T) {
	info := &OpenAITokenInfo{
		AccessToken:      "at-new",
		RefreshToken:     "rt-new",
		IDToken:          "id-new",
		ExpiresAt:        time.Now().Add(time.Hour).Unix(),
		ClientID:         openai.ClientID,
		Email:            "user@example.com",
		ChatGPTAccountID: "acct-123",
		ChatGPTUserID:    "user-123",
		OrganizationID:   "org-1",
		PlanType:         "plus",
	}

	creds := BuildOpenAIAccountCredentials(info)
	require.Equal(t, "at-new", creds["access_token"])
	require.Equal(t, "rt-new", creds["refresh_token"])
	require.Equal(t, "id-new", creds["id_token"])
	require.Equal(t, openai.ClientID, creds["client_id"])
	require.Equal(t, "user@example.com", creds["email"])
	require.Equal(t, "acct-123", creds["chatgpt_account_id"])
	require.Equal(t, "user-123", creds["chatgpt_user_id"])
	require.Equal(t, "org-1", creds["organization_id"])
	require.Equal(t, "plus", creds["plan_type"])
	require.NotEmpty(t, creds["expires_at"])
}

func TestBuildOpenAIAccountCredentials_MergeKeepsExistingIdentity(t *testing.T) {
	existing := map[string]any{
		"chatgpt_account_id": "acct-old",
		"chatgpt_user_id":    "user-old",
		"client_id":          "old-client",
		"model_mapping":      map[string]any{"gpt-5": "gpt-5"},
	}
	info := &OpenAITokenInfo{
		AccessToken:  "at-new",
		RefreshToken: "rt-new",
		ClientID:     openai.ClientID,
	}
	creds := SanitizeStoredCredentials(PlatformOpenAI, MergeCredentials(existing, BuildOpenAIAccountCredentials(info)))
	require.Equal(t, "at-new", creds["access_token"])
	require.Equal(t, "rt-new", creds["refresh_token"])
	require.Equal(t, openai.ClientID, creds["client_id"])
	require.Equal(t, "acct-old", creds["chatgpt_account_id"])
	require.Equal(t, "user-old", creds["chatgpt_user_id"])
	require.Equal(t, map[string]any{"gpt-5": "gpt-5"}, creds["model_mapping"])
}

func testOpenAIJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	payload, err := json.Marshal(claims)
	require.NoError(t, err)
	return "e30." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
}
