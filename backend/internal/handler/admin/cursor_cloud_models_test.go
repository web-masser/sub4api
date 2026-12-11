package admin

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/MACOS-DO/sub4api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestCursorCloudAdminModelsOnlyListAllowedPublicIDs(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mapping map[string]any
		want    []string
	}{
		{"no restrictions", nil, []string{"cursor-default"}},
		{"default explicitly allowed by wildcard", map[string]any{"cursor-*": "composer-2"}, []string{"cursor-default"}},
		{"public alias", map[string]any{"public-name": "private-upstream"}, []string{"public-name"}},
		{"sorted aliases sharing an upstream", map[string]any{"public-z": "composer-2", "public-a": "composer-2"}, []string{"public-a", "public-z"}},
		{"unrelated wildcard", map[string]any{"private-*": "private-upstream"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodGet, "/accounts/1/models", nil)
			a := &service.Account{Platform: service.PlatformCursor, Type: service.AccountTypeAPIKey, Credentials: map[string]any{"model_mapping": tc.mapping}}
			(&AccountHandler{}).respondAvailableModels(c, a)
			require.Equal(t, http.StatusOK, rec.Code)
			rows := gjson.GetBytes(rec.Body.Bytes(), "data")
			require.True(t, rows.IsArray())
			var got []string
			for _, row := range rows.Array() {
				require.Equal(t, "cursor", row.Get("owned_by").String())
				got = append(got, row.Get("id").String())
			}
			require.Equal(t, tc.want, got)
		})
	}
}
