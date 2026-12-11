package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/apicompat"
	"github.com/MACOS-DO/sub4api/internal/pkg/ctxkey"
	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
	"github.com/MACOS-DO/sub4api/internal/pkg/cursorincluded"
	"github.com/gin-gonic/gin"
	"github.com/gin-gonic/gin/render"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
)

const cursorRunDeadline = 10 * time.Minute

// Cursor's POST starts a durable, potentially billable job. Do not return an
// UpstreamFailoverError, even before a response has been written: losing the
// create response is not proof that the upstream did not accept the job.
func (s *OpenAIGatewayService) forwardCursor(requestCtx context.Context, c *gin.Context, account *Account, body []byte, defaultMapped string, responses bool) (*OpenAIForwardResult, error) {
	start := time.Now()
	ctx, cancel := context.WithTimeout(requestCtx, cursorRunDeadline)
	defer cancel()
	ClearActualOpenAIUpstreamEndpoint(c)
	model := gjson.GetBytes(body, "model").String()
	mapped := resolveOpenAIForwardModel(account, model, defaultMapped)
	public := compositeClientModel(ctx, model)
	if requested, ok := ctx.Value(ctxkey.Model).(string); ok && requested != "" && public == model {
		public = requested
	}
	output := newCursorOutput(c, public, responses, start)
	if responses && openAIResponsesRequestPathSuffix(c) != "" {
		err := errors.New("Cursor supports only the root Responses endpoint")
		output.fail(http.StatusBadRequest, "invalid_request_error", err.Error())
		return nil, err
	}
	input, err := cursorcloud.ParseInference(body, responses, mapped)
	if err != nil {
		output.fail(http.StatusBadRequest, "invalid_request_error", err.Error())
		return nil, err
	}
	output.customTools = input.Agent.CustomNames
	input.Agent.CallerKeyID = getAPIKeyIDFromContext(c)
	input.Agent.CallerAccountID = account.ID
	output.functionTools = input.Agent.FunctionNames
	output.namespaceTools = cursorNamespaceTools(input.Agent.NamespaceTools)
	output.nativeTools = input.Agent.ToolKinds
	if output.state != nil {
		output.state.CustomTools = output.customTools
		output.state.FunctionTools = output.functionTools
		output.state.NamespaceTools = output.namespaceTools
		output.state.NativeTools = output.nativeTools
	}
	client, err := cursorAccountClient(account, s.httpUpstream, s.validateUpstreamBaseURL)
	if err != nil {
		output.fail(http.StatusBadGateway, "upstream_error", err.Error())
		return nil, err
	}
	upstreamModel := mapped
	var r cursorcloud.Run
	if input.Agent.Model == nil {
		SetActualOpenAIUpstreamEndpoint(c, cursorcloud.ModelsPath)
		input.Agent.Model, err = client.DefaultSelection(ctx)
	}
	if err == nil && input.Agent.Model != nil {
		upstreamModel = input.Agent.Model.ID
	}
	included := err == nil && cursorincluded.UsesIncluded(upstreamModel)
	if err == nil {
		SetOpsUpstreamModel(c, upstreamModel)
		if included {
			// grok-4.7's included pool is the local SDK runtime. POST /v1/agents is
			// Background Agents and refuses this key until on-demand is enabled.
			SetActualOpenAIUpstreamEndpoint(c, cursorincluded.Endpoint)
		} else {
			SetActualOpenAIUpstreamEndpoint(c, cursorcloud.AgentsPath)
			r, err = client.Start(ctx, input.Agent)
		}
	}
	if err != nil {
		status, kind := http.StatusBadGateway, "upstream_error"
		if errors.Is(requestCtx.Err(), context.Canceled) {
			MarkResponseCommitted(c)
			return nil, err
		}
		if errors.Is(err, context.DeadlineExceeded) {
			status = http.StatusGatewayTimeout
		}
		var he *cursorcloud.HTTPError
		if errors.As(err, &he) {
			setOpsUpstreamError(c, he.Status, err.Error(), he.Code)
			switch {
			case he.Code == "usage_limit_exceeded":
				status, kind = http.StatusTooManyRequests, "insufficient_quota"
			case he.Status == http.StatusBadRequest || he.Status == http.StatusUnprocessableEntity:
				status, kind = http.StatusBadRequest, "invalid_request_error"
			case he.Status == http.StatusTooManyRequests:
				status, kind = http.StatusTooManyRequests, "rate_limit_error"
			case he.Status == http.StatusGatewayTimeout:
				status = http.StatusGatewayTimeout
			}
		}
		output.fail(status, kind, err.Error())
		return nil, err
	}
	var pulse func() error
	if input.Stream {
		output.includeUsage = input.IncludeUsage
		s.newStreamHeaderWriter(c, nil)()
		err = output.chunk(apicompat.ChatDelta{Role: "assistant"}, nil, nil)
		last := time.Now()
		pulse = func() error {
			if time.Since(last) < 10*time.Second {
				return nil
			}
			last = time.Now()
			return output.write(": keepalive\n\n")
		}
	}
	var u *cursorcloud.Usage
	var usageErr error
	var streamedText string
	var firstDelta time.Time
	if included {
		if err == nil {
			var onDelta func(cursorincluded.Delta) error
			if input.Stream {
				onDelta = func(d cursorincluded.Delta) error {
					if d.Thinking == "" && d.Text == "" {
						return nil
					}
					if firstDelta.IsZero() {
						firstDelta = time.Now()
					}
					if d.Thinking != "" {
						s := d.Thinking
						if werr := output.chunk(apicompat.ChatDelta{ReasoningContent: &s, Reasoning: &s}, nil, nil); werr != nil {
							return werr
						}
					}
					if d.Text != "" {
						streamedText += d.Text
						s := d.Text
						if werr := output.chunk(apicompat.ChatDelta{Content: &s}, nil, nil); werr != nil {
							return werr
						}
					}
					return nil
				}
			}
			r, u, err = cursorincluded.RunObserved(ctx, account.GetCredential("api_key"), input.Agent, pulse, onDelta)
		}
		if u == nil && len(r.ToolCalls) == 0 {
			usageErr = errors.New("included run token usage is unavailable")
		}
	} else {
		if err == nil {
			r, err = client.Wait(ctx, r, pulse)
		}
		u, usageErr = settleCursorRun(ctx, client, r)
	}
	var result *OpenAIForwardResult // nil means no authoritative usage for the handler to record
	var usage *apicompat.ChatUsage
	if usageErr == nil && u != nil {
		inputTokens := u.TotalTokens - u.OutputTokens
		endpoint := cursorcloud.AgentsPath
		if included {
			endpoint = cursorincluded.Endpoint
		}
		result = &OpenAIForwardResult{
			RequestID: r.ID, ResponseID: output.id, Model: public, BillingModel: mapped, UpstreamModel: upstreamModel,
			UpstreamEndpoint: endpoint, Stream: input.Stream, Duration: time.Since(start),
			Usage: OpenAIUsage{
				InputTokens: inputTokens, OutputTokens: u.OutputTokens,
				CacheCreationInputTokens: u.CacheWriteTokens, CacheReadInputTokens: u.CacheReadTokens,
			},
		}
		usage = &apicompat.ChatUsage{
			PromptTokens: inputTokens, CompletionTokens: u.OutputTokens, TotalTokens: u.TotalTokens,
			PromptTokensDetails: &apicompat.ChatTokenDetails{CachedTokens: u.CacheReadTokens, CacheWriteTokens: u.CacheWriteTokens},
		}
	}
	if err == nil {
		err = ctx.Err()
	}
	if err == nil && r.Status != "FINISHED" {
		err = fmt.Errorf("Cursor run ended with status %s", r.Status)
	}
	if err == nil && usageErr != nil {
		err = errors.New("Cursor finished the run but its token usage is unavailable")
	}
	if err != nil {
		var upstreamStatus *cursorcloud.HTTPError
		if errors.As(err, &upstreamStatus) || errors.As(usageErr, &upstreamStatus) {
			setOpsUpstreamError(c, upstreamStatus.Status, upstreamStatus.Error(), "")
		}
		disconnected := output.writeFailed || errors.Is(requestCtx.Err(), context.Canceled)
		if disconnected {
			MarkResponseCommitted(c) // no more output to a disconnected caller
		} else if errors.Is(err, cursorincluded.ErrInvalidToolOutput) {
			output.fail(http.StatusBadRequest, "invalid_request_error", err.Error())
		} else if errors.Is(err, context.DeadlineExceeded) {
			output.fail(http.StatusGatewayTimeout, "upstream_error", "Timed out waiting for the Cursor run")
		} else {
			output.fail(http.StatusBadGateway, "upstream_error", err.Error())
		}
		if result != nil {
			result.ClientDisconnect = disconnected || output.writeFailed
		}
		if usageErr != nil {
			// Keep the exact operator reconciliation reference in the server error,
			// not in the OpenAI error envelope written above.
			usageErr = fmt.Errorf("Cursor usage unavailable for agent %s, run %s: %w", r.AgentID, r.ID, usageErr)
		}
		return result, errors.Join(err, usageErr)
	}
	ms := int(time.Since(start).Milliseconds())
	if !firstDelta.IsZero() {
		if d := int(firstDelta.Sub(start).Milliseconds()); d >= 0 {
			ms = d
		}
	}
	// A live tool pause may precede the first metered step. Deliver the call
	// without inventing usage. The resumed run accounts for the balance.
	if result != nil {
		result.FirstTokenMs = &ms
	}
	if !input.Stream {
		reply := cursorCompletion(output.id, output.created, public, r, usage)
		var payload any = reply
		if responses {
			payload = apicompat.ChatCompletionsResponseToResponsesNative(reply, public, output.customTools, output.functionTools, false, output.namespaceTools, output.nativeTools)
		}
		c.Status(http.StatusOK)
		err = (render.JSON{Data: payload}).Render(c.Writer)
		if result != nil {
			result.ClientDisconnect = err != nil
		}
		if err != nil {
			MarkResponseCommitted(c) // do not try a second envelope on a failed client writer
		}
		return result, err
	}
	if len(r.ToolCalls) > 0 {
		calls := cursorCompletion(output.id, output.created, public, r, nil).Choices[0].Message.ToolCalls
		for i := range calls {
			index := i
			calls[i].Index = &index
		}
		err = output.chunk(apicompat.ChatDelta{ToolCalls: calls}, nil, nil)
		if err == nil {
			reason := "tool_calls"
			err = output.chunk(apicompat.ChatDelta{}, &reason, nil)
		}
	} else if extra := includedUnsentText(streamedText, r.Result); extra != "" {
		err = output.chunk(apicompat.ChatDelta{Content: &extra}, nil, nil)
		if err == nil {
			reason := "stop"
			err = output.chunk(apicompat.ChatDelta{}, &reason, nil)
		}
	} else {
		reason := "stop"
		err = output.chunk(apicompat.ChatDelta{}, &reason, nil)
	}
	if err == nil && usage != nil && (responses || input.IncludeUsage) {
		err = output.chunk(apicompat.ChatDelta{}, nil, usage)
	}
	if err == nil {
		if responses {
			err = output.events(apicompat.FinalizeChatCompletionsResponsesStream(output.state))
		} else {
			err = output.write("data: [DONE]\n\n")
		}
	}
	if result != nil {
		result.ClientDisconnect = output.writeFailed
	}
	if output.writeFailed {
		MarkResponseCommitted(c)
	}
	return result, err
}

// includedUnsentText is the final answer still missing from deltas already written.
// A snapshot that repeats the streamed text contributes nothing.
func includedUnsentText(sent string, result *string) string {
	if result == nil {
		return ""
	}
	full := *result
	if full == "" || full == sent {
		return ""
	}
	if strings.HasPrefix(full, sent) {
		return full[len(sent):]
	}
	if sent == "" {
		return full
	}
	return ""
}

func cursorCompletion(id string, created int64, model string, r cursorcloud.Run, usage *apicompat.ChatUsage) *apicompat.ChatCompletionsResponse {
	message := apicompat.ChatMessage{Role: "assistant"}
	if r.Reasoning != "" {
		message.ReasoningContent = r.Reasoning
		message.Reasoning = r.Reasoning
	}
	reason := "stop"
	if len(r.ToolCalls) > 0 {
		reason = "tool_calls"
		message.Content = json.RawMessage("null")
		message.ToolCalls = make([]apicompat.ChatToolCall, 0, len(r.ToolCalls))
		for _, call := range r.ToolCalls {
			args := strings.TrimSpace(call.Arguments)
			if args == "" || !json.Valid([]byte(args)) {
				encoded, _ := json.Marshal(args)
				args = string(encoded)
			}
			message.ToolCalls = append(message.ToolCalls, apicompat.ChatToolCall{
				ID:       call.ID,
				Type:     "function",
				Function: apicompat.ChatFunctionCall{Name: call.Name, Arguments: args},
			})
		}
	} else {
		text := ""
		if r.Result != nil {
			text = *r.Result
		}
		encoded, _ := json.Marshal(text)
		message.Content = encoded
	}
	return &apicompat.ChatCompletionsResponse{
		ID: id, Object: "chat.completion", Created: created, Model: model,
		Choices: []apicompat.ChatChoice{{Message: message, FinishReason: reason}},
		Usage:   usage,
	}
}

// Every path after Start settles the same run, even if the very first client
// write failed. A slow cancel cannot consume the separate usage-read budget.
func settleCursorRun(ctx context.Context, client *cursorcloud.Client, r cursorcloud.Run) (*cursorcloud.Usage, error) {
	ctx = context.WithoutCancel(ctx)
	const timeout = 5 * time.Second
	if !r.Terminal() {
		cancelCtx, stop := context.WithTimeout(ctx, timeout)
		err := client.Cancel(cancelCtx, r)
		stop()
		if err != nil {
			slog.WarnContext(ctx, "Cursor run cancellation not confirmed", "agent_id", r.AgentID, "run_id", r.ID, "error", err)
		}
	}
	usageCtx, stop := context.WithTimeout(ctx, timeout)
	defer stop()
	return client.RunUsage(usageCtx, r)
}

// Both wire formats use the same metered final answer. For SSE, the existing
// Responses bridge supplies output-item, content-part and terminal events with
// consistent IDs and sequence numbers.
type cursorOutput struct {
	mu             sync.Mutex
	c              *gin.Context
	id, model      string
	created        int64
	writeFailed    bool
	includeUsage   bool
	state          *apicompat.ChatCompletionsToResponsesStreamState
	customTools    map[string]bool
	functionTools  map[string]bool
	namespaceTools map[string]apicompat.NamespacedToolName
	nativeTools    map[string]string
}

func newCursorOutput(c *gin.Context, model string, responses bool, t time.Time) *cursorOutput {
	o := &cursorOutput{c: c, model: model, created: t.Unix()}
	if responses {
		o.state = apicompat.NewChatCompletionsToResponsesStreamState(model)
		o.id = o.state.ResponseID
		o.state.Created = o.created
	} else {
		o.id = "chatcmpl-" + uuid.NewString()
	}
	return o
}

func cursorNamespaceTools(in map[string]cursorcloud.ToolNamespace) map[string]apicompat.NamespacedToolName {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]apicompat.NamespacedToolName, len(in))
	for name, item := range in {
		out[name] = apicompat.NamespacedToolName{Namespace: item.Namespace, Name: item.Name}
	}
	return out
}

func (o *cursorOutput) write(frame string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	n, err := io.WriteString(o.c.Writer, frame)
	if err == nil && n != len(frame) {
		err = io.ErrShortWrite
	}
	if err == nil {
		err = http.NewResponseController(o.c.Writer).Flush()
	}
	if err != nil {
		o.writeFailed = true
	}
	return err
}
func (o *cursorOutput) events(events []apicompat.ResponsesStreamEvent) error {
	for _, e := range events {
		frame, err := apicompat.ResponsesEventToSSE(e)
		if err != nil {
			return err
		}
		if err = o.write(frame); err != nil {
			return err
		}
	}
	return nil
}
func (o *cursorOutput) chunk(delta apicompat.ChatDelta, finish *string, usage *apicompat.ChatUsage) error {
	ch := apicompat.ChatCompletionsChunk{ID: o.id, Object: "chat.completion.chunk", Created: o.created, Model: o.model, Choices: []apicompat.ChatChunkChoice{{Delta: delta, FinishReason: finish}}, Usage: usage}
	if usage != nil {
		ch.Choices = []apicompat.ChatChunkChoice{}
	}
	if o.state != nil {
		return o.events(apicompat.ChatCompletionsChunkToResponsesEvents(&ch, o.state))
	}
	// The shared chunk omits nil usage. An explicit include_usage request needs
	// a JSON null on ordinary chunks, followed by the standalone metered chunk.
	if o.includeUsage && usage == nil {
		data, err := json.Marshal(struct {
			apicompat.ChatCompletionsChunk
			Usage *apicompat.ChatUsage `json:"usage"`
		}{ChatCompletionsChunk: ch})
		if err != nil {
			return err
		}
		return o.write("data: " + string(data) + "\n\n")
	}
	f, err := apicompat.ChatChunkToSSE(ch)
	if err != nil {
		return err
	}
	return o.write(f)
}
func (o *cursorOutput) fail(status int, kind, message string) {
	MarkResponseCommitted(o.c)
	written := o.c.Writer.Written()
	if !written {
		// A 5xx can describe an already-created run. Discourage automatic SDK retries.
		o.c.Header("X-Should-Retry", "false")
	}
	// A non-stream request can already have written a JSON whitespace keepalive.
	// Only switch to an in-stream error when the response really is SSE.
	if !written || !strings.HasPrefix(o.c.Writer.Header().Get("Content-Type"), "text/event-stream") {
		o.c.JSON(status, gin.H{"error": gin.H{"type": kind, "code": kind, "message": message}})
		return
	}
	if o.state == nil {
		_ = o.write(buildChatStreamErrorSSE(kind, message) + "data: [DONE]\n\n")
		return
	}
	failed := &apicompat.ResponsesResponse{
		ID: o.id, Object: "response", Model: o.model, CreatedAt: o.created, Status: "failed",
		Error:  &apicompat.ResponsesError{Code: kind, Message: message},
		Output: []apicompat.ResponsesOutput{},
	}
	_ = o.events([]apicompat.ResponsesStreamEvent{{Type: "response.failed", SequenceNumber: o.state.SequenceNumber, Response: failed}})
}
