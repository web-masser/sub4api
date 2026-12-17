package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/MACOS-DO/sub4api/internal/pkg/apicompat"
	"github.com/MACOS-DO/sub4api/internal/pkg/ctxkey"
	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
	"github.com/MACOS-DO/sub4api/internal/pkg/cursorincluded"
	"github.com/MACOS-DO/sub4api/internal/pkg/cursorkeys"
	"github.com/gin-gonic/gin"
	"github.com/gin-gonic/gin/render"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
)

const (
	cursorRunDeadline = 10 * time.Minute
	// Queue only for initial admission. Identity retries have their own budget.
	cursorKeyWait = 30 * time.Second
)

type cursorIncludedRunner func(context.Context, string, cursorcloud.CreateAgentRequest, func() error, func(cursorincluded.Delta) error) (cursorcloud.Run, *cursorcloud.Usage, error)

func recordCursorToolOutputDiagnostic(ctx context.Context, c *gin.Context, account *Account, callerKeyID int64, err error) {
	var diagnostic *cursorincluded.InvalidToolOutputError
	if !errors.As(err, &diagnostic) {
		return
	}
	setCursorBatchRejection(c, err)
	slog.WarnContext(ctx, "Cursor Included tool output rejected",
		"request_id", cursorRequestID(ctx, c), "batch_ref", c.GetString(cursorBatchRefKey),
		"account_id", account.ID,
		"caller_key_id", callerKeyID,
		"reason", diagnostic.Reason,
	)
}

// Cursor's POST starts a durable, potentially billable job. Do not return an
// UpstreamFailoverError, even before a response has been written: losing the
// create response is not proof that the upstream did not accept the job.
func (s *OpenAIGatewayService) forwardCursor(requestCtx context.Context, c *gin.Context, account *Account, body []byte, defaultMapped string, responses bool) (*OpenAIForwardResult, error) {
	return s.forwardCursorWithRunner(requestCtx, c, account, body, defaultMapped, responses, cursorincluded.RunObserved)
}

func (s *OpenAIGatewayService) forwardCursorWithRunner(requestCtx context.Context, c *gin.Context, account *Account, body []byte, defaultMapped string, responses bool, runIncluded cursorIncludedRunner) (*OpenAIForwardResult, error) {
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
	if key := getAPIKeyFromContext(c); key != nil {
		input.Agent.CallerKeyID, input.Agent.CallerUserID = key.ID, key.UserID
	}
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
	keys, err := CursorKeysForEdit(account)
	if err != nil {
		output.fail(http.StatusBadGateway, "upstream_error", err.Error())
		return nil, err
	}
	configuredKeys := keys
	var continuation bool
	store := s.cursorRoundStore()
	var checkpoint *cursorincluded.Checkpoint
	var capture *cursorReplyWriter
	var replayPayload []byte
	var replayCredential string
	var nextRef string
	rejectContinuation := func(err error) {
		if errors.Is(err, cursorincluded.ErrRoundStore) {
			setCursorBatchRejection(c, err)
			output.fail(http.StatusServiceUnavailable, "upstream_error", err.Error())
			return
		}
		recordCursorToolOutputDiagnostic(ctx, c, account, input.Agent.CallerKeyID, err)
		output.fail(http.StatusBadRequest, "invalid_request_error", err.Error())
	}
	if len(input.Agent.ToolOutputs) > 0 {
		ids := make([]string, 0, len(input.Agent.ToolOutputs))
		for id := range input.Agent.ToolOutputs {
			ids = append(ids, id)
		}
		c.Set(cursorBatchRefKey, cursorincluded.BatchRef(ids))
		checkpoint, err = cursorincluded.LookupCheckpointForCaller(ctx, store, input.Agent.CallerKeyID, input.Agent.CallerUserID, ids)
		claimed := errors.Is(err, cursorincluded.ErrRoundClaimed)
		if errors.Is(err, cursorincluded.ErrRoundMissing) {
			checkpoint, err = cursorincluded.DetachedHistory(store, input.Agent)
		}
		if err != nil && !claimed {
			rejectContinuation(err)
			return nil, err
		}
		var sharedLease *cursorReplyLease
		if store != nil && (claimed || checkpoint != nil) && input.Agent.CallerKeyID > 0 && account.ID > 0 {
			id := cursorReplyKeyFor(input.Agent.CallerKeyID, ids)
			req := cursorReplyRequest{
				account: account.ID, responses: responses, stream: input.Stream,
				model: mapped, public: public, body: cursorReplyDigest(body),
			}
			if apiKey := getAPIKeyFromContext(c); apiKey != nil {
				req.user = apiKey.UserID
				if apiKey.GroupID != nil {
					req.group = *apiKey.GroupID
				}
			}
			if shared, ok := store.(cursorReplyStore); ok {
				reservation := newCursorReplyLease(shared, id, req)
				sharedLease = &reservation
			}
			for attempt := 0; ; attempt++ {
				entry, owner := s.cursorReplies.join(id, req, claimed)
				if entry == nil && claimed && sharedLease != nil {
					// A retry can be routed to a new process. Never call
					// BeginCursorReply for a previously claimed receipt.
					remote, replayErr := sharedLease.acquire(ctx, true, configuredKeys)
					if replayErr == nil {
						return nil, s.replayCursorReply(ctx, c, remote, configuredKeys)
					}
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					if errors.Is(replayErr, cursorincluded.ErrRoundClaimed) && attempt == 0 {
						next, loadErr := cursorincluded.LookupCheckpoint(ctx, store, input.Agent.CallerKeyID, ids)
						if loadErr == nil && next.HistoryOnly() {
							checkpoint, claimed, err = next, false, nil
							continue
						}
					}
					rejectContinuation(replayErr)
					return nil, replayErr
				}
				if entry == nil {
					break
				}
				if owner {
					capture = &cursorReplyWriter{ResponseWriter: c.Writer}
					c.Writer = capture
					defer func() {
						c.Writer = capture.ResponseWriter
						s.cursorReplies.finish(id, entry, replayCredential, replayPayload, nextRef)
					}()
					break
				}
				replayErr := s.replayCursorReply(ctx, c, entry, configuredKeys)
				if errors.Is(replayErr, cursorincluded.ErrRoundClaimed) {
					// The original stream may have disconnected while this
					// duplicate waited. Only an owner-published, one-shot
					// history ticket (never a cache miss) permits a new Send.
					if attempt == 0 && len(entry.payload) == 0 {
						next, loadErr := cursorincluded.LookupCheckpoint(ctx, store, input.Agent.CallerKeyID, ids)
						if loadErr == nil && next.HistoryOnly() {
							checkpoint, claimed, err = next, false, nil
							continue
						}
					}
					rejectContinuation(replayErr)
				}
				return nil, replayErr
			}
		}
		if claimed {
			rejectContinuation(err)
			return nil, err
		}
		candidates := make([]string, 0, len(keys))
		for _, key := range keys {
			candidates = append(candidates, key.Key)
		}
		var pinned string
		checkpoint, pinned, err = checkpoint.PrepareForward(input.Agent, candidates)
		if err != nil {
			rejectContinuation(err)
			return nil, err
		}
		if sharedLease != nil {
			// Validation precedes election; no invalid request can take a
			// writer slot. Redis's separate one-shot claim is still required.
			remote, replayErr := sharedLease.acquire(ctx, false, configuredKeys)
			if replayErr != nil {
				if ctx.Err() == nil {
					rejectContinuation(replayErr)
				}
				return nil, replayErr
			}
			if remote != nil {
				replayCredential, replayPayload, nextRef = remote.credential, remote.payload, remote.nextRef
				return nil, s.replayCursorReply(ctx, c, remote, configuredKeys)
			}
			defer func() {
				sharedLease.finish(ctx, configuredKeys, replayCredential, replayPayload, nextRef)
			}()
		}
		for _, key := range keys {
			if key.Key == pinned {
				keys = []cursorkeys.Config{key}
				continuation = true
				break
			}
		}
	}
	if s.cursorKeyStore == nil {
		err := errors.New("Cursor key scheduler is unavailable")
		output.fail(http.StatusServiceUnavailable, "upstream_error", err.Error())
		return nil, err
	}
	lease, retryAfter, keyErr := cursorkeys.AcquireWithWait(ctx, s.cursorKeyStore, account.ID, keys, cursorRunDeadline+time.Minute, cursorKeyWait)
	if keyErr != nil {
		status, kind, message := http.StatusServiceUnavailable, "upstream_error", "Cursor key scheduling is unavailable"
		switch {
		case errors.Is(keyErr, cursorkeys.ErrExhausted):
			status, kind, message = http.StatusTooManyRequests, "insufficient_quota", keyErr.Error()
		case errors.Is(keyErr, cursorkeys.ErrBusy):
			status, kind, message = http.StatusTooManyRequests, "rate_limit_error", keyErr.Error()
			setCursorRetryAfter(c, retryAfter)
			if !c.Writer.Written() {
				c.Header("X-Should-Retry", "true") // neither a run nor a tool batch was started
			}
			detail, _ := json.Marshal(map[string]any{
				"stage": "key_admission", "source": "gateway", "category": "no_free_slot",
				"candidate_keys": len(keys), "pinned": continuation, "batch_ref": c.GetString(cursorBatchRefKey), "elapsed_ms": time.Since(start).Milliseconds(),
				"retry_after_ms": retryAfter.Milliseconds(), "advice": "检查账号容量列的共享并发、近一分钟请求数及冷却状态；工具续接只能等待原 Key。",
			})
			setOpsUpstreamError(c, 0, message, string(detail))
		case errors.Is(keyErr, context.DeadlineExceeded):
			status = http.StatusGatewayTimeout
		case errors.Is(requestCtx.Err(), context.Canceled):
			MarkResponseCommitted(c)
			return nil, keyErr
		}
		output.fail(status, kind, message)
		return nil, keyErr
	}
	slot := cursorSlot(configuredKeys, lease.Key)
	var pendingExhaustion bool
	var pendingCooldown time.Time
	observe := func(e *cursorcloud.HTTPError) {
		var backoff time.Duration
		if e.RateLimited() {
			backoff = e.RetryAfter
			if backoff <= 0 {
				backoff = time.Minute
			}
		} else if !e.Exhausted() {
			return
		}
		until := time.Now().Add(backoff)
		blockCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer stop()
		if err := lease.Block(blockCtx, e.Exhausted(), backoff); err != nil {
			slog.ErrorContext(blockCtx, "Cursor key block failed; retrying on release", "account_id", account.ID, "error", err)
			pendingExhaustion = pendingExhaustion || e.Exhausted()
			if until.After(pendingCooldown) {
				pendingCooldown = until
			}
		}
	}
	release := func() {
		// A disconnect must not prevent release or re-enable an exhausted key.
		finishCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer stop()
		if err := lease.Finish(finishCtx, pendingExhaustion, time.Until(pendingCooldown)); err != nil {
			slog.ErrorContext(finishCtx, "Cursor key state write failed", "account_id", account.ID, "error", err)
		}
		pendingExhaustion, pendingCooldown = false, time.Time{}
	}
	defer release()
	if capture != nil {
		replayCredential = (cursorkeys.Config{Key: lease.Key}).ID()
	}
	client, err := cursorAccountClientWithKey(account, s.httpUpstream, s.validateUpstreamBaseURL, lease.Key)
	if err != nil {
		output.fail(http.StatusBadGateway, "upstream_error", err.Error())
		return nil, err
	}
	upstreamModel := mapped
	client.OnHTTPError = observe
	var r cursorcloud.Run
	if input.Agent.Model == nil {
		SetActualOpenAIUpstreamEndpoint(c, cursorcloud.ModelsPath)
		input.Agent.Model, err = client.DefaultSelection(ctx)
	}
	if err == nil && input.Agent.Model != nil {
		upstreamModel = input.Agent.Model.ID
	}
	included := err == nil && cursorincluded.UsesIncluded(upstreamModel)
	if (continuation || checkpoint != nil) && err == nil && !included {
		err := cursorincluded.NewInvalidToolOutputError("the pending tool call belongs to the Included channel, but this continuation selected a non-Included model")
		rejectContinuation(err)
		return nil, err
	}
	endpoint := cursorcloud.AgentsPath
	if included {
		endpoint = cursorincluded.Endpoint
	}
	metered := func(id string, u *cursorcloud.Usage) *OpenAIForwardResult {
		if u == nil {
			return nil
		}
		return &OpenAIForwardResult{
			RequestID: id, ResponseID: output.id, Model: public, BillingModel: mapped, UpstreamModel: upstreamModel,
			UpstreamEndpoint: endpoint, Stream: input.Stream, Duration: time.Since(start),
			Usage: OpenAIUsage{
				InputTokens: u.TotalTokens - u.OutputTokens, OutputTokens: u.OutputTokens,
				CacheCreationInputTokens: u.CacheWriteTokens, CacheReadInputTokens: u.CacheReadTokens,
			},
		}
	}
	var identity cursorIdentityJudgment
	var rotate func(context.Context, bool) error
	if err == nil {
		SetOpsUpstreamModel(c, upstreamModel)
		SetActualOpenAIUpstreamEndpoint(c, endpoint)
		judgeStart := time.Now()
		tried := make(cursorIdentityKeys)
		rotate = func(attemptCtx context.Context, rejected bool) error {
			next, err := tried.next(attemptCtx, s.cursorKeyStore, account.ID, keys, lease, rejected)
			if err != nil || next == lease {
				return err
			}
			// Keep the old lease until the replacement is admitted. Only this
			// goroutine changes the active lease and its provider feedback.
			replacement, err := cursorAccountClientWithKey(account, s.httpUpstream, s.validateUpstreamBaseURL, next.Key)
			if err != nil {
				_ = next.Finish(attemptCtx, false, 0)
				return err
			}
			release()
			lease, client = next, replacement
			client.OnHTTPError = observe
			slot = cursorSlot(configuredKeys, lease.Key)
			return nil
		}
		identity, err = checkCursorIdentity(ctx, account, input, func(attemptCtx context.Context, req cursorcloud.CreateAgentRequest) cursorIdentityResult {
			result := runCursorIdentity(attemptCtx, client, lease.Key, req, included, runIncluded)
			var he *cursorcloud.HTTPError
			if errors.As(result.err, &he) {
				observe(he)
			}
			return result
		}, rotate)
		if f := identity.fallback; err == nil && f != nil {
			slog.WarnContext(ctx, "Cursor identity check defaulted to false", "request_id", cursorRequestID(ctx, c),
				"account_id", account.ID, "included", included, "cursor_slot", slot, "category", f.Category, "source", f.Source,
				"stage", f.Stage, "frames", f.Frames, "elapsed_ms", time.Since(judgeStart).Milliseconds(),
				"usage_reported", identity.usage != nil)
		}
		if err == nil {
			err = ctx.Err()
		}
		if err == nil && identity.reply == "" && !included {
			r, err = client.Start(ctx, input.Agent)
		}
	}
	if err != nil {
		recordCursorToolOutputDiagnostic(ctx, c, account, input.Agent.CallerKeyID, err)
		result := metered(identity.runID, identity.usage)
		status, kind := http.StatusBadGateway, "upstream_error"
		var he *cursorcloud.HTTPError
		errors.As(err, &he)
		if errors.Is(requestCtx.Err(), context.Canceled) {
			MarkResponseCommitted(c)
			if result != nil {
				result.ClientDisconnect = true
			}
			return result, err
		}
		if errors.Is(err, context.DeadlineExceeded) {
			status = http.StatusGatewayTimeout
		}
		if included {
			err = recordCursorIncludedFailure(ctx, c, account, "identity_check", slot, start, input.Stream, false, cursorProgress{}, err)
		} else if he != nil {
			setOpsUpstreamError(c, he.Status, err.Error(), he.Code)
		}
		if he != nil {
			switch {
			case he.Exhausted() || he.OnDemandRequired:
				status, kind = http.StatusTooManyRequests, "insufficient_quota"
			case he.RateLimited():
				status, kind = http.StatusTooManyRequests, "rate_limit_error"
				setCursorRetryAfter(c, he.RetryAfter)
			case he.Status == http.StatusBadRequest || he.Status == http.StatusUnprocessableEntity:
				status, kind = http.StatusBadRequest, "invalid_request_error"
			case he.Status == http.StatusGatewayTimeout:
				status = http.StatusGatewayTimeout
			}
		}
		output.fail(status, kind, err.Error())
		return result, err
	}
	operation := "inference"
	if continuation {
		operation = "tool_resume"
	}
	var pulse func() error
	if input.Stream {
		output.includeUsage = input.IncludeUsage
		s.newStreamHeaderWriter(c, nil)()
		if continuation || checkpoint != nil {
			// A failed SSE stream may already have delivered tool outputs.
			c.Header("X-Should-Retry", "false")
		}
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
	var streamedText strings.Builder
	var firstDelta time.Time
	var progress cursorProgress
	if identity.reply != "" {
		r = cursorcloud.Run{ID: identity.runID, Status: "FINISHED", Result: &identity.reply}
	} else if included {
		// Do not consume a one-shot batch if the caller disconnected during
		// admission or the initial SSE write failed. Claim before delivery.
		if err == nil {
			err = ctx.Err()
		}
		if err == nil {
			runCtx := cursorincluded.WithRoundStore(ctx, store)
			// Claim only in the actual runner, after bridge startup and (for
			// history recovery) reservation of an SDK session slot.
			observer := &cursorincluded.CheckpointObserver{}
			observer.Accepted = func(recovered bool) {
				message := "Cursor Included tool batch accepted"
				if recovered {
					operation = "tool_recovery"
					message = "Cursor Included tool round restored from client history"
					if checkpoint.HistoryOnly() {
						operation = "tool_history"
						message = "Cursor Included continued from client history without tools"
						if checkpoint.ContextChange() == "arguments" {
							message = "Cursor Included isolated an unverified tool result without tools"
						}
					}
				}
				slog.InfoContext(ctx, message, "request_id", cursorRequestID(ctx, c), "batch_ref", c.GetString(cursorBatchRefKey),
					"account_id", account.ID, "cursor_slot", slot, "context_change", checkpoint.ContextChange())
			}
			observer.AdmitRetry = func(ctx context.Context) bool {
				if output.writeFailed || ctx.Err() != nil {
					return false
				}
				admitCtx, stop := context.WithTimeout(ctx, 2*time.Second)
				defer stop()
				return lease.AdmitRetry(admitCtx) == nil
			}
			runCtx = cursorincluded.WithCheckpoint(runCtx, checkpoint, observer)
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
						progress.ThinkingChars += utf8.RuneCountInString(s)
					}
					if d.Text != "" {
						s := d.Text
						if werr := output.chunk(apicompat.ChatDelta{Content: &s}, nil, nil); werr != nil {
							return werr
						}
						streamedText.WriteString(d.Text)
						progress.TextChars += utf8.RuneCountInString(s)
						progress.TextSent = true
					}
					return nil
				}
			}
			if !responses || !input.Stream || continuation || checkpoint != nil || len(input.Agent.ToolOutputs) != 0 {
				r, u, err = runIncluded(runCtx, lease.Key, input.Agent, pulse, onDelta)
			} else {
				send := func(attempt context.Context, deliver func(cursorincluded.Delta) error) (cursorcloud.Run, *cursorcloud.Usage, error) {
					return runIncluded(attempt, lease.Key, input.Agent, pulse, deliver)
				}
				r, u, err = output.freshInference(runCtx, &progress, slot, send, onDelta, rotate)
				if progress.InferenceAttempts == 2 {
					slog.InfoContext(ctx, "Cursor Included inference retry finished", "request_id", cursorRequestID(ctx, c),
						"account_id", account.ID, "first_slot", progress.InferenceSlot, "cursor_slot", slot,
						"first_frames", progress.InferenceFrames, "usage_reported", u != nil,
						"success", err == nil && ctx.Err() == nil && (u != nil || len(r.ToolCalls) != 0))
				}
			}
			progress.HistoryOutcome = observer.History
			if !input.Stream {
				if r.Result != nil {
					progress.TextChars = utf8.RuneCountInString(*r.Result)
				}
				progress.ThinkingChars = utf8.RuneCountInString(r.Reasoning)
			}
			if err != nil {
				progress.PromptChars = utf8.RuneCountInString(input.Agent.Prompt.Text)
				for _, value := range input.Agent.ToolOutputs {
					progress.ToolResultChars += utf8.RuneCountInString(value)
				}
			}
			if progress.Attempts > 1 {
				slog.InfoContext(ctx, "Cursor Included history retry finished", "request_id", cursorRequestID(ctx, c),
					"batch_ref", c.GetString(cursorBatchRefKey), "account_id", account.ID, "cursor_slot", slot,
					"first_frames", progress.FirstFrames, "first_usage", progress.FirstUsage,
					"text_sent", progress.TextSent, "success", err == nil && ctx.Err() == nil)
			}
			if errors.Is(err, cursorincluded.ErrRoundStore) {
				setCursorBatchRejection(c, err)
			}
		}
		if err == nil && u == nil && len(r.ToolCalls) == 0 {
			usageErr = errors.New("included run token usage is unavailable")
		}
	} else {
		if err == nil {
			r, err = client.Wait(ctx, r, pulse)
		}
		u, usageErr = settleCursorRun(ctx, client, r)
	}
	runID := identity.runID
	if u != nil {
		runID = r.ID
	}
	u = addCursorUsage(identity.usage, u)
	result := metered(runID, u)
	var usage *apicompat.ChatUsage
	if usageErr == nil && u != nil {
		inputTokens := u.TotalTokens - u.OutputTokens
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
		recordCursorToolOutputDiagnostic(ctx, c, account, input.Agent.CallerKeyID, err)
		var upstreamStatus *cursorcloud.HTTPError
		if errors.As(err, &upstreamStatus) || errors.As(usageErr, &upstreamStatus) {
			if included {
				observe(upstreamStatus)
			} else {
				setOpsUpstreamError(c, upstreamStatus.Status, upstreamStatus.Error(), upstreamStatus.Code)
			}
		}
		disconnected := output.writeFailed || errors.Is(requestCtx.Err(), context.Canceled)
		if included && !disconnected {
			err = recordCursorIncludedFailure(ctx, c, account, operation, slot, start, input.Stream, !firstDelta.IsZero(), progress, err)
		}
		var providerMessage string
		if upstreamStatus != nil {
			providerMessage = upstreamStatus.Error()
			if included {
				providerMessage = err.Error()
			}
		}
		if disconnected {
			MarkResponseCommitted(c) // no more output to a disconnected caller
		} else if errors.Is(err, cursorincluded.ErrInvalidToolOutput) {
			output.fail(http.StatusBadRequest, "invalid_request_error", err.Error())
		} else if errors.Is(err, cursorincluded.ErrRoundStore) {
			output.fail(http.StatusServiceUnavailable, "upstream_error", err.Error())
		} else if upstreamStatus != nil && (upstreamStatus.Exhausted() || upstreamStatus.OnDemandRequired) {
			output.fail(http.StatusTooManyRequests, "insufficient_quota", providerMessage)
		} else if upstreamStatus != nil && upstreamStatus.RateLimited() {
			setCursorRetryAfter(c, upstreamStatus.RetryAfter)
			output.fail(http.StatusTooManyRequests, "rate_limit_error", providerMessage)
		} else if errors.Is(err, context.DeadlineExceeded) {
			output.fail(http.StatusGatewayTimeout, "upstream_error", "Timed out waiting for the Cursor run")
		} else if progress.RetryAvailable {
			output.fail(http.StatusBadGateway, "upstream_error", "The answer was interrupted. You can resend the same conversation and tool results once to regenerate it. Do not run the tools again.")
		} else {
			output.fail(http.StatusBadGateway, "upstream_error", err.Error())
		}
		if result != nil {
			result.ClientDisconnect = disconnected || output.writeFailed
		}
		if usageErr != nil && !included {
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
	rememberReply := func() {
		if len(r.ToolCalls) == 1 && capture != nil {
			nextRef = cursorincluded.BatchRef([]string{r.ToolCalls[0].ID})
		}
		if capture != nil && !capture.overflow && len(r.ToolCalls) == 0 && result != nil && r.Result != nil && *r.Result != "" {
			replayPayload = capture.wire.Bytes()
		}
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
		} else {
			rememberReply()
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
	} else if extra := includedUnsentText(streamedText.String(), r.Result); extra != "" {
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
	} else if err == nil {
		rememberReply()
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
		// The shared chat converter can allocate fresh item IDs in the
		// terminal snapshot. A Cursor client merging SSE items by ID would
		// then see two invocations of the same call. Keep the announced ID.
		if e.Type == "response.completed" && e.Response != nil && o.state != nil {
			for idx, call := range o.state.ToolCalls {
				itemID := o.state.ToolItemIDs[idx]
				if call == nil || call.ID == "" || itemID == "" {
					continue
				}
				for i := range e.Response.Output {
					if item := &e.Response.Output[i]; item.CallID == call.ID {
						item.ID = itemID
					}
				}
			}
		}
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
func setCursorRetryAfter(c *gin.Context, delay time.Duration) {
	if delay > 0 && !c.Writer.Written() {
		c.Header("Retry-After", strconv.FormatInt(int64((delay-1)/time.Second)+1, 10))
	}
}

func (o *cursorOutput) fail(status int, kind, message string) {
	MarkResponseCommitted(o.c)
	written := o.c.Writer.Written()
	if !written && o.c.Writer.Header().Get("X-Should-Retry") == "" {
		// A 5xx can describe an already-created run. Discourage automatic SDK retries.
		o.c.Header("X-Should-Retry", "false")
	}
	// A non-stream request can already have written a JSON whitespace keepalive.
	// Only switch to an in-stream error when the response really is SSE.
	if !written || !strings.HasPrefix(o.c.Writer.Header().Get("Content-Type"), "text/event-stream") {
		o.c.JSON(status, gin.H{"error": gin.H{"type": kind, "code": kind, "message": message}})
		return
	}
	if GetActualOpenAIUpstreamEndpoint(o.c) == cursorincluded.Endpoint {
		MarkOpsStreamFailure(o.c, kind, kind, message, status)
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
