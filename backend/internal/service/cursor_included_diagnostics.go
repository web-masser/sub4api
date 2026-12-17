package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/ctxkey"
	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
	"github.com/MACOS-DO/sub4api/internal/pkg/cursorincluded"
	"github.com/MACOS-DO/sub4api/internal/pkg/cursorkeys"
	"github.com/gin-gonic/gin"
)

const cursorBatchRefKey = "cursor_included_batch_ref"

// Called also before account scheduling, where no upstream account is known.
func RecordCursorBatchRejection(c *gin.Context, ids []string, err error) {
	ref := cursorincluded.BatchRef(ids)
	if ref == "" {
		return
	}
	c.Set(cursorBatchRefKey, ref)
	setCursorBatchRejection(c, err)
}

func setCursorBatchRejection(c *gin.Context, err error) {
	category, advice := "invalid_batch", "一次提交同批全部结果，保留原始用户消息、工具调用和完整历史。缺少可核对的调用或结果时不能安全续接。"
	var invalid *cursorincluded.InvalidToolOutputError
	detail := map[string]any{
		"operation": "tool_resume", "stage": "batch_validation", "source": "gateway",
		"batch_ref": c.GetString(cursorBatchRefKey),
	}
	switch {
	case errors.Is(err, cursorincluded.ErrGatewayKeyChanged):
		category, advice = "gateway_key_changed", "工具回传切换了网关 API Key，无法核验独立续答。请固定同一会话的渠道、网关 Key 和模型，保留完整历史及已执行结果，不要重新执行工具。"
	case errors.As(err, &invalid) && invalid.Expected > 0:
		category, advice = "incomplete_batch", "同批工具结果数量不符。请保留原始历史，一次提交同批已有的全部结果，不要重复执行工具。检查各实例是否均已更新到逐个下发版本。"
		detail["expected_outputs"], detail["received_outputs"] = invalid.Expected, invalid.Received
	case errors.Is(err, cursorincluded.ErrRoundClaimed):
		category, advice = "batch_already_claimed", "本批结果已被领取。按 batch_ref 查原请求的处理结果，不要重复执行工具。"
		detail["replay_state"] = "reply_unavailable"
		var blocked *cursorReplayBlocked
		if errors.As(err, &blocked) {
			detail["replay_state"] = blocked.state
			if blocked.nextRef != "" {
				detail["next_batch_ref"] = blocked.nextRef
				advice = "这批结果已推进到下一次工具调用。请核对 next_batch_ref 对应的结果，勿重复执行旧调用。"
			}
		}
	case errors.Is(err, cursorincluded.ErrRoundStore):
		category, advice = "round_store", "检查 Redis 连接和多实例配置；无法确认领取状态时不要重复执行工具。"
	case invalid != nil && invalid.Change != "":
		category, advice = "context_mismatch", "请保留原始模型、用户问题、图片、工具定义和历史，使用原调用及已有结果续接，不要重复执行工具。"
		detail["context_change"] = invalid.Change
		switch invalid.Change {
		case "calls":
			detail["assistant_call_count"] = invalid.EchoCount
			detail["received_outputs"] = invalid.Received
			if invalid.Mismatch != "" {
				detail["call_mismatch"] = invalid.Mismatch
			}
			advice = "缺少原工具调用或调用内容不匹配。请原样回传调用 ID、工具名、参数和同批已有结果，不要重新执行工具。"
		case "model":
			advice = "续接选择的模型发生变化。请检查分组映射，使用发出工具调用时的模型和已有结果。"
		case "tool_choice":
			advice = "本轮只支持纯文本续答，无法强制调用工具。请保留已有结果，恢复原上下文或允许文字回答。"
		case "user", "images":
			advice = "原用户问题或图片缺失、发生变化。请保留原消息和图片，或在新消息中说明任务和已有结果。"
		}
	case !errors.Is(err, cursorincluded.ErrInvalidToolOutput):
		return
	}
	detail["category"], detail["advice"] = category, advice
	raw, _ := json.Marshal(detail)
	setOpsUpstreamError(c, 0, "", string(raw))
}

// The operator sees the slot in the account's original, ordered configuration,
// not its index in the filtered list used to resume an existing tool call.
func cursorSlot(keys []cursorkeys.Config, leased string) int {
	for i, cfg := range keys {
		if cfg.Key == leased {
			return i + 1
		}
	}
	return 0
}

type cursorProgress struct {
	cursorincluded.HistoryOutcome
	InferenceAttempts int    `json:"inference_attempts,omitempty"`
	InferenceSlot     int    `json:"inference_first_slot,omitempty"`
	InferenceFrames   int    `json:"inference_first_frames,omitempty"`
	InferenceRetry    string `json:"inference_retry,omitempty"`
	PromptChars       int    `json:"prompt_chars"`
	ToolResultChars   int    `json:"tool_result_chars"`
	TextChars         int    `json:"text_chars"`
	ThinkingChars     int    `json:"thinking_chars"`
	TextSent          bool   `json:"text_sent"`
}

type cursorFailureDetail struct {
	cursorcloud.IncludedFailure
	cursorProgress
	Operation string `json:"operation"`
	BatchRef  string `json:"batch_ref,omitempty"`
	Slot      int    `json:"cursor_slot,omitempty"`
	ElapsedMS int64  `json:"elapsed_ms"`
	Stream    bool   `json:"stream"`
	HasDelta  bool   `json:"received_delta"`
	Advice    string `json:"advice"`
}

func cursorRequestID(ctx context.Context, c *gin.Context) string {
	if id, _ := ctx.Value(ctxkey.RequestID).(string); id != "" {
		return id
	}
	return c.Writer.Header().Get("X-Request-Id")
}

// These descriptions belong only in the administrator's Ops record. Never
// include provider free text, SDK options, tool arguments or key material.
func cursorFailureAdvice(category string) (string, string) {
	switch category {
	case "authentication":
		return "认证失败", "检查该账号对应的 Cursor Key 是否有效，并核对失败阶段是否为本地 Bridge 认证。"
	case "permission_denied":
		return "访问被拒绝", "检查团队权限、模型访问范围及账号状态。"
	case "model":
		return "模型不可用", "检查模型映射、模型名称及该账号可用的模型列表。"
	case "context_length":
		return "上下文过长", "缩短对话历史、工具输出或附件后再试。"
	case "request_too_large":
		return "请求体过大", "检查输入、图片和工具定义的大小。"
	case "invalid_request":
		return "请求参数被拒绝", "检查模型参数、工具定义和输入格式。"
	case "content_policy":
		return "内容策略拒绝", "核对上游内容策略与请求内容。"
	case "quota_exhausted":
		return "额度耗尽", "检查该凭据的额度和后台禁用状态。"
	case "billing_required":
		return "需要按量计费", "核对团队计费设置；此错误不等于额度耗尽。"
	case "rate_limited":
		return "触发限流", "检查该 Key 的近 60 秒请求量、并发及冷却状态。"
	case "rate_limit_hint":
		return "疑似限流", "仅有错误文本提示；核对团队限额和其他请求，未据此禁用 Key。"
	case "overloaded", "unavailable":
		return "服务繁忙或不可用", "对比同一时段其他 Key 和模型的失败情况。"
	case "timeout":
		return "等待超时", "按失败阶段检查 Bridge 启动、网络延迟或工具等待时长。"
	case "canceled":
		return "任务被取消", "检查客户端断开、任务取消和服务重启记录。"
	case "bridge_binary", "bridge_startup":
		return "Bridge 启动失败", "检查 cursor-sdk-bridge.exe 所在目录、执行权限和服务启动日志。"
	case "bridge_transport", "stream_interrupted":
		return "Bridge 连接或流中断", "检查本机 Bridge 进程是否退出，结合帧数和首个增量判断中断位置。"
	case "sdk_transport":
		return "SDK 报告网络异常", "检查 SDK 到上游的网络连通性和同时段的连接错误。"
	case "bridge_protocol", "frame_too_large", "missing_agent_id":
		return "Bridge 响应格式异常", "检查 Bridge 版本、返回帧大小和创建 Agent 的响应。"
	case "tool_error", "tool_capacity", "tool_required":
		return "工具调用异常", "检查工具定义、调用要求及正在等待的工具会话数。"
	case "usage_missing":
		return "缺少用量数据", "模型可能已完成；核对用量记录，不要直接重放任务。"
	case "empty_result":
		return "没有返回文本", "核对 SDK 结束状态和返回帧数。"
	case "incomplete_run":
		return "未收到完成状态", "检查流中断或 Bridge 提前退出记录。"
	case "sdk_internal":
		return "SDK 报告内部错误", "上游仅给出通用内部错误；按请求 ID、阶段和时间对照服务日志。"
	case "provider_http_error", "provider_request_error":
		return "Bridge HTTP 请求失败", "检查 Bridge HTTP 状态和失败阶段，勿将网关状态视为 Cursor 原始状态。"
	default:
		return "未能确定具体原因", "根据请求 ID、失败阶段、错误来源和同一时段的服务日志继续排查。"
	}
}

// Record one authoritative attempt before JSON or SSE error delivery. The
// public response gets only the sanitized error, never this admin snapshot.
func recordCursorIncludedFailure(ctx context.Context, c *gin.Context, account *Account, operation string, slot int, start time.Time, stream, hasDelta bool, progress cursorProgress, err error) error {
	if err == nil || errors.Is(err, cursorincluded.ErrInvalidToolOutput) || errors.Is(err, cursorincluded.ErrRoundStore) {
		return err
	}
	err = cursorcloud.WrapIncludedFailure(cursorcloud.IncludedStageTerminal, "gateway_result", err)
	f, _ := cursorcloud.IncludedFailureOf(err)
	title, advice := cursorFailureAdvice(f.Category)
	if f.Source == "sdk_result" && f.ProviderCode == "unrecognized" && f.Category == "unclassified" {
		title = "SDK 返回未识别的错误码"
		advice = "Bridge HTTP 200 不代表推理成功。未核实为可重试的临时错误，请按请求 ID 核对 SDK 运行状态与用量。"
	}
	if f.MessageHint {
		title += "（依据错误文本推断）"
	}
	if f.Source == "tool_turn_context" && f.Category == "timeout" {
		advice = "本轮请求的等待时间已用尽（含更短的请求截止时间）。核对请求超时设置；如同一 batch_ref 有 history continuation available after timeout 日志，可用原历史和原结果继续一次，不要重新执行工具。"
	}
	switch {
	case f.RetryBlocked == "incomplete_usage":
		advice = "SDK 返回的用量不完整或无法核对，未据此估算费用或自动重发。请按请求 ID 核对上游用量。"
	case f.RetryBlocked != "":
		advice = "SDK 返回的状态或运行标识不一致，未自动重发。请核对同一请求的上游记录。"
	case progress.InferenceAttempts == 2:
		advice = "首次推理在输出前收到 SDK 失败状态，已自动重试一次。当前记录为第二次结果。" + advice
	case progress.RetryAvailable:
		advice = "纯文本回答中断，可用原账号、原历史、原调用和相同结果再提交一次以重新生成回答；不要重新执行工具。"
	case progress.PublishFailed:
		advice = "未能确认历史续答凭据，检查 Redis 与批次领取状态。不要重新执行工具。"
	case progress.RetryDecision == "final_attempt":
		advice = "本批次补答次数已用完。请保留已有结果，发送新的用户消息继续，不要重复执行工具。"
	}
	detail := cursorFailureDetail{
		cursorProgress:  progress,
		IncludedFailure: f, Operation: operation, Slot: slot, ElapsedMS: time.Since(start).Milliseconds(),
		Stream: stream, HasDelta: hasDelta, Advice: advice, BatchRef: c.GetString(cursorBatchRefKey),
	}
	raw, _ := json.Marshal(detail)
	message := fmt.Sprintf("Cursor Included · %s · 上游 Key #%d · %s · %s", title, slot, operation, f.String())
	// HTTP 200 is the successful Connect envelope, not a failed upstream
	// status. It is still visible as bridge_http_status in the detail.
	status := f.HTTPStatus
	if status < 400 {
		status = 0
	}
	setOpsUpstreamError(c, status, message, string(raw))
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		Platform: PlatformCursor, AccountID: account.ID, UpstreamStatusCode: status,
		Kind: "cursor_included", Stage: string(f.Stage), Scope: operation, Reason: f.Category,
		Message: message, Detail: string(raw),
	})
	slog.WarnContext(ctx, "Cursor Included request failed", "request_id", cursorRequestID(ctx, c), "account_id", account.ID,
		"batch_ref", detail.BatchRef,
		"cursor_slot", slot, "operation", operation, "stage", f.Stage, "source", f.Source, "category", f.Category,
		"provider_code", f.ProviderCode, "bridge_http_status", f.HTTPStatus, "sdk_status", f.SDKStatus,
		"frames", f.Frames, "elapsed_ms", detail.ElapsedMS, "stream", stream, "received_delta", hasDelta,
		"text_sent", progress.TextSent, "text_chars", progress.TextChars, "thinking_chars", progress.ThinkingChars,
		"prompt_chars", progress.PromptChars, "tool_result_chars", progress.ToolResultChars,
		"inference_attempts", progress.InferenceAttempts, "inference_retry", progress.InferenceRetry,
		"retry_blocked", f.RetryBlocked,
		"history_attempts", progress.Attempts, "history_retry", progress.RetryDecision,
		"history_retry_available", progress.RetryAvailable, "history_publish_failed", progress.PublishFailed)
	return err
}
