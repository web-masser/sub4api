package routes

import (
	"net/http"
	"strings"

	"github.com/MACOS-DO/sub4api/internal/service"
	"github.com/gin-gonic/gin"
)

// Applied after composite resolution so explicit Cursor aliases and direct
// Cursor groups share the same HTTP-only endpoint allowlist.
func cursorCloudEndpointGuard(c *gin.Context) {
	if getGroupPlatform(c) != service.PlatformCursor {
		c.Next()
		return
	}
	path := strings.TrimSuffix(c.Request.URL.Path, "/")
	if c.Request.Method == http.MethodPost {
		switch path {
		case "/v1/chat/completions", "/chat/completions", "/v1/responses", "/responses", "/backend-api/codex/responses",
			"/v1/responses/input_tokens", "/responses/input_tokens", "/backend-api/codex/responses/input_tokens":
			c.Next()
			return
		}
	}
	if c.Request.Method == http.MethodGet {
		switch c.FullPath() {
		case "/v1/usage", "/v1/models", "/v1/models/:model", "/models", "/models/:model", "/backend-api/codex/models":
			c.Next()
			return
		}
	}
	service.MarkOpsClientBusinessLimited(c, service.OpsClientBusinessLimitedReasonLocalFeatureGate)
	c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": gin.H{
		"type":    "invalid_request_error",
		"code":    "cursor_unsupported_endpoint",
		"message": "Cursor inference supports POST /v1/chat/completions and POST /v1/responses; this endpoint is not supported",
	}})
}
