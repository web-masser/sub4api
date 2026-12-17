package cursorincluded

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
	"github.com/stretchr/testify/require"
)

type cursorTurnTransport func(*http.Request) (*http.Response, error)

func (f cursorTurnTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestCursorIncludedResumedTurnGetsOwnDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const agent = "test-turn-clock"
		sends := 0
		transport := cursorTurnTransport(func(req *http.Request) (*http.Response, error) {
			w := httptest.NewRecorder()
			switch {
			case strings.HasSuffix(req.URL.Path, "/CreateAgent"):
				w.WriteString(`{"agentId":"` + agent + `"}`)
			case strings.HasSuffix(req.URL.Path, "/Send"):
				sends++
				// At resume the old absolute deadline would have <3s left.
				time.Sleep(2 * time.Minute)
				v, _ := activeAgents.Load(agent)
				reply, err := v.(*toolRun).invoke(req.Context(), "lookup", "{}")
				if err != nil || reply != "value" {
					t.Errorf("callback: %q, %v", reply, err)
				}
				time.Sleep(20 * time.Second)
				if err := req.Context().Err(); err != nil {
					return nil, err
				}
				writeFrame(w, 0, []byte(`{"result":{"runId":"one","status":"FINISHED","text":"done","usage":{"inputTokens":5,"outputTokens":1,"totalTokens":6}}}`))
				writeFrame(w, 2, []byte(`{}`))
			default:
				w.WriteString(`{}`)
			}
			return w.Result(), nil
		})
		ep := bridgeEndpoint{url: "http://bridge.invalid", http: &http.Client{Transport: transport}}
		req := cursorcloud.CreateAgentRequest{
			Prompt: cursorcloud.Prompt{Text: "USER:\nget value"},
			Model:  &cursorcloud.ModelSelection{ID: "grok-4.6"},
			Tools:  []cursorcloud.ClientTool{{Name: "lookup"}},
		}
		start := time.Now()
		first, _, err := runAt(t.Context(), ep, "test", req, nil, nil)
		require.NoError(t, err)
		require.Len(t, first.ToolCalls, 1)
		time.Sleep(8*time.Minute - 3*time.Second)
		id := first.ToolCalls[0].ID
		req.ToolOutputs = map[string]string{id: "value"}
		req.Prompt.Text += "\n\nTOOL id=" + id + ":\nvalue"
		last, usage, err := runAt(t.Context(), ep, "test", req, nil, nil)
		require.NoError(t, err)
		require.Greater(t, time.Since(start), toolRunTTL)
		require.Equal(t, "done", *last.Result)
		require.Equal(t, 6, usage.TotalTokens)
		require.Equal(t, 1, sends)
	})
}

func TestCursorIncludedActiveTurnStillHasDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		r := &toolRun{ctx: ctx, cancel: cancel, events: make(chan turnEvent)}
		start := time.Now()
		_, _, err := r.next(t.Context(), cursorcloud.CreateAgentRequest{}, nil, nil)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, toolRunTTL, time.Since(start))
		require.ErrorIs(t, ctx.Err(), context.Canceled)
		detail, ok := cursorcloud.IncludedFailureOf(err)
		require.True(t, ok)
		require.Equal(t, "tool_turn_context", detail.Source)
	})
}
