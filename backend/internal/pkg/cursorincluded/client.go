package cursorincluded

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
	"github.com/tidwall/gjson"
)

// Endpoint is the gateway record for a run billed on the included pool.
// Cloud Agents (POST /v1/agents) are a different channel and require on-demand.
const Endpoint = "cursor-sdk:included"

// UsesIncluded reports models whose gateway runs must draw the included pool
// through the local SDK, not Background Agents.
func UsesIncluded(model string) bool {
	return cursorcloud.IncludedModel(model)
}

// IncludedParams is the non-Max, Fast-off selection that stays on the included
// pool. grok-4.7's catalog default is 500k Fast, which is not that selection.
func IncludedParams(model string) []cursorcloud.ModelParam {
	switch strings.ToLower(strings.TrimSpace(model)) {
	case "grok-4.7":
		return []cursorcloud.ModelParam{
			{ID: "context", Value: "256k"},
			{ID: "reasoning_effort", Value: "medium"},
			{ID: "fast", Value: "false"},
		}
	case "grok-4.6", "grok-4.5":
		return []cursorcloud.ModelParam{
			{ID: "effort", Value: "medium"},
			{ID: "fast", Value: "false"},
		}
	default:
		return nil
	}
}

// Run sends one prompt through the local SDK bridge and waits for the final text.
func Run(ctx context.Context, apiKey string, req cursorcloud.CreateAgentRequest, pulse func() error) (cursorcloud.Run, *cursorcloud.Usage, error) {
	return RunObserved(ctx, apiKey, req, pulse, nil)
}

// Delta is one new piece of assistant text or thinking. The bridge sometimes
// sends a growing snapshot; Text and Thinking are only the unseen suffix.
type Delta struct {
	Thinking string
	Text     string
}

// RunObserved is Run plus a callback invoked as each text or thinking piece arrives.
// A nil callback waits for the final text, same as Run.
func RunObserved(ctx context.Context, apiKey string, req cursorcloud.CreateAgentRequest, pulse func() error, onDelta func(Delta) error) (cursorcloud.Run, *cursorcloud.Usage, error) {
	ep, err := ensureBridge(ctx)
	if err != nil {
		return cursorcloud.Run{}, nil, err
	}
	return runAt(ctx, ep, apiKey, req, pulse, onDelta)
}

type bridgeEndpoint struct {
	url   string
	token string
	http  *http.Client
}

func runOnce(ctx context.Context, ep bridgeEndpoint, apiKey string, req cursorcloud.CreateAgentRequest, pulse func() error, onDelta func(Delta) error, tools *toolRun) (cursorcloud.Run, *cursorcloud.Usage, error) {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return cursorcloud.Run{}, nil, errors.New("missing Cursor API key")
	}
	if req.Model == nil || strings.TrimSpace(req.Model.ID) == "" {
		return cursorcloud.Run{}, nil, errors.New("included run requires an explicit model")
	}
	if len(req.Prompt.Images) > 0 {
		return cursorcloud.Run{}, nil, errors.New("included channel accepts text only")
	}
	prompt := req.Prompt.Text
	if strings.TrimSpace(prompt) == "" {
		return cursorcloud.Run{}, nil, errors.New("empty prompt")
	}
	model := *req.Model
	if UsesIncluded(model.ID) || len(model.Params) == 0 {
		model.Params = IncludedParams(model.ID)
	}
	// Never use a deployment directory or an earlier user's SDK workspace as
	// project context. The actual project is owned by the OpenAI client.
	cwd, err := os.MkdirTemp("", "cursor-included-turn-")
	if err != nil {
		return cursorcloud.Run{}, nil, err
	}
	defer os.RemoveAll(cwd)
	local := map[string]any{
		"cwd":             []string{cwd},
		"settingSources":  []string{},
		"autoReview":      false,
		"loadParentRules": false,
		"sandboxOptions":  map[string]any{"enabled": false},
	}
	options := map[string]any{
		"apiKey": apiKey,
		"model":  model,
		"local":  local,
	}
	// The SDK exposes local.customTools through its "mcp" capability. An
	// empty allowlist disables those callbacks as well as the built-in tools.
	// Never enable the bridge's own file/shell tools for a remote editor.
	names := []string{}
	hasTools := len(req.Tools) > 0 && !req.DisableLocalTools && req.ToolChoice != "none"
	if hasTools {
		names = append(names, "mcp")
		local["customTools"] = customToolDefs(req.Tools)
	}
	options["tools"] = map[string]any{"names": names}
	body, err := json.Marshal(map[string]any{"options": options})
	if err != nil {
		return cursorcloud.Run{}, nil, err
	}
	created, err := ep.postJSON(ctx, "/sdk.v1.SdkAgentService/CreateAgent", body)
	if err != nil {
		return cursorcloud.Run{}, nil, err
	}
	agentID := gjson.GetBytes(created, "agentId").String()
	if agentID == "" {
		return cursorcloud.Run{}, nil, errors.New("included bridge did not return an agent id")
	}
	if tools != nil {
		activeAgents.Store(agentID, tools)
		defer activeAgents.Delete(agentID)
	}
	defer ep.closeAgent(agentID)

	sendBody, err := json.Marshal(map[string]any{
		"agentId": agentID,
		"message": map[string]string{"text": prompt},
		"options": map[string]any{
			// Default is false. Without this the bridge emits only the
			// finished message, so Cursor paints the answer in one shot and
			// never receives thinking deltas.
			"enableDeltas": true,
			"local":        map[string]any{"force": true},
		},
	})
	if err != nil {
		return cursorcloud.Run{}, nil, err
	}
	var textAcc, thinkAcc string
	var sawLive bool
	frames, err := ep.postStream(ctx, "/sdk.v1.SdkAgentService/Send", sendBody, pulse, func(frame []byte) error {
		logLiveFrame(frame)
		if tools != nil && gjson.GetBytes(frame, "interactionUpdate.type").String() == "model-call-completed" {
			if u := modelCallUsage(gjson.GetBytes(frame, "interactionUpdate.update.usage")); u != nil {
				tools.addStepUsage(u)
			}
		}
		textDelta, thinkDelta := applyFrame(frame, &textAcc, &thinkAcc, &sawLive)
		if onDelta == nil || (textDelta == "" && thinkDelta == "") {
			return nil
		}
		return onDelta(Delta{Thinking: thinkDelta, Text: textDelta})
	})
	if err != nil {
		return cursorcloud.Run{ID: agentID, AgentID: agentID}, nil, err
	}
	text, thinking, usage, runID, status, err := finishFromFrames(frames)
	if runID == "" {
		runID = agentID
	}
	run := cursorcloud.Run{ID: runID, AgentID: agentID, Status: status, Result: &text, Reasoning: thinking}
	if err != nil {
		return run, usage, err
	}
	if strings.TrimSpace(text) == "" {
		return run, usage, errors.New("included run finished without text")
	}
	if usage == nil {
		return run, nil, errors.New("included run finished without token usage")
	}
	return run, usage, nil
}

func (ep bridgeEndpoint) closeAgent(agentID string) {
	body, err := json.Marshal(map[string]string{"agentId": agentID})
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _ = ep.postJSON(ctx, "/sdk.v1.SdkAgentService/CloseAgent", body)
}

func (ep bridgeEndpoint) postJSON(ctx context.Context, path string, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ep.url+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+ep.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connect-Protocol-Version", "1")
	resp, err := ep.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, bridgeError(resp.StatusCode, raw)
	}
	if msg := gjson.GetBytes(raw, "message").String(); gjson.GetBytes(raw, "code").Exists() && msg != "" {
		return nil, errors.New(msg)
	}
	return raw, nil
}

func (ep bridgeEndpoint) postStream(ctx context.Context, path string, payload []byte, pulse func() error, onFrame func([]byte) error) ([][]byte, error) {
	var framed bytes.Buffer
	framed.WriteByte(0)
	var n [4]byte
	binary.BigEndian.PutUint32(n[:], uint32(len(payload)))
	framed.Write(n[:])
	framed.Write(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ep.url+path, &framed)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+ep.token)
	req.Header.Set("Content-Type", "application/connect+json")
	req.Header.Set("Connect-Protocol-Version", "1")
	resp, err := ep.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, bridgeError(resp.StatusCode, raw)
	}
	pulseCtx, stopPulse := context.WithCancel(ctx)
	defer stopPulse()
	if pulse != nil {
		go func() {
			ticker := time.NewTicker(10 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-pulseCtx.Done():
					return
				case <-ticker.C:
					if pulse() != nil {
						return
					}
				}
			}
		}()
	}
	return readConnectFrames(resp.Body, onFrame)
}

func bridgeError(status int, raw []byte) error {
	msg := strings.TrimSpace(gjson.GetBytes(raw, "message").String())
	if msg == "" {
		msg = strings.TrimSpace(gjson.GetBytes(raw, "error.message").String())
	}
	if msg == "" {
		msg = "included bridge request failed"
	}
	return fmt.Errorf("included bridge HTTP %d: %s", status, msg)
}

func readConnectFrames(r io.Reader, onFrame func([]byte) error) ([][]byte, error) {
	hdr := make([]byte, 5)
	var frames [][]byte
	for {
		if _, err := io.ReadFull(r, hdr); err != nil {
			if err == io.EOF && len(frames) > 0 {
				return frames, nil
			}
			return frames, err
		}
		n := binary.BigEndian.Uint32(hdr[1:])
		if n > 8<<20 {
			return frames, errors.New("included bridge frame is too large")
		}
		buf := make([]byte, n)
		if _, err := io.ReadFull(r, buf); err != nil {
			return frames, err
		}
		flags := hdr[0]
		if flags&0x02 != 0 {
			if msg := gjson.GetBytes(buf, "error.message").String(); msg != "" {
				return frames, errors.New(msg)
			}
			return frames, nil
		}
		if onFrame != nil {
			if err := onFrame(buf); err != nil {
				return frames, err
			}
		}
		frames = append(frames, buf)
	}
}

func finishFromFrames(frames [][]byte) (string, string, *cursorcloud.Usage, string, string, error) {
	var textAcc, thinkAcc, runID, status, failure string
	var usage *cursorcloud.Usage
	var sawLive bool
	for _, frame := range frames {
		if errMsg := gjson.GetBytes(frame, "error.message").String(); errMsg != "" {
			return textAcc, thinkAcc, usage, runID, status, errors.New(errMsg)
		}
		applyFrame(frame, &textAcc, &thinkAcc, &sawLive)
		if id := firstNonEmpty(
			gjson.GetBytes(frame, "result.runId").String(),
			gjson.GetBytes(frame, "result.result.runId").String(),
			gjson.GetBytes(frame, "sdkMessage.message.run_id").String(),
			gjson.GetBytes(frame, "sdkMessage.message.runId").String(),
		); id != "" {
			runID = id
		}
		if s := firstNonEmpty(
			gjson.GetBytes(frame, "result.status").String(),
			gjson.GetBytes(frame, "result.result.status").String(),
			gjson.GetBytes(frame, "sdkMessage.message.status").String(),
		); s != "" {
			status = s
		}
		if gjson.GetBytes(frame, "sdkMessage.type").String() == "status" {
			if msg := gjson.GetBytes(frame, "sdkMessage.message.message").String(); msg != "" {
				failure = msg
			}
		}
		if msg := gjson.GetBytes(frame, "result.result.errorMessage").String(); msg != "" {
			failure = msg
		}
		if u := usageFrom(frame); u != nil {
			usage = u
		}
	}
	if status == "" {
		status = "FINISHED"
	}
	if !strings.Contains(strings.ToUpper(status), "FINISHED") {
		if failure == "" {
			failure = "included run ended with status " + status
		}
		return textAcc, thinkAcc, usage, runID, "ERROR", errors.New(failure)
	}
	return textAcc, thinkAcc, usage, runID, "FINISHED", nil
}

// applyFrame folds one bridge frame into the running text and thinking.
// Returned strings are the new suffixes, ready to write to a streaming client.
// sawLive is set once a token arrives on interactionUpdate. After that, the
// sdkMessage copy of the same token is ignored. enableDeltas emits both, and
// appending both prints every character twice.
func applyFrame(frame []byte, textAcc, thinkAcc *string, sawLive *bool) (textDelta, thinkDelta string) {
	if text, thinking := interactionDeltas(frame); text != "" || thinking != "" {
		if sawLive != nil {
			*sawLive = true
		}
		if thinking != "" {
			thinkDelta += takeNew(thinkAcc, thinking)
		}
		if text != "" {
			textDelta += takeNew(textAcc, text)
		}
	}
	live := sawLive != nil && *sawLive
	typ := gjson.GetBytes(frame, "sdkMessage.type").String()
	msg := gjson.GetBytes(frame, "sdkMessage.message")
	if !live {
		switch typ {
		case "thinking", "thinking-delta", "thinking_delta":
			thinkDelta += takeNew(thinkAcc, firstPresent(
				msg.Get("text").String(),
				msg.Get("thinking").String(),
				msg.Get("delta").String(),
				msg.Get("message.text").String(),
				msg.Get("message.thinking").String(),
			))
		case "text-delta", "text_delta":
			textDelta += takeNew(textAcc, firstPresent(msg.Get("text").String(), msg.Get("delta").String()))
		}
		if extra := contentThinking(msg); extra != "" {
			thinkDelta += takeNew(thinkAcc, extra)
		}
		if text := assistantText(frame); text != "" {
			textDelta += takeNew(textAcc, text)
		} else if text := nestedAssistantText(msg); text != "" {
			textDelta += takeNew(textAcc, text)
		}
	}
	if text := resultText(frame); text != "" {
		textDelta += adoptResult(textAcc, text)
	}
	return textDelta, thinkDelta
}

// interactionDeltas reads the live token stream. The bridge sends thinking and
// assistant text as interactionUpdate frames ("thinking-delta" / "text-delta")
// while the run is still going. With enableDeltas the same tokens are also
// copied into sdkMessage, so those copies are skipped after the first live token.
func interactionDeltas(frame []byte) (text, thinking string) {
	node := gjson.GetBytes(frame, "interactionUpdate")
	if !node.Exists() {
		node = gjson.GetBytes(frame, "interaction_update")
	}
	if !node.Exists() {
		return "", ""
	}
	typ := strings.ToLower(firstNonEmpty(
		structField(node, "type"),
		structField(node.Get("update"), "type"),
	))
	update := node.Get("update")
	if !update.Exists() {
		update = node
	}
	payload := firstPresent(structField(update, "text"), structField(update, "delta"), structField(node, "text"))
	switch typ {
	case "text-delta", "text_delta":
		return payload, ""
	case "thinking-delta", "thinking_delta":
		return "", payload
	default:
		return "", ""
	}
}

// structField reads a connect JSON field. A protobuf Struct is sometimes a
// flat object and sometimes fields.<key>.stringValue.
// A token whose text is only a space is still a token. Treating it as missing
// glues the next word onto the previous one ("1" + " " + "2" became "12").
func structField(node gjson.Result, key string) string {
	if !node.Exists() {
		return ""
	}
	if v := node.Get(key); v.Exists() {
		return v.String()
	}
	if v := node.Get("fields." + key + ".stringValue"); v.Exists() {
		return v.String()
	}
	return ""
}

func nestedAssistantText(msg gjson.Result) string {
	content := msg.Get("message.content")
	if !content.IsArray() {
		content = msg.Get("content")
	}
	return joinTextParts(content)
}

func joinTextParts(content gjson.Result) string {
	if !content.IsArray() {
		return ""
	}
	var b strings.Builder
	for _, part := range content.Array() {
		switch part.Get("type").String() {
		case "text", "":
			b.WriteString(part.Get("text").String())
		}
	}
	return b.String()
}

func contentThinking(msg gjson.Result) string {
	content := msg.Get("message.content")
	if !content.IsArray() {
		content = msg.Get("content")
	}
	if !content.IsArray() {
		return ""
	}
	var b strings.Builder
	for _, part := range content.Array() {
		switch part.Get("type").String() {
		case "thinking", "reasoning", "reasoning_text", "redacted_thinking":
			b.WriteString(firstPresent(part.Get("thinking").String(), part.Get("text").String(), part.Get("reasoning").String(), part.Get("summary").String()))
		}
	}
	return b.String()
}

func resultText(frame []byte) string {
	if t := gjson.GetBytes(frame, "result.result.result").String(); t != "" {
		return t
	}
	if t := gjson.GetBytes(frame, "result.result.text").String(); t != "" {
		return t
	}
	if node := gjson.GetBytes(frame, "result.result"); node.Type == gjson.String {
		return node.String()
	}
	if node := gjson.GetBytes(frame, "result.text"); node.Type == gjson.String {
		return node.String()
	}
	return ""
}

// adoptResult keeps the final bridge text without appending it again when the
// streamed deltas already contain the answer. A divergent copy is ignored so
// the client does not see the answer twice.
func adoptResult(acc *string, result string) string {
	if result == "" || acc == nil {
		return ""
	}
	prev := *acc
	if prev == result || strings.HasPrefix(prev, result) {
		return ""
	}
	if prev == "" || strings.HasPrefix(result, prev) {
		*acc = result
		return result[len(prev):]
	}
	return ""
}

func takeNew(acc *string, next string) string {
	if next == "" {
		return ""
	}
	prev := ""
	if acc != nil {
		prev = *acc
	}
	merged := mergeStream(prev, next)
	if acc != nil {
		*acc = merged
	}
	if strings.HasPrefix(merged, prev) {
		return merged[len(prev):]
	}
	return ""
}

func mergeStream(acc, next string) string {
	if next == "" {
		return acc
	}
	if acc == "" {
		return next
	}
	if next == acc {
		return acc
	}
	// A longer value that already begins with what we have is a snapshot.
	// A short token is a delta even when it happens to be a prefix of the
	// text so far (the token "2" after "20 + 22").
	if len(next) > len(acc) && strings.HasPrefix(next, acc) {
		return next
	}
	return acc + next
}

func assistantText(frame []byte) string {
	if gjson.GetBytes(frame, "sdkMessage.type").String() != "assistant" {
		return ""
	}
	content := gjson.GetBytes(frame, "sdkMessage.message.content")
	if !content.IsArray() {
		return ""
	}
	var b strings.Builder
	for _, part := range content.Array() {
		if part.Get("type").String() == "text" || part.Get("type").String() == "" {
			b.WriteString(part.Get("text").String())
		}
	}
	return b.String()
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

// firstPresent keeps a whitespace-only token. firstNonEmpty is for ids and
// statuses, where a blank string is not a value.
func firstPresent(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func usageFrom(frame []byte) *cursorcloud.Usage {
	if gjson.GetBytes(frame, "sdkMessage.type").String() == "usage" {
		node := gjson.GetBytes(frame, "sdkMessage.message")
		if u, ok := usageFromNode(node); ok {
			return u
		}
		if u, ok := usageFromNode(node.Get("usage")); ok {
			return u
		}
	}
	for _, path := range []string{"result.result.usage", "sdkMessage.message.usage", "result.usage"} {
		node := gjson.GetBytes(frame, path)
		if u, ok := usageFromNode(node); ok {
			return u
		}
	}
	return nil
}

func usageFromNode(node gjson.Result) (*cursorcloud.Usage, bool) {
	if !node.Exists() || !node.IsObject() {
		return nil, false
	}
	in := jsonInt(node.Get("inputTokens"))
	out := jsonInt(node.Get("outputTokens"))
	cacheRead := jsonInt(node.Get("cacheReadTokens"))
	cacheWrite := jsonInt(node.Get("cacheWriteTokens"))
	total := jsonInt(node.Get("totalTokens"))
	return disjointUsage(in, out, cacheRead, cacheWrite, total)
}

func modelCallUsage(node gjson.Result) *cursorcloud.Usage {
	if !node.Get("inputTokens").Exists() || !node.Get("outputTokens").Exists() {
		return nil
	}
	in, out := jsonInt(node.Get("inputTokens")), jsonInt(node.Get("outputTokens"))
	u, _ := disjointUsage(in, out, jsonInt(node.Get("cacheReadTokens")), jsonInt(node.Get("cacheWriteTokens")), in+out)
	return u
}

func jsonInt(v gjson.Result) int {
	if !v.Exists() {
		return 0
	}
	if v.Type == gjson.Number {
		return int(v.Int())
	}
	n, err := strconv.Atoi(strings.TrimSpace(v.String()))
	if err != nil {
		return 0
	}
	return n
}

// The local SDK reports inputTokens already including cache reads, while the
// Cloud Agents usage object keeps those buckets disjoint. Billing expects the
// disjoint shape and checks that the five counters sum to totalTokens.
func disjointUsage(in, out, cacheRead, cacheWrite, total int) (*cursorcloud.Usage, bool) {
	if in < 0 || out < 0 || cacheRead < 0 || cacheWrite < 0 || total < 0 {
		return nil, false
	}
	uncached := in
	switch {
	case in+out+cacheRead+cacheWrite == total:
		uncached = in
	case in+out == total && cacheRead+cacheWrite <= in:
		uncached = in - cacheRead - cacheWrite
	default:
		return nil, false
	}
	raw, err := json.Marshal(map[string]int{
		"inputTokens":      uncached,
		"outputTokens":     out,
		"cacheWriteTokens": cacheWrite,
		"cacheReadTokens":  cacheRead,
		"totalTokens":      total,
	})
	if err != nil {
		return nil, false
	}
	var usage cursorcloud.Usage
	if json.Unmarshal(raw, &usage) != nil || !usageExportedValid(usage) {
		return nil, false
	}
	return &usage, true
}

func usageExportedValid(u cursorcloud.Usage) bool {
	if u.TotalTokens < 0 {
		return false
	}
	remaining := u.TotalTokens
	for _, count := range [...]int{u.InputTokens, u.OutputTokens, u.CacheWriteTokens, u.CacheReadTokens} {
		if count < 0 || count > remaining {
			return false
		}
		remaining -= count
	}
	return remaining == 0
}

var (
	bridgeMu   sync.Mutex
	bridgeProc *exec.Cmd
	bridgeEP   bridgeEndpoint
	workDir    string
)

func ensureBridge(ctx context.Context) (bridgeEndpoint, error) {
	bridgeMu.Lock()
	defer bridgeMu.Unlock()
	if bridgeProc != nil && bridgeProc.Process != nil && bridgeEP.url != "" {
		if bridgeProc.ProcessState == nil {
			return bridgeEP, nil
		}
	}
	bin, err := bridgeBinary()
	if err != nil {
		return bridgeEndpoint{}, err
	}
	if workDir == "" {
		dir, err := os.MkdirTemp("", "cursor-included-")
		if err != nil {
			return bridgeEndpoint{}, err
		}
		workDir = dir
	}
	cmd := exec.Command(bin, "--port", "0", "--workspace", workDir)
	cmd.Dir = workDir
	cmd.Env = os.Environ()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return bridgeEndpoint{}, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return bridgeEndpoint{}, err
	}
	if err := cmd.Start(); err != nil {
		return bridgeEndpoint{}, fmt.Errorf("start included bridge: %w", err)
	}
	go func() { _ = cmd.Wait() }()
	lines := make(chan string, 64)
	var drain atomic.Bool
	scan := func(r io.Reader) {
		scanner := bufio.NewScanner(r)
		scanner.Buffer(make([]byte, 64*1024), 8<<20)
		for scanner.Scan() {
			if drain.Load() {
				continue
			}
			select {
			case lines <- scanner.Text():
			case <-ctx.Done():
				return
			}
		}
		// A diagnostic line larger than the scanner buffer used to stop the reader.
		// The bridge then blocks on a full stderr pipe during a long prompt.
		_, _ = io.Copy(io.Discard, r)
	}
	go scan(stdout)
	go scan(stderr)
	timer := time.NewTimer(30 * time.Second)
	defer timer.Stop()
	var notes []string
	for {
		select {
		case <-ctx.Done():
			_ = cmd.Process.Kill()
			return bridgeEndpoint{}, fmt.Errorf("included bridge startup canceled: %w", ctx.Err())
		case <-timer.C:
			_ = cmd.Process.Kill()
			return bridgeEndpoint{}, fmt.Errorf("timed out starting the included bridge%s", formatBridgeNotes(notes))
		case line := <-lines:
			const marker = "cursor-sdk-bridge ready "
			i := strings.Index(line, marker)
			if i < 0 {
				if strings.TrimSpace(line) != "" {
					notes = append(notes, line)
					if len(notes) > 8 {
						notes = notes[len(notes)-8:]
					}
				}
				continue
			}
			var info struct {
				URL           string `json:"url"`
				AuthTokenFile string `json:"authTokenFile"`
			}
			if json.Unmarshal([]byte(line[i+len(marker):]), &info) != nil || info.URL == "" || info.AuthTokenFile == "" {
				_ = cmd.Process.Kill()
				return bridgeEndpoint{}, fmt.Errorf("included bridge ready line is incomplete%s", formatBridgeNotes(notes))
			}
			token, err := os.ReadFile(info.AuthTokenFile)
			if err != nil {
				_ = cmd.Process.Kill()
				return bridgeEndpoint{}, err
			}
			drain.Store(true)
			go func() {
				for range lines {
				}
			}()
			ep := bridgeEndpoint{
				url:   strings.TrimRight(info.URL, "/"),
				token: strings.TrimSpace(string(token)),
				http:  &http.Client{Timeout: 0, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
			}
			if err := bindToolCallback(ctx, ep); err != nil {
				_ = cmd.Process.Kill()
				return bridgeEndpoint{}, err
			}
			bridgeProc = cmd
			bridgeEP = ep
			return ep, nil
		}
	}
}

func formatBridgeNotes(notes []string) string {
	if len(notes) == 0 {
		return ""
	}
	return ": " + strings.Join(notes, " | ")
}

func bridgeBinary() (string, error) {
	if p := strings.TrimSpace(os.Getenv("CURSOR_SDK_BRIDGE")); p != "" {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, nil
		}
		return "", fmt.Errorf("CURSOR_SDK_BRIDGE does not point at the bridge binary")
	}
	exe, err := os.Executable()
	if err != nil {
		return "", errors.New("included bridge binary was not found; set CURSOR_SDK_BRIDGE")
	}
	dir := filepath.Dir(exe)
	for _, name := range []string{"cursor-sdk-bridge.exe", "cursor-sdk-bridge", filepath.Join("bin", "cursor-sdk-bridge.exe"), filepath.Join("bin", "cursor-sdk-bridge")} {
		p := filepath.Join(dir, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, nil
		}
	}
	return "", errors.New("included bridge binary was not found next to the server; set CURSOR_SDK_BRIDGE")
}

func logLiveFrame(frame []byte) {
	if os.Getenv("CURSOR_INCLUDED_FRAMES") != "1" {
		return
	}
	f, err := os.OpenFile(filepath.Join(os.TempDir(), "cursor-included-frames.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	rawType := gjson.GetBytes(frame, "interactionUpdate.type").String()
	sdkType := gjson.GetBytes(frame, "sdkMessage.type").String()
	_, _ = fmt.Fprintf(f, "type=%q sdkType=%q bytes=%d\n", rawType, sdkType, len(frame))
}
