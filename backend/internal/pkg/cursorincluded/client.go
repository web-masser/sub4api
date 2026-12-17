package cursorincluded

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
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
		return cursorcloud.Run{}, nil, cursorcloud.WrapIncludedFailure(cursorcloud.IncludedStageConfiguration, "bridge_startup", err)
	}
	run, usage, err := runAt(ctx, ep, apiKey, req, pulse, onDelta)
	if err != nil && !errors.Is(err, ErrInvalidToolOutput) && !errors.Is(err, ErrRoundStore) {
		err = cursorcloud.WrapIncludedFailure(cursorcloud.IncludedStageToolCallback, "tool_round", err)
	}
	return run, usage, err
}

type bridgeEndpoint struct {
	url   string
	token string
	http  *http.Client
}

func runOnce(ctx context.Context, ep bridgeEndpoint, apiKey string, req cursorcloud.CreateAgentRequest, pulse func() error, onDelta func(Delta) error, tools *toolRun) (cursorcloud.Run, *cursorcloud.Usage, error) {
	invalid := func(err error) (cursorcloud.Run, *cursorcloud.Usage, error) {
		return cursorcloud.Run{}, nil, cursorcloud.WrapIncludedFailure(cursorcloud.IncludedStageConfiguration, "request_build", err)
	}
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return invalid(errors.New("missing Cursor API key"))
	}
	if req.Model == nil || strings.TrimSpace(req.Model.ID) == "" {
		return invalid(errors.New("included run requires an explicit model"))
	}
	images, err := includedSDKImages(req.Prompt.Images)
	if err != nil {
		return invalid(err)
	}
	prompt := req.Prompt.Text
	if strings.TrimSpace(prompt) == "" {
		return invalid(errors.New("empty prompt"))
	}
	model := *req.Model
	if UsesIncluded(model.ID) || len(model.Params) == 0 {
		model.Params = IncludedParams(model.ID)
	}
	// Cursor executes the caller-declared filesystem tools in its own workspace.
	// The gateway does not receive that workspace root as a reliable field, so
	// never advertise a gateway temp directory as the agent's project cwd.
	local := map[string]any{
		"cwd":             []string{},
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
		return invalid(err)
	}
	created, err := ep.postJSON(ctx, "/sdk.v1.SdkAgentService/CreateAgent", body)
	if err != nil {
		return cursorcloud.Run{}, nil, cursorcloud.WrapIncludedFailure(cursorcloud.IncludedStageCreateAgent, "bridge_http", err)
	}
	agentID := gjson.GetBytes(created, "agentId").String()
	if agentID == "" {
		return cursorcloud.Run{}, nil, cursorcloud.WrapIncludedFailure(
			cursorcloud.IncludedStageCreateAgent, "bridge_protocol", errors.New("included bridge did not return an agent id"),
		)
	}
	if tools != nil {
		activeAgents.Store(agentID, tools)
		defer activeAgents.Delete(agentID)
	}
	defer ep.closeAgent(agentID)

	message := map[string]any{"text": prompt}
	if len(images) > 0 {
		message["images"] = images
	}
	sendBody, err := json.Marshal(map[string]any{
		"agentId": agentID,
		"message": message,
		"options": map[string]any{
			// Default is false. Without this the bridge emits only the
			// finished message, so Cursor paints the answer in one shot and
			// never receives thinking deltas.
			"enableDeltas": true,
			"local":        map[string]any{"force": true},
		},
	})
	if err != nil {
		return invalid(err)
	}
	var stream sdkStream
	stream.agentID = agentID
	var steps completedSteps
	ended, err := ep.postStream(ctx, "/sdk.v1.SdkAgentService/Send", sendBody, pulse, func(frame []byte) error {
		logLiveFrame(frame)
		if gjson.GetBytes(frame, "interactionUpdate.type").String() == "model-call-completed" {
			u := steps.accept(gjson.GetBytes(frame, "interactionUpdate.update"))
			if tools != nil && u != nil {
				tools.addStepUsage(u)
			}
		}
		textDelta, thinkDelta := stream.accept(frame)
		if onDelta == nil || (textDelta == "" && thinkDelta == "") {
			return nil
		}
		return onDelta(Delta{Thinking: thinkDelta, Text: textDelta})
	})
	text, thinking, usage, runID, status, frameErr := stream.finish()
	if frameErr != nil || err != nil {
		if signal, ok := ctx.Value(failureSignalKey{}).(*atomic.Bool); ok {
			signal.Store(true)
		}
	}
	// Do not add step totals to a cumulative report. If it is missing,
	// pass the confirmed cumulative steps through the same remainingUsage
	// calculation as a normal report, including on a failed stream.
	if (usage == nil || usage.TotalTokens == 0) && steps.total.TotalTokens > 0 {
		usage = &steps.total
	}
	if f, ok := cursorcloud.IncludedFailureOf(frameErr); ok && canInspectFailedRun(f) &&
		err == nil && ended && req.Responses && onDelta != nil && len(req.ToolOutputs) == 0 && ctx.Err() == nil {
		runID = firstNonEmpty(runID, stream.doneID)
		if runID != "" {
			usage, frameErr = ep.inspectFailedRun(ctx, agentID, runID, usage, frameErr, f.Frames)
		}
	}
	if runID == "" {
		runID = agentID
	}
	run := cursorcloud.Run{ID: runID, AgentID: agentID, Status: status, Result: &text, Reasoning: thinking}
	if err != nil || frameErr != nil {
		run.Status = "ERROR"
		// The preferred diagnostic can be the SDK error even if delivery
		// failed too. Never treat such a stream as a clean terminal result.
		var sdkErr *cursorcloud.IncludedError
		if (err != nil || !ended) && errors.As(frameErr, &sdkErr) {
			sdkErr.Failure.ReadFailed = true
		}
		err = cursorcloud.WrapIncludedFailure(cursorcloud.IncludedStageSend, "bridge_http", err)
		return run, usage, preferredFailure(frameErr, err)
	}
	if strings.TrimSpace(text) == "" {
		return run, usage, cursorcloud.IncludedStreamFailure(
			cursorcloud.IncludedStageTerminal, "sdk_result", status, stream.frames, errors.New("included run finished without text"),
		)
	}
	if usage == nil {
		return run, nil, cursorcloud.IncludedStreamFailure(
			cursorcloud.IncludedStageUsage, "sdk_result", status, stream.frames, errors.New("included run finished without token usage"),
		)
	}
	return run, usage, nil
}

// includedSDKImages encodes the local SDK's UserMessage image representation.
// The SDK protocol only accepts URL-backed images on cloud-routed agents.
func includedSDKImages(images []cursorcloud.Image) ([]map[string]any, error) {
	if len(images) == 0 {
		return nil, nil
	}
	out := make([]map[string]any, 0, len(images))
	for i, image := range images {
		if image.URL != "" {
			return nil, errors.New("included channel requires inline image data; HTTP image URLs are not supported by the local SDK")
		}
		if image.Data == "" || image.MIMEType == "" {
			return nil, fmt.Errorf("included image %d is missing image data or MIME type", i+1)
		}
		out = append(out, map[string]any{
			"data": map[string]string{
				"data":     image.Data,
				"mimeType": image.MIMEType,
			},
		})
	}
	return out, nil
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
		return nil, bridgeResponseError(resp, raw)
	}
	if gjson.GetBytes(raw, "code").Exists() || gjson.GetBytes(raw, "error").IsObject() {
		return nil, bridgeError(http.StatusOK, raw)
	}
	return raw, nil
}

func (ep bridgeEndpoint) postStream(ctx context.Context, path string, payload []byte, pulse func() error, onFrame func([]byte) error) (bool, error) {
	var framed bytes.Buffer
	framed.WriteByte(0)
	var n [4]byte
	binary.BigEndian.PutUint32(n[:], uint32(len(payload)))
	framed.Write(n[:])
	framed.Write(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ep.url+path, &framed)
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "Bearer "+ep.token)
	req.Header.Set("Content-Type", "application/connect+json")
	req.Header.Set("Connect-Protocol-Version", "1")
	if pulse != nil {
		// Cover a slow first header as well as gaps between frames. Join the
		// writer before the handler can send its terminal event or be reused.
		pulseCtx, stopPulse := context.WithCancel(ctx)
		req = req.WithContext(pulseCtx)
		done := make(chan struct{})
		defer func() {
			stopPulse()
			<-done
		}()
		go func() {
			defer close(done)
			ticker := time.NewTicker(10 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-pulseCtx.Done():
					return
				case <-ticker.C:
					if pulse() != nil {
						stopPulse()
						return
					}
				}
			}
		}()
	}
	resp, err := ep.http.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return false, bridgeResponseError(resp, raw)
	}
	_, ended, err := readConnectFrames(resp.Body, onFrame)
	return ended, err
}

func bridgeResponseError(resp *http.Response, raw []byte) error {
	e := bridgeError(resp.StatusCode, raw)
	e.RetryAfter = cursorcloud.RetryAfter(resp.Header.Get("Retry-After"), time.Now())
	return e
}

func bridgeError(status int, raw []byte) *cursorcloud.HTTPError {
	return cursorcloud.DecodeProviderError(status, raw)
}

// A generic trailer or EOF must not replace more specific SDK feedback.
// Conversely, a status of RUNNING alone is not a better explanation than a
// transport failure. Keep exactly one cause so key feedback is applied once.
func preferredFailure(first, next error) error {
	if first == nil {
		return next
	}
	if next == nil {
		return first
	}
	priority := func(err error) int {
		f, _ := cursorcloud.IncludedFailureOf(err)
		switch f.Category {
		case "quota_exhausted":
			return 6
		case "billing_required", "rate_limited":
			return 5
		case "incomplete_run":
			return 0
		case "unclassified", "bridge_error":
			if f.ProviderCode != "" || f.Source == "sdk_message_error" || f.Source == "sdk_error_event" {
				return 2
			}
			return 1
		case "sdk_internal", "stream_interrupted", "provider_http_error":
			return 2
		default:
			return 3
		}
	}
	if priority(next) > priority(first) {
		return next
	}
	return first
}

func readConnectFrames(r io.Reader, onFrame func([]byte) error) (int, bool, error) {
	hdr := make([]byte, 5)
	frames := 0
	fail := func(source string, err error) (int, bool, error) {
		return frames, false, cursorcloud.IncludedStreamFailure(cursorcloud.IncludedStageConnectRead, source, "", frames, err)
	}
	for {
		if _, err := io.ReadFull(r, hdr); err != nil {
			if err == io.EOF && frames > 0 {
				return frames, false, nil
			}
			return fail("connect_header", err)
		}
		n := binary.BigEndian.Uint32(hdr[1:])
		if n > 8<<20 {
			return fail("connect_protocol", errors.New("included bridge frame is too large"))
		}
		buf := make([]byte, n)
		if _, err := io.ReadFull(r, buf); err != nil {
			return fail("connect_payload", err)
		}
		if !gjson.ValidBytes(buf) {
			return fail("connect_protocol", errors.New("invalid JSON frame"))
		}
		flags := hdr[0]
		if (flags != 0 && flags != 2) || !gjson.ParseBytes(buf).IsObject() {
			return fail("connect_protocol", errors.New("invalid Connect envelope"))
		}
		if flags&0x02 != 0 {
			if problem := gjson.GetBytes(buf, "error"); problem.Exists() && problem.Type != gjson.Null {
				if !problem.IsObject() {
					return fail("connect_protocol", errors.New("invalid Connect trailer"))
				}
				return fail("connect_trailer", bridgeError(http.StatusOK, buf))
			}
			return frames, true, nil
		}
		if onFrame != nil {
			if err := onFrame(buf); err != nil {
				return fail("delta_delivery", err)
			}
		}
		frames++
	}
}

// Read only explicit failure fields. Some SDK versions emit a default
// error enum or an empty error object on successful progress messages.
func sdkFailureFields(node gjson.Result) (code, message string) {
	nested := node.Get("error")
	code = firstNonEmpty(node.Get("errorCode").String(), node.Get("error_code").String(), nested.Get("code").String())
	switch strings.ToUpper(code) {
	case "0", "OK", "NONE", "UNSPECIFIED", "ERROR_CODE_UNSPECIFIED":
		code = ""
	}
	message = firstNonEmpty(node.Get("errorMessage").String(), node.Get("error_message").String(), nested.Get("message").String())
	if message == "" && nested.Type == gjson.String {
		message = nested.String()
	}
	return code, message
}

// An SDK Send may span many tool rounds and tens of thousands of events.
// Reduce it once as frames arrive; do not retain and reparse the entire
// transport stream during terminal processing or cancellation.
type sdkStream struct {
	text, thinking        strings.Builder
	runID, status, source string
	agentID, doneID       string
	retryBlocked          string
	usage                 *cursorcloud.Usage
	frames                int
	sawLive, failed       bool
	failure               error
}

func (s *sdkStream) record(err error) {
	e := cursorcloud.IncludedStreamFailure(cursorcloud.IncludedStageTerminal, s.source, s.status, s.frames, err)
	s.failure = preferredFailure(s.failure, e)
}

func (s *sdkStream) accept(frame []byte) (string, string) {
	s.frames++
	if agent := gjson.GetBytes(frame, "done.agentId").String(); s.agentID != "" && agent != "" && agent != s.agentID {
		s.retryBlocked = "agent_mismatch"
	}
	if id := gjson.GetBytes(frame, "done.runId").String(); id != "" {
		if (s.runID != "" && s.runID != id) || (s.doneID != "" && s.doneID != id) {
			s.retryBlocked = "run_mismatch"
		}
		s.doneID = id
	}
	if id := firstNonEmpty(
		gjson.GetBytes(frame, "result.runId").String(),
		gjson.GetBytes(frame, "result.result.runId").String(),
		gjson.GetBytes(frame, "sdkMessage.message.run_id").String(),
		gjson.GetBytes(frame, "sdkMessage.message.runId").String(),
	); id != "" {
		if (s.runID != "" && s.runID != id) || (s.doneID != "" && s.doneID != id) {
			s.retryBlocked = "run_mismatch"
			// Never assign a different run's counters or content to the
			// original failed request.
			if s.failed {
				return "", ""
			}
		}
		s.runID = id
	}
	if status := firstNonEmpty(
		gjson.GetBytes(frame, "result.status").String(),
		gjson.GetBytes(frame, "result.result.status").String(),
		gjson.GetBytes(frame, "sdkMessage.message.status").String(),
	); status != "" {
		if s.failed && !failedSDKStatus(status) && failedSDKStatus(s.status) {
			s.retryBlocked = "conflicting_status"
		}
		s.status = status
		s.failed = s.failed || failedSDKStatus(status)
	}
	if u := usageFrom(frame); u != nil {
		// A bridge may serialize a final default (all-zero) usage
		// message. It must not erase an earlier confirmed report.
		if s.usage == nil || u.TotalTokens > 0 {
			s.usage = u
		}
	} else if s.retryBlocked == "" && hasUsageEvidence(frame) {
		s.retryBlocked = "incomplete_usage"
	}
	if gjson.GetBytes(frame, "error").IsObject() {
		s.source, s.failed = "sdk_error_event", true
		s.record(bridgeError(http.StatusOK, frame))
		return "", ""
	}
	if typ := gjson.GetBytes(frame, "sdkMessage.type").String(); typ == "status" || typ == "error" {
		s.source = "sdk_status"
		m := gjson.GetBytes(frame, "sdkMessage.message")
		code, msg := sdkFailureFields(m)
		failedStatus := strings.Contains(strings.ToUpper(s.status), "ERROR") || strings.Contains(strings.ToUpper(s.status), "FAILED")
		if typ == "error" || failedStatus {
			code = firstNonEmpty(code, m.Get("code").String())
		}
		if typ == "error" {
			s.source = "sdk_message_error"
			if m.Type == gjson.String {
				msg = m.String()
			}
		}
		explicit := typ == "error" || msg != "" || (s.status == "" && code != "")
		s.failed = s.failed || explicit
		// Progress such as "waiting for rate limit" is not a rejection.
		if explicit || code != "" || s.status == "" || failedStatus {
			s.record(cursorcloud.ProviderError(http.StatusOK, code, firstNonEmpty(msg, m.Get("message").String())))
		}
	}
	if result := gjson.GetBytes(frame, "result"); result.IsObject() {
		s.source = "sdk_result"
		code, msg := sdkFailureFields(result)
		if inner := result.Get("result"); inner.IsObject() {
			innerCode, innerMsg := sdkFailureFields(inner)
			code, msg = firstNonEmpty(innerCode, code), firstNonEmpty(innerMsg, msg)
		}
		if msg != "" || (code != "" && !strings.Contains(strings.ToUpper(s.status), "FINISHED")) {
			s.record(cursorcloud.ProviderError(http.StatusOK, code, msg))
			s.failed = true
		}
		// An error result may carry diagnostic text instead of an answer.
		if s.failed || strings.HasSuffix(strings.ToUpper(s.status), "ERROR") || strings.HasSuffix(strings.ToUpper(s.status), "FAILED") {
			return "", ""
		}
	}
	return applyFrame(frame, &s.text, &s.thinking, &s.sawLive)
}

func (s *sdkStream) finish() (string, string, *cursorcloud.Usage, string, string, error) {
	f, _ := cursorcloud.IncludedFailureOf(s.failure)
	if s.failed || (s.status != "" && !strings.Contains(strings.ToUpper(s.status), "FINISHED")) || (s.status == "" && f.Category == "quota_exhausted") {
		if s.failure == nil {
			s.source = firstNonEmpty(s.source, "sdk_status")
			s.record(cursorcloud.ProviderError(http.StatusOK, "", ""))
		}
		var failure *cursorcloud.IncludedError
		if errors.As(s.failure, &failure) {
			failure.Failure.Frames = s.frames
			failure.Failure.RetryBlocked = s.retryBlocked
		}
		return s.text.String(), s.thinking.String(), s.usage, s.runID, "ERROR", s.failure
	}
	return s.text.String(), s.thinking.String(), s.usage, s.runID, "FINISHED", nil
}

// applyFrame folds one bridge frame into the running text and thinking.
// Returned strings are the new suffixes, ready to write to a streaming client.
// sawLive is set once a token arrives on interactionUpdate. After that, the
// sdkMessage copy of the same token is ignored. enableDeltas emits both, and
// appending both prints every character twice.
func applyFrame(frame []byte, textAcc, thinkAcc *strings.Builder, sawLive *bool) (textDelta, thinkDelta string) {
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
func adoptResult(acc *strings.Builder, result string) string {
	if !strings.HasPrefix(result, acc.String()) {
		return ""
	}
	return takeNew(acc, result)
}

func takeNew(acc *strings.Builder, next string) string {
	// An identical or growing snapshot contributes only its unseen suffix.
	// A shorter token matching the opening of the text is still a delta.
	next = strings.TrimPrefix(next, acc.String())
	acc.WriteString(next)
	return next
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

func failedSDKStatus(status string) bool {
	switch strings.TrimPrefix(strings.ToUpper(strings.TrimSpace(status)), "RUN_LIFECYCLE_STATUS_") {
	case "ERROR", "FAILED":
		return true
	}
	return false
}

// A partial or malformed report is not billable, but it is also not proof
// that the run was unmetered. Keep both decisions independent.
func hasUsageEvidence(frame []byte) bool {
	if !bytes.Contains(frame, []byte(`"usage"`)) {
		return false
	}
	if gjson.GetBytes(frame, "sdkMessage.type").String() == "usage" {
		return true
	}
	if node := gjson.GetBytes(frame, "interactionUpdate.update.usage"); node.Exists() && node.Type != gjson.Null {
		return modelCallUsage(node) == nil
	}
	for _, path := range []string{"result.result.usage", "sdkMessage.message.usage", "result.usage"} {
		if node := gjson.GetBytes(frame, path); node.Exists() && node.Type != gjson.Null {
			return true
		}
	}
	return false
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
	u := modelCallUsage(node)
	return u, u != nil
}

// Per Send, not per HTTP request. A repeated completion must not reappear
// as new usage after the first tool round has already been accounted for.
type completedSteps struct {
	seen  map[[32]byte]struct{}
	total cursorcloud.Usage
}

func (s *completedSteps) accept(update gjson.Result) *cursorcloud.Usage {
	u := modelCallUsage(update.Get("usage"))
	if u == nil || u.TotalTokens <= 0 {
		return nil
	}
	var identity string
	if id := strings.TrimSpace(update.Get("modelCallId").String()); id != "" {
		identity = "id:" + id
	} else {
		identity = "event:" + update.Raw
	}
	key := sha256.Sum256([]byte(identity))
	if s.seen == nil {
		s.seen = make(map[[32]byte]struct{})
	}
	if _, duplicate := s.seen[key]; duplicate {
		return nil
	}
	next := s.total
	addUsage(&next, u)
	if !usageExportedValid(next) {
		return nil
	}
	s.seen[key] = struct{}{}
	s.total = next
	return u
}

func modelCallUsage(node gjson.Result) *cursorcloud.Usage {
	if !node.Get("inputTokens").Exists() || !node.Get("outputTokens").Exists() {
		return nil
	}
	in, out := jsonInt(node.Get("inputTokens")), jsonInt(node.Get("outputTokens"))
	total := in + out // SDK completed-step input already includes the cached tokens.
	if reported := node.Get("totalTokens"); reported.Exists() {
		total = jsonInt(reported)
	}
	u, _ := disjointUsage(in, out, jsonInt(node.Get("cacheReadTokens")), jsonInt(node.Get("cacheWriteTokens")), total)
	return u
}

func jsonInt(v gjson.Result) int {
	if !v.Exists() {
		return 0
	}
	if v.Type != gjson.Number && v.Type != gjson.String {
		return -1
	}
	raw := v.Raw
	if v.Type == gjson.String {
		raw = v.String()
	}
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return -1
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
	bridgeGate = make(chan struct{}, 1)
	bridgeDone <-chan struct{}
	bridgeEP   bridgeEndpoint
	workDir    string
)

func ensureBridge(ctx context.Context) (bridgeEndpoint, error) {
	select {
	case bridgeGate <- struct{}{}:
		defer func() { <-bridgeGate }()
	case <-ctx.Done():
		return bridgeEndpoint{}, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return bridgeEndpoint{}, err
	}
	if bridgeDone != nil {
		select {
		case <-bridgeDone:
			bridgeDone = nil
		default:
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
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	lines := make(chan string, 64)
	drain := make(chan struct{})
	defer close(drain)
	scan := func(r io.Reader) {
		scanner := bufio.NewScanner(r)
		scanner.Buffer(make([]byte, 64*1024), 8<<20)
	read:
		for scanner.Scan() {
			select {
			case lines <- scanner.Text():
			case <-drain:
				break read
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
		case <-done:
			return bridgeEndpoint{}, fmt.Errorf("included bridge exited during startup%s", formatBridgeNotes(notes))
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
			ep := bridgeEndpoint{
				url:   strings.TrimRight(info.URL, "/"),
				token: strings.TrimSpace(string(token)),
				http:  &http.Client{Timeout: 0, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
			}
			registerCtx, stop := context.WithTimeout(ctx, 5*time.Second)
			defer stop()
			if err := bindToolCallback(registerCtx, ep); err != nil {
				_ = cmd.Process.Kill()
				return bridgeEndpoint{}, cursorcloud.WrapIncludedFailure(cursorcloud.IncludedStageToolCallback, "callback_registration", err)
			}
			bridgeDone = done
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
