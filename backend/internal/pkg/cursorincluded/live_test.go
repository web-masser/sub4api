//go:build cursor_live

package cursorincluded

import (
	"context"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
)

func TestIncludedLiveGrok47(t *testing.T) {
	key := liveAPIKey(t)
	_ = os.Remove(liveResultPath())
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	chat := []byte(`{"model":"grok-4.7","messages":[{"role":"user","content":"Reply with the single word ok."}],"max_tokens":16}`)
	responses := []byte(`{"model":"grok-4.7","input":[{"role":"user","content":"Reply with the single word ok."}]}`)
	for _, tc := range []struct {
		name      string
		body      []byte
		responses bool
	}{
		{name: "chat", body: chat},
		{name: "responses", body: responses, responses: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inference, err := cursorcloud.ParseInference(tc.body, tc.responses, "grok-4.7")
			if err != nil {
				t.Fatal(err)
			}
			run, usage, err := Run(ctx, key, inference.Agent, nil)
			if err != nil {
				t.Fatal(err)
			}
			if run.Status != "FINISHED" || run.Result == nil || strings.TrimSpace(*run.Result) == "" {
				t.Fatalf("run = %+v", run)
			}
			if usage == nil || usage.TotalTokens <= 0 || usage.OutputTokens <= 0 {
				t.Fatalf("usage = %+v", usage)
			}
			t.Logf("status=%s output_tokens=%d total_tokens=%d text=%q", run.Status, usage.OutputTokens, usage.TotalTokens, strings.TrimSpace(*run.Result))
			recordLiveResult(tc.name, run.Status, strings.TrimSpace(*run.Result), usage.OutputTokens, usage.TotalTokens)
		})
	}
}

func recordLiveResult(name, status, text string, output, total int) {
	line := name + "\t" + status + "\toutput=" + itoa(output) + "\ttotal=" + itoa(total) + "\t" + text + "\n"
	f, err := os.OpenFile(liveResultPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.WriteString(line)
}

func liveResultPath() string {
	return os.TempDir() + "\\cursor-included-live-result.txt"
}

func itoa(n int) string {
	return strconv.Itoa(n)
}

func liveAPIKey(t *testing.T) string {
	t.Helper()
	key := strings.TrimSpace(os.Getenv("CURSOR_API_KEY"))
	if key == "" {
		path := strings.TrimSpace(os.Getenv("CURSOR_API_KEY_FILE"))
		if path != "" {
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			key = strings.TrimSpace(string(raw))
		}
	}
	if key == "" {
		t.Fatal("CURSOR_API_KEY is required")
	}
	return key
}
