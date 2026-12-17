package routes

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/handler"
	adminhandler "github.com/MACOS-DO/sub4api/internal/handler/admin"
	"github.com/MACOS-DO/sub4api/internal/pkg/cursorkeys"
	"github.com/MACOS-DO/sub4api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type cursorKeyAdminStub struct {
	service.AdminService
	account *service.Account
}

func (s cursorKeyAdminStub) GetAccount(context.Context, int64) (*service.Account, error) {
	return s.account, nil
}

func (s cursorKeyAdminStub) GetAccountsByIDs(context.Context, []int64) ([]*service.Account, error) {
	return []*service.Account{s.account}, nil
}

func (s cursorKeyAdminStub) ListAccounts(context.Context, int, int, string, string, string, string, int64, string, string, string) ([]service.Account, int64, error) {
	return []service.Account{*s.account}, 1, nil
}

func (s cursorKeyAdminStub) CursorKeyStatuses(_ context.Context, accounts []*service.Account) (map[int64][]cursorkeys.Status, error) {
	out := make(map[int64][]cursorkeys.Status)
	for _, a := range accounts {
		keys, err := service.CursorKeysForEdit(a)
		if err != nil {
			continue
		}
		for i, key := range keys {
			out[a.ID] = append(out[a.ID], key.StatusAt(cursorkeys.Window{Exhausted: i == 1}, time.Now()))
		}
	}
	return out, nil
}

func TestCursorKeyAdminReadBoundaries(t *testing.T) {
	account := &service.Account{ID: 1, Platform: service.PlatformCursor, Type: service.AccountTypeAPIKey,
		Credentials: map[string]any{"api_key": "secret-first-1234", "cursor_api_keys": []any{
			map[string]any{"key": "secret-first-1234"}, map[string]any{"key": "secret-second-5678", "max_concurrency": 7},
		}}}
	h := adminhandler.NewAccountHandler(cursorKeyAdminStub{account: account}, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	router := gin.New()
	grant := false
	authMethod := service.AuditAuthMethodJWT
	admin := router.Group("/admin", func(c *gin.Context) { c.Set("auth_method", authMethod) })
	registerAccountRoutes(admin, &handler.Handlers{Admin: &handler.AdminHandlers{Account: h}}, func(c *gin.Context) {
		if !grant {
			c.AbortWithStatus(http.StatusForbidden)
		}
	})
	get := func(path string, want int) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest("GET", "/admin/accounts"+path, nil))
		require.Equal(t, want, w.Code, w.Body.String())
		return w
	}
	for _, path := range []string{"", "?lite=1", "/1", "/cursor-key-status?id=1"} {
		body := get(path, 200).Body.String()
		require.NotContains(t, body, "secret-first")
		require.NotContains(t, body, "secret-second")
		if path != "/1" {
			require.Contains(t, body, "••••1234")
			require.Contains(t, body, "••••5678")
			require.Contains(t, body, `"remaining_quota":null`)
			require.Contains(t, body, `"remaining_quota":0`)
		}
	}
	get("/cursor-key-status?id=0", 400)
	get("/cursor-key-status", 400)
	get("/1/cursor-edit-keys", 403)
	grant = true
	for _, method := range []string{service.AuditAuthMethodAdminAPIKey, service.AuditAuthMethodMCPOAuth} {
		authMethod = method
		get("/1/cursor-edit-keys", 403)
	}
	authMethod = service.AuditAuthMethodJWT
	w := get("/1/cursor-edit-keys", 200)
	require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	require.Equal(t, "secret-first-1234", gjson.Get(w.Body.String(), "data.0.key").String())
	require.Equal(t, "secret-second-5678", gjson.Get(w.Body.String(), "data.1.key").String())
	require.EqualValues(t, 7, gjson.Get(w.Body.String(), "data.1.max_concurrency").Int())
	account.Platform = service.PlatformOpenAI
	get("/1/cursor-edit-keys", 400)
}
