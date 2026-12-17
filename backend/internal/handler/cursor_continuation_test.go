package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/MACOS-DO/sub4api/internal/config"
	"github.com/MACOS-DO/sub4api/internal/pkg/cursorincluded"
	"github.com/MACOS-DO/sub4api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
)

// Only lookup is implemented: preflight must never consume a reservation.
type cursorPreflightStore struct {
	service.GatewayCache
	cursorincluded.RoundStore
	record string
	reads  int
}

func (s *cursorPreflightStore) LoadCursorRound(context.Context, string) (string, error) {
	s.reads++
	return s.record, nil
}

func TestCursorContinuationAuthenticatedPreflight(t *testing.T) {
	const pending = `{"Issuer":"lab","CallerKeyID":71,"CallerUserID":55,"AccountID":51,"PrefixLen":12}`
	const legacy = `{"Issuer":"lab","CallerKeyID":71,"AccountID":51,"PrefixLen":12}`
	const body = `{"model":"grok-4.6","stream":true,"metadata":{"user_id":55},"input":[
		{"role":"user","content":"hello"},
		{"type":"function_call","name":"lookup","arguments":"{}","call_id":"call_ci_lab_example"},
		{"type":"function_call_output","call_id":"call_ci_lab_example","output":"result"}]}`
	for _, tc := range []struct {
		name, record string
		key, user    int64
		ok, pinned   bool
	}{
		{"original", pending, 71, 55, true, true},
		{"new_route_not_pinned", pending, 72, 55, true, false},
		{"other_user_spoofed_metadata", pending, 72, 56, false, false},
		{"missing_user", pending, 72, 0, false, false},
		{"legacy_same_key", legacy, 71, 55, true, true},
		{"legacy_changed_key", legacy, 72, 55, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &cursorPreflightStore{record: tc.record}
			svc := service.NewOpenAIGatewayService(nil, nil, nil, nil, nil, nil, store,
				&config.Config{}, nil, nil, nil, nil, nil, struct{ service.HTTPUpstream }{}, nil, nil, nil, nil, nil, nil, nil, nil)
			h := OpenAIGatewayHandler{gatewayService: svc}
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			before := c.Request
			key := &service.APIKey{ID: tc.key, UserID: tc.user}
			require.Equal(t, tc.ok, h.pinCursorContinuation(c, key, []byte(body), true, zap.NewNop()))
			require.Equal(t, 1, store.reads)
			require.Equal(t, tc.pinned, c.Request != before)
			if tc.ok {
				require.False(t, c.Writer.Written())
			} else {
				require.Equal(t, http.StatusBadRequest, rec.Code)
				require.Equal(t, "invalid_request_error", gjson.Get(rec.Body.String(), "error.type").String())
				detail := c.GetString(service.OpsUpstreamErrorDetailKey)
				require.Equal(t, "gateway_key_changed", gjson.Get(detail, "category").String())
				require.NotContains(t, detail, "call_ci_lab_example")
			}
		})
	}
}
