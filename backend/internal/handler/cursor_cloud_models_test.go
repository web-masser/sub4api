package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
	middleware2 "github.com/MACOS-DO/sub4api/internal/server/middleware"
	"github.com/MACOS-DO/sub4api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestCursorCloudModelListingScope(t *testing.T) {
	const groupID int64 = 17
	mapped := service.Account{ID: 1, Platform: service.PlatformCursor, Type: service.AccountTypeAPIKey,
		Credentials: map[string]any{"model_mapping": map[string]any{"public-cursor": "private-upstream", "composer-latest": "composer-latest"}}}
	for _, tc := range []struct {
		name, platform string
		accounts       []service.Account
		want           []string
	}{
		{"configured whitelist and alias", service.PlatformCursor, []service.Account{mapped}, []string{"public-cursor", "composer-latest"}},
		{"unrestricted Cursor account", service.PlatformCursor, []service.Account{{Platform: service.PlatformCursor, Type: service.AccountTypeAPIKey}}, []string{cursorcloud.DefaultModel}},
		{"composite with Cursor", service.PlatformComposite, []service.Account{mapped}, []string{"public-cursor", "composer-latest"}},
		{"empty legacy composite fallback", service.PlatformComposite, nil, nil},
		{"legacy composite with an OpenAI account", service.PlatformComposite, []service.Account{{Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newGatewayModelsHandlerForTest(&gatewayModelsAccountRepoStub{byGroup: map[int64][]service.Account{groupID: tc.accounts}})
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
			c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{Group: &service.Group{ID: groupID, Platform: tc.platform}})
			h.Models(c)
			require.Equal(t, http.StatusOK, w.Code)
			var response gatewayModelsResponseForTest
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
			require.Equal(t, "list", response.Object)
			ids := modelIDsForTest(response.Data)
			if tc.want != nil {
				require.ElementsMatch(t, tc.want, ids)
			} else {
				require.NotContains(t, ids, cursorcloud.DefaultModel)
				require.NotContains(t, ids, "public-cursor")
			}
			if tc.platform == service.PlatformCursor {
				for _, m := range response.Data {
					require.Equal(t, "model", m.Object)
					require.Equal(t, "cursor", m.OwnedBy)
				}
			}
		})
	}
}
