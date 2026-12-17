package service

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
	"github.com/MACOS-DO/sub4api/internal/pkg/cursorincluded"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestCursorInferenceConcurrentIsolation(t *testing.T) {
	const clients = 48
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	store := newTestCursorStore()
	s := &OpenAIGatewayService{cursorKeyStore: store, httpUpstream: cursorMockTransport(nil)}
	a := cursorTestAccount()
	a.Credentials[cursorAPIKeysField] = []any{
		map[string]any{"key": "one", "max_concurrency": 64},
		map[string]any{"key": "two", "max_concurrency": 64},
	}
	start := make(chan struct{})
	ready := make(chan struct{}, clients)
	var workers sync.WaitGroup
	for i := range clients {
		workers.Go(func() {
			tag := fmt.Sprintf("answer-%03d", i)
			body := fmt.Sprintf(`{"model":"grok-4.6","stream":true,"input":%q}`, tag)
			var first string
			var attempts int
			reply := cursorReplayPost(ctx, s, a, int64(i+1), body,
				func(_ context.Context, key string, req cursorcloud.CreateAgentRequest, _ func() error, delta func(cursorincluded.Delta) error) (cursorcloud.Run, *cursorcloud.Usage, error) {
					attempts++
					if !strings.Contains(req.Prompt.Text, tag) || req.CallerKeyID != int64(i+1) {
						t.Error("mixed requests")
					}
					if attempts == 1 {
						first = key
						if err := delta(cursorincluded.Delta{Thinking: "discard-thinking", Text: "discard-text"}); err != nil {
							t.Error(err)
						}
						ready <- struct{}{}
						select {
						case <-start:
						case <-ctx.Done():
							return cursorcloud.Run{}, nil, ctx.Err()
						}
						return cursorcloud.Run{Status: "ERROR"}, nil, cursorcloud.IncludedStreamFailure(
							cursorcloud.IncludedStageTerminal, "sdk_status", "ERROR", 75, cursorcloud.ProviderError(200, "", ""))
					}
					if first == key || attempts != 2 {
						t.Error("wrong key or too many attempts")
					}
					return cursorcloud.Run{ID: tag, Status: "FINISHED", Result: &tag},
						&cursorcloud.Usage{InputTokens: i + 1, OutputTokens: 3, TotalTokens: i + 4}, delta(cursorincluded.Delta{Text: tag})
				})
			if reply.err != nil || attempts != 2 || reply.result == nil || reply.result.RequestID != tag || reply.result.Usage.InputTokens != i+1 {
				t.Errorf("unexpected result for %s: attempts=%d err=%v", tag, attempts, reply.err)
				return
			}
			wire := reply.w.Body.String()
			if strings.Contains(wire, "discard") || strings.Contains(wire, "response.failed") ||
				strings.Count(wire, "event: response.created") != 1 || strings.Count(wire, "event: response.completed") != 1 {
				t.Errorf("invalid SSE lifecycle for %s", tag)
			}
			for _, line := range strings.Split(wire, "\n") {
				e := gjson.Parse(strings.TrimPrefix(line, "data: "))
				if e.Get("type").String() == "response.output_text.delta" && e.Get("delta").String() != tag {
					t.Errorf("mixed answer for %s", tag)
				}
			}
		})
	}
	for range clients {
		select {
		case <-ready:
		case <-ctx.Done():
			workers.Wait()
			t.Fatal("not all first attempts were admitted")
		}
	}
	close(start)
	workers.Wait()
	require.Len(t, store.windows, 2)
	for _, w := range store.windows {
		require.Empty(t, w.Leases)
		require.Len(t, w.Starts, clients)
	}
}
