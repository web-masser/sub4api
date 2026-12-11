package routes

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	servermiddleware "github.com/MACOS-DO/sub4api/internal/server/middleware"
	"github.com/MACOS-DO/sub4api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestCursorCloudCompositeRouteBoundary(t *testing.T) {
	const groupID = int64(3)
	resolver := service.NewCompositeRouteResolver(compositeRouteRepoStub{routes: []service.CompositeModelRoute{{
		GroupID: groupID, PublicModel: "cursor-public", MatchType: service.CompositeRouteMatchExact,
		TargetPlatform: service.PlatformCursor, UpstreamModel: "composer", Endpoint: service.CompositeRouteEndpointAny, Enabled: true,
	}}})
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set(string(servermiddleware.ContextKeyAPIKey), &service.APIKey{Group: &service.Group{ID: groupID, Platform: service.PlatformComposite}})
	}, compositeTargetPlatformMiddleware(resolver), cursorCloudEndpointGuard)
	for _, path := range []string{"/v1/chat/completions", "/v1/responses", "/v1/embeddings", "/v1/responses/compact"} {
		router.POST(path, func(c *gin.Context) {
			require.Equal(t, service.PlatformCursor, getGroupPlatform(c))
			public, ok := service.RequestedPublicModelFromContext(c.Request.Context())
			require.True(t, ok)
			require.Equal(t, "cursor-public", public)
			body, err := io.ReadAll(c.Request.Body)
			require.NoError(t, err)
			c.Data(http.StatusOK, "application/json", body)
		})
	}
	for _, tc := range []struct {
		path, input string
		reject      bool
	}{
		{"/v1/chat/completions", `,"messages":[{"role":"user","content":"Hi"}]`, false},
		{"/v1/responses", `,"input":"Hi"`, false},
		{"/v1/embeddings", `,"input":"Hi"`, true},
		{"/v1/responses/compact", `,"input":"Hi"`, true},
	} {
		t.Run(tc.path, func(t *testing.T) {
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(`{"model":"cursor-public"`+tc.input+`}`))
			req.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(w, req)
			if tc.reject {
				require.Equal(t, http.StatusBadRequest, w.Code)
				require.Contains(t, w.Body.String(), "cursor_unsupported_endpoint")
				return
			}
			require.Equal(t, http.StatusOK, w.Code)
			require.JSONEq(t, `{"model":"composer"`+tc.input+`}`, w.Body.String())
		})
	}
}

func TestCursorCloudEndpointGuardKeepsOpenAIBoundary(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		platform := c.GetHeader("X-Test-Platform")
		groupID := int64(1)
		c.Set(string(servermiddleware.ContextKeyAPIKey), &service.APIKey{
			GroupID: &groupID,
			Group:   &service.Group{Platform: platform},
		})
		c.Next()
	})
	router.POST("/v1/responses", cursorCloudEndpointGuard, func(c *gin.Context) {
		c.Status(http.StatusNoContent)
	})
	router.GET("/v1/responses", cursorCloudEndpointGuard, func(c *gin.Context) {
		c.Status(http.StatusNoContent)
	})
	router.POST("/v1/responses/input_tokens", cursorCloudEndpointGuard, func(c *gin.Context) {
		c.Status(http.StatusNoContent)
	})
	router.GET("/models", cursorCloudEndpointGuard, func(c *gin.Context) {
		c.Status(http.StatusNoContent)
	})
	router.POST("/embeddings", cursorCloudEndpointGuard, func(c *gin.Context) {
		c.Status(http.StatusNoContent)
	})
	router.POST("/v1/messages", cursorCloudEndpointGuard, func(c *gin.Context) {
		c.Status(http.StatusNoContent)
	})

	request := func(method, path, platform string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("X-Test-Platform", platform)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}

	require.Equal(t, http.StatusNoContent, request(http.MethodPost, "/v1/responses", service.PlatformCursor).Code)
	require.Equal(t, http.StatusBadRequest, request(http.MethodGet, "/v1/responses", service.PlatformCursor).Code)
	require.Equal(t, http.StatusNoContent, request(http.MethodPost, "/v1/responses/input_tokens", service.PlatformCursor).Code)
	require.Equal(t, http.StatusNoContent, request(http.MethodGet, "/models", service.PlatformCursor).Code)
	require.Equal(t, http.StatusBadRequest, request(http.MethodPost, "/embeddings", service.PlatformCursor).Code)
	require.Equal(t, http.StatusBadRequest, request(http.MethodPost, "/v1/messages", service.PlatformCursor).Code)
	require.Equal(t, http.StatusNoContent, request(http.MethodPost, "/v1/messages", service.PlatformAnthropic).Code)
	require.Equal(t, http.StatusNoContent, request(http.MethodPost, "/embeddings", service.PlatformOpenAI).Code)
}
