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
	ep, err := ensureBridge(ctx)
	if err != nil {
		return cursorcloud.Run{}, nil, err
	}
	return runAt(ctx, ep, apiKey, req, pulse)
}

type bridgeEndpoint struct {
	url   string
	token string
	http  *http.Client
}

func runAt(ctx context.Context, ep bridgeEndpoint, apiKey string, req cursorcloud.CreateAgentRequest, pulse func() error) (cursorcloud.Run, *cursorcloud.Usage, error) {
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
	prompt := strings.TrimSpace(req.Prompt.Text)
	if prompt == "" {
		return cursorcloud.Run{}, nil, errors.New("empty prompt")
	}
	model := *req.Model
	if UsesIncluded(model.ID) || len(model.Params) == 0 {
		model.Params = IncludedParams(model.ID)
	}
	cwd, err := WorkspaceForKey(apiKey)
	if err != nil {
		return cursorcloud.Run{}, nil, err
	}
	local := map[string]any{
		"cwd":             []string{cwd},
		"autoReview":      false,
		"loadParentRules": false,
		"sandboxOptions":  map[string]any{"enabled": false},
	}
	options := map[string]any{
		"apiKey": apiKey,
		"model":  model,
		"local":  local,
	}
	// Leaving the tool list unset keeps the SDK default toolset. Client
	// functions ride on the mcp group, which is already in that set. An
	// allowlist replaces the defaults, and names:["mcp"] deletes edit,
	// read, and shell. A client tool turns off only the built-in with the
	// same job, so that call is returned instead of running in the gateway
	// workspace. edit covers the built-in Write and StrReplace tools.
	// task is removed with them because its children keep their own file and shell tools.
	var denied []string
	switch {
	case req.DisableLocalTools:
		options["tools"] = map[string]any{"names": []string{}}
	case len(req.Tools) > 0:
		local["customTools"] = customToolDefs(req.Tools)
		denied = overlappingBuiltins(req.Tools)
		if len(denied) > 0 {
			options["disallowedTools"] = denied
		}
	}
	if containsTool(denied, "edit") {
		prompt = "SYSTEM:\nFile changes belong to the API client's file tool. Call that tool and stop. Do not use a built-in editor, canvas, or shell command to write the file.\n\n" + prompt
	}
	if containsTool(denied, "shell") {
		prompt = "SYSTEM:\nCommands belong to the API client's shell tool. Call that tool and stop. Do not use a built-in shell.\n\n" + prompt
	}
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
	if len(req.Tools) > 0 {
		beginToolSession(agentID)
		defer endToolSession(agentID)
	}
	defer ep.closeAgent(agentID)

	sendBody, err := json.Marshal(map[string]any{
		"agentId": agentID,
		"message": map[string]string{"text": prompt},
		"options": map[string]any{"local": map[string]any{"force": true}},
	})
	if err != nil {
		return cursorcloud.Run{}, nil, err
	}
	frames, err := ep.postStream(ctx, "/sdk.v1.SdkAgentService/Send", sendBody, pulse)
	if err != nil {
		return cursorcloud.Run{ID: agentID, AgentID: agentID}, nil, err
	}
	text, usage, runID, status, err := finishFromFrames(frames)
	if len(req.Tools) > 0 {
		recordStreamToolCalls(agentID, frames, req.Tools)
	}
	if runID == "" {
		runID = agentID
	}
	calls := toolCallsFor(agentID)
	if len(calls) > 0 {
		// The client executes these calls. A later model error must not hide them.
		status = "FINISHED"
		err = nil
	}
	run := cursorcloud.Run{ID: runID, AgentID: agentID, Status: status, Result: &text, ToolCalls: calls}
	if err != nil {
		return run, usage, err
	}
	if strings.TrimSpace(text) == "" && len(calls) == 0 {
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

func (ep bridgeEndpoint) postStream(ctx context.Context, path string, payload []byte, pulse func() error) ([][]byte, error) {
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
	return readConnectFrames(resp.Body)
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

func readConnectFrames(r io.Reader) ([][]byte, error) {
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
		frames = append(frames, buf)
	}
}

func finishFromFrames(frames [][]byte) (string, *cursorcloud.Usage, string, string, error) {
	var text, runID, status, failure string
	var usage *cursorcloud.Usage
	for _, frame := range frames {
		if errMsg := gjson.GetBytes(frame, "error.message").String(); errMsg != "" {
			return text, usage, runID, status, errors.New(errMsg)
		}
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
		if t := gjson.GetBytes(frame, "result.result.result").String(); t != "" {
			text = t
		} else if t := gjson.GetBytes(frame, "result.result").String(); t != "" && gjson.GetBytes(frame, "result.result").Type == gjson.String {
			text = t
		}
		if t := assistantText(frame); t != "" {
			text = t
		} else if t := gjson.GetBytes(frame, "sdkMessage.message.message.content.0.text").String(); t != "" {
			text = t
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
		return text, usage, runID, "ERROR", errors.New(failure)
	}
	return text, usage, runID, "FINISHED", nil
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

func includedWorkspace() (string, error) {
	bridgeMu.Lock()
	defer bridgeMu.Unlock()
	if workDir != "" {
		return workDir, nil
	}
	dir, err := os.MkdirTemp("", "cursor-included-")
	if err != nil {
		return "", err
	}
	workDir = dir
	return dir, nil
}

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
