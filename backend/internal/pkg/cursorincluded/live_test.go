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

func TestIncludedLiveStreamDeltas(t *testing.T) {
	key := liveAPIKey(t)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	body := []byte(`{"model":"grok-4.7","messages":[{"role":"user","content":"Think briefly about 20+22. Then write the numbers from 1 to 12 separated by single spaces, and end with the exact token STREAM-MARK-47."}]}`)
	inference, err := cursorcloud.ParseInference(body, false, "grok-4.7")
	if err != nil {
		t.Fatal(err)
	}
	type piece struct {
		at   time.Time
		kind string
		n    int
	}
	var pieces []piece
	start := time.Now()
	run, usage, err := RunObserved(ctx, key, inference.Agent, nil, func(d Delta) error {
		if d.Thinking != "" {
			pieces = append(pieces, piece{time.Now(), "thinking", len(d.Thinking)})
		}
		if d.Text != "" {
			pieces = append(pieces, piece{time.Now(), "text", len(d.Text)})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	text := ""
	if run.Result != nil {
		text = *run.Result
	}
	var thinkN, textN, thinkChars, textChars int
	var first, last time.Time
	for _, p := range pieces {
		if first.IsZero() {
			first = p.at
		}
		last = p.at
		switch p.kind {
		case "thinking":
			thinkN++
			thinkChars += p.n
		default:
			textN++
			textChars += p.n
		}
	}
	span := last.Sub(first)
	t.Logf("pieces=%d thinking_events=%d thinking_chars=%d text_events=%d text_chars=%d span=%s first_delta=%s reasoning_len=%d text=%q usage_out=%d",
		len(pieces), thinkN, thinkChars, textN, textChars, span, first.Sub(start), len(run.Reasoning), text, usageOut(usage))
	if !strings.Contains(text, "STREAM-MARK-47") {
		t.Fatalf("final text missing marker: %q", text)
	}
	if strings.Count(text, "STREAM-MARK-47") != 1 {
		t.Fatalf("marker repeated: %q", text)
	}
	if textN < 2 && thinkN < 2 {
		t.Fatalf("stream collapsed to a single piece: %+v", pieces)
	}
	if thinkChars == 0 || run.Reasoning == "" {
		t.Fatal("thinking was not streamed")
	}
	if textChars < len(strings.TrimSpace(text)) {
		t.Fatalf("streamed text %d shorter than final %d", textChars, len(text))
	}
}

func usageOut(u *cursorcloud.Usage) int {
	if u == nil {
		return -1
	}
	return u.OutputTokens
}
