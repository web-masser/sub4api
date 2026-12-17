package cursorincluded

import (
	"bytes"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

// An ERROR status alone is not sufficient when a later event contradicts
// it or carries billing counters that cannot be reconciled.
func TestCursorInferenceTerminalEvidence(t *testing.T) {
	for _, tc := range []struct {
		name  string
		frame string
	}{
		{"running_after_error", `{"sdkMessage":{"type":"status","message":{"status":"RUNNING"}}}`},
		{"canceled_after_error", `{"result":{"status":"CANCELLED"}}`},
		{"partial_usage", `{"sdkMessage":{"type":"usage","message":{"inputTokens":42}}}`},
		{"invalid_usage", `{"result":{"status":"ERROR","usage":{"inputTokens":42,"outputTokens":1,"totalTokens":3}}}`},
		{"different_run", `{"result":{"status":"ERROR","runId":"other"}}`},
		{"other_usage", `{"result":{"status":"ERROR","runId":"other","usage":{"inputTokens":23,"outputTokens":4}}}`},
		{"done_mismatch", `{"done":{"runId":"other"}}`},
		{"finished_after_error", `{"result":{"status":"FINISHED","text":"not-a-success"}}`},
		{"incomplete_step", `{"interactionUpdate":{"type":"model-call-completed","update":{"usage":{"outputTokens":2}}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stream sdkStream
			stream.accept([]byte(`{"sdkMessage":{"type":"status","message":{"runId":"first","status":"ERROR"}}}`))
			stream.accept([]byte(tc.frame))
			_, _, usage, _, _, err := stream.finish()
			require.Error(t, err)
			require.Nil(t, usage)
			_, retry := BareInferenceFailure(err)
			require.False(t, retry, "unsafe automatic resend: %v", err)
		})
	}
}

func TestCursorInferenceInvalidEndEnvelope(t *testing.T) {
	for _, tc := range []struct {
		flags byte
		frame string
	}{{2, `[]`}, {2, `{"error":"private"}`}, {3, `{}`}, {6, `{}`}} {
		rec := httptest.NewRecorder()
		writeFrame(rec, 0, []byte(`{"sdkMessage":{"type":"status","message":{"status":"ERROR"}}}`))
		writeFrame(rec, tc.flags, []byte(tc.frame))
		n, ended, err := readConnectFrames(bytes.NewReader(rec.Body.Bytes()), nil)
		require.Equal(t, 1, n)
		require.Error(t, err)
		require.False(t, ended)
		require.NotContains(t, err.Error(), "private")
	}
}
