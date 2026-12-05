package service

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/openai"
)

// BuildOpenAIAccountCredentials builds the stored OpenAI OAuth credentials map
// from token info. Built-in OAuth and 2FA auto-auth both persist this field set
// so ChatGPT-Account-Id / id_token / client_id remain usable after reauth.
func BuildOpenAIAccountCredentials(tokenInfo *OpenAITokenInfo) map[string]any {
	if tokenInfo == nil {
		return map[string]any{}
	}

	creds := make(map[string]any)
	if strings.TrimSpace(tokenInfo.AccessToken) != "" {
		creds["access_token"] = tokenInfo.AccessToken
	}
	if tokenInfo.ExpiresAt > 0 {
		creds["expires_at"] = time.Unix(tokenInfo.ExpiresAt, 0).Format(time.RFC3339)
	}
	// Only update refresh_token when the response actually returned one.
	if strings.TrimSpace(tokenInfo.RefreshToken) != "" {
		creds["refresh_token"] = tokenInfo.RefreshToken
	}
	if tokenInfo.IDToken != "" {
		creds["id_token"] = tokenInfo.IDToken
	}
	if tokenInfo.Email != "" {
		creds["email"] = tokenInfo.Email
	}
	if tokenInfo.ChatGPTAccountID != "" {
		creds["chatgpt_account_id"] = tokenInfo.ChatGPTAccountID
	}
	if tokenInfo.ChatGPTUserID != "" {
		creds["chatgpt_user_id"] = tokenInfo.ChatGPTUserID
	}
	if tokenInfo.OrganizationID != "" {
		creds["organization_id"] = tokenInfo.OrganizationID
	}
	if tokenInfo.PlanType != "" {
		creds["plan_type"] = tokenInfo.PlanType
	}
	if tokenInfo.SubscriptionExpiresAt != "" {
		creds["subscription_expires_at"] = tokenInfo.SubscriptionExpiresAt
	}
	if strings.TrimSpace(tokenInfo.ClientID) != "" {
		creds["client_id"] = strings.TrimSpace(tokenInfo.ClientID)
	}
	if tokenInfo.AuthMode == OpenAIAuthModePersonalAccessToken {
		creds[openAIAuthModeCredentialKey] = OpenAIAuthModePersonalAccessToken
		creds[openAIAuthModeLegacyCredentialKey] = "personal_access_token"
		creds["token_type"] = "Bearer"
		creds["chatgpt_account_is_fedramp"] = tokenInfo.ChatGPTAccountFedRAMP
	} else if tokenInfo.ChatGPTAccountFedRAMP {
		creds["chatgpt_account_is_fedramp"] = true
	}

	return NormalizeOpenAIPersonalAccessTokenCredentials(nil, tokenInfo, creds)
}

// OpenAITokenInfoFromOAuthPayload converts a raw /oauth/token JSON object into
// the same OpenAITokenInfo used by the built-in OAuth exchange path.
func OpenAITokenInfoFromOAuthPayload(tokens map[string]any, clientID string) *OpenAITokenInfo {
	if tokens == nil {
		tokens = map[string]any{}
	}

	accessToken := oauthPayloadString(tokens, "access_token")
	refreshToken := oauthPayloadString(tokens, "refresh_token")
	idToken := oauthPayloadString(tokens, "id_token")
	expiresIn := oauthPayloadInt64(tokens, "expires_in")
	expiresAt := openAIRefreshedTokenExpiresAt(accessToken, expiresIn)
	if expiresAt == 0 && expiresIn > 0 {
		expiresAt = time.Now().Unix() + expiresIn
	}

	tokenInfo := &OpenAITokenInfo{
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		IDToken:      idToken,
		ExpiresIn:    expiresIn,
		ExpiresAt:    expiresAt,
		ClientID:     strings.TrimSpace(clientID),
	}
	if tokenInfo.ClientID == "" {
		tokenInfo.ClientID = openai.ClientID
	}

	applyOpenAIUserInfo(tokenInfo, idToken)
	applyOpenAIUserInfo(tokenInfo, accessToken)
	return tokenInfo
}

func applyOpenAIUserInfo(tokenInfo *OpenAITokenInfo, rawToken string) {
	if tokenInfo == nil || strings.TrimSpace(rawToken) == "" {
		return
	}
	claims, err := openai.DecodeIDToken(rawToken)
	if err != nil || claims == nil {
		return
	}
	info := claims.GetUserInfo()
	if info == nil {
		return
	}
	if tokenInfo.Email == "" && info.Email != "" {
		tokenInfo.Email = info.Email
	}
	if tokenInfo.ChatGPTAccountID == "" && info.ChatGPTAccountID != "" {
		tokenInfo.ChatGPTAccountID = info.ChatGPTAccountID
	}
	if tokenInfo.ChatGPTUserID == "" && info.ChatGPTUserID != "" {
		tokenInfo.ChatGPTUserID = info.ChatGPTUserID
	}
	if tokenInfo.OrganizationID == "" && info.OrganizationID != "" {
		tokenInfo.OrganizationID = info.OrganizationID
	}
	if tokenInfo.PlanType == "" && info.PlanType != "" {
		tokenInfo.PlanType = info.PlanType
	}
}

func oauthPayloadString(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	switch v := m[key].(type) {
	case string:
		return strings.TrimSpace(v)
	default:
		return ""
	}
}

func oauthPayloadInt64(m map[string]any, key string) int64 {
	if m == nil {
		return 0
	}
	switch v := m[key].(type) {
	case int:
		return int64(v)
	case int32:
		return int64(v)
	case int64:
		return v
	case float64:
		return int64(v)
	case json.Number:
		n, _ := v.Int64()
		return n
	case string:
		n, _ := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		return n
	default:
		return 0
	}
}
