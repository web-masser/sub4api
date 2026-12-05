package admin

import (
	"github.com/MACOS-DO/sub4api/internal/reauthorize"
	"github.com/MACOS-DO/sub4api/internal/service"
)

// openaiOAuthCredentialsFromResult builds the same stored credential map as
// the built-in OpenAI OAuth flow. Reauth used to persist only access/refresh
// tokens, which wiped chatgpt_account_id / id_token / client_id and made the
// account look authorized while Codex/ChatGPT APIs rejected every request.
func openaiOAuthCredentialsFromResult(existing map[string]any, result reauthorize.OAuthResult) map[string]any {
	tokenInfo := service.OpenAITokenInfoFromOAuthPayload(result.TokenInfo, result.ClientID)
	if tokenInfo.AccessToken == "" {
		tokenInfo.AccessToken = result.AccessToken
	}
	if tokenInfo.RefreshToken == "" {
		tokenInfo.RefreshToken = result.RefreshToken
	}
	creds := service.BuildOpenAIAccountCredentials(tokenInfo)
	creds = service.MergeCredentials(existing, creds)
	return service.SanitizeStoredCredentials(service.PlatformOpenAI, creds)
}
