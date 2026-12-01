package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	defaultKyon888APIURL       = "https://401.kyon888.xyz"
	defaultKyon888Country      = "JP"
	defaultKyon888PollInterval = 1 * time.Second
	defaultKyon888Timeout      = 10 * time.Minute
	maxKyon888ResponseBytes    = 4 << 20
	kyon888CDKSettingKey       = "admin_email_kyon888_cdk"
	kyon888CountrySettingKey   = "admin_email_kyon888_country"
)

var (
	kyon888SensitiveErrorPattern = regexp.MustCompile(`(?i)((access[_ -]?token|refresh[_ -]?token|id[_ -]?token|token|password|cdk|cookie|authorization)\s*["']?\s*[:=]\s*)("[^"]*"|'[^']*'|[^\s,;}\]]+)`)
	kyon888BearerTokenPattern    = regexp.MustCompile(`(?i)\bBearer\s+\S+`)
)

type kyon888AuthorizeOptions struct {
	Country string
}

type kyon888ProgressFunc func(level, message string)

type kyon888BatchProgress struct {
	Total   int
	Queued  int
	Running int
	OK      int
	Failed  int
	Unknown int
}

type kyon888Credentials struct {
	Email            string
	Phone            string
	AccessToken      string
	RefreshToken     string
	IDToken          string
	ChatGPTAccountID string
	OaiDID           string
	UserAgent        string
	Plus1MFree       string
	Promo            string
}

type kyon888JobResult struct {
	JobID       string
	Email       string
	Status      string
	Error       string
	OK          bool
	Credentials kyon888Credentials
	Raw         json.RawMessage
}

type kyon888BatchResult struct {
	BatchID  string
	Jobs     []kyon888JobResult
	Progress kyon888BatchProgress
	Raw      json.RawMessage
}

type kyon888PollState string

const (
	kyon888PollPending kyon888PollState = "pending"
	kyon888PollSuccess kyon888PollState = "success"
	kyon888PollFailed  kyon888PollState = "failed"
)

// authorizeKyon888 submits one or more mailbox addresses to kyon888 and
// waits for the provider batch to reach a terminal state. The caller gets the
// latest provider JSON even when one of the jobs failed, so it can persist the
// diagnostic result without exposing the CDK in logs.
func (h *EmailManagementHandler) authorizeKyon888(
	ctx context.Context,
	emails []string,
	options kyon888AuthorizeOptions,
	progress kyon888ProgressFunc,
) (*kyon888BatchResult, error) {
	normalizedEmails := make([]string, 0, len(emails))
	seen := make(map[string]struct{}, len(emails))
	for _, email := range emails {
		email = strings.TrimSpace(email)
		if email == "" {
			continue
		}
		if _, exists := seen[strings.ToLower(email)]; exists {
			continue
		}
		seen[strings.ToLower(email)] = struct{}{}
		normalizedEmails = append(normalizedEmails, email)
	}
	if len(normalizedEmails) == 0 {
		return nil, fmt.Errorf("kyon888 requires at least one email")
	}

	cdk := configuredKyon888CDK(h.settings, ctx)
	if cdk == "" {
		return nil, fmt.Errorf("kyon888 CDK is required; save it in the global kyon888 configuration or set KYON888_CDK")
	}

	country := normalizeKyon888Country(options.Country)
	if country == "" {
		country = configuredKyon888Country(h.settings, ctx)
	}

	baseURL := h.kyon888BaseURL()
	timeout := h.kyon888Timeout
	if timeout <= 0 {
		timeout = defaultKyon888Timeout
	}
	requestCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	emitKyon888Progress(progress, "info", fmt.Sprintf(
		"kyon888 准备提交授权：邮箱 %d 个，国家 %s，最长等待 %s",
		len(normalizedEmails), country, timeout,
	))

	acquireBody, err := json.Marshal(map[string]any{
		"emails":  normalizedEmails,
		"cdk":     cdk,
		"country": country,
	})
	if err != nil {
		return nil, fmt.Errorf("encode kyon888 acquire request: %w", err)
	}
	acquireRaw, err := h.kyon888JSONRequest(requestCtx, http.MethodPost, baseURL+"/api/acquire", acquireBody)
	if err != nil {
		return nil, err
	}

	acquireDoc, err := decodeKyon888Object(acquireRaw)
	if err != nil {
		return nil, fmt.Errorf("decode kyon888 acquire response: %w", err)
	}
	if ok, present := kyon888BoolField(acquireDoc, "ok"); present && !ok {
		return nil, fmt.Errorf("kyon888 acquire request was rejected%s", kyon888ErrorSuffix(acquireDoc))
	}
	batchID := kyon888StringField(acquireDoc, "batch_id", "batchId", "id")
	if batchID == "" {
		return nil, fmt.Errorf("kyon888 acquire response did not include a batch_id")
	}
	jobIDs := kyon888StringSliceField(acquireDoc, "job_ids", "jobIds")
	jobCount := len(jobIDs)
	if jobCount == 0 {
		jobCount = len(normalizedEmails)
	}
	emitKyon888Progress(progress, "info", fmt.Sprintf("kyon888 已创建批次 batch_id=%s，任务数 %d", batchID, jobCount))

	resultURL := baseURL + "/api/batches/" + url.PathEscape(batchID)
	pollCount := 0
	for {
		pollCount++
		pollRaw, pollErr := h.kyon888JSONRequest(requestCtx, http.MethodGet, resultURL, nil)
		if pollErr != nil {
			emitKyon888Progress(progress, "error", "kyon888 探测请求失败: "+pollErr.Error())
			return nil, pollErr
		}
		result, state, stateErr := parseKyon888BatchResponse(pollRaw, normalizedEmails, jobIDs, batchID)
		emitKyon888Progress(progress, "info", fmt.Sprintf("kyon888 探测 #%d：%s", pollCount, formatKyon888BatchProgress(result.Progress, result.Jobs)))
		if state == kyon888PollSuccess || state == kyon888PollFailed {
			if stateErr != nil {
				emitKyon888Progress(progress, "error", "kyon888 探测结束：授权失败: "+stateErr.Error())
				return &result, stateErr
			}
			emitKyon888Progress(progress, "success", "kyon888 探测结束：授权任务已完成")
			return &result, nil
		}
		if stateErr != nil {
			return &result, stateErr
		}

		interval := h.kyon888PollInterval
		if interval <= 0 {
			interval = defaultKyon888PollInterval
		}
		timer := time.NewTimer(interval)
		select {
		case <-requestCtx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			if requestCtx.Err() == context.DeadlineExceeded {
				emitKyon888Progress(progress, "error", fmt.Sprintf("kyon888 授权等待超时：已达到 %s", timeout))
				return &result, fmt.Errorf("kyon888 authorization timed out after %s", timeout)
			}
			return &result, requestCtx.Err()
		case <-timer.C:
		}
	}
}

func (h *EmailManagementHandler) kyon888BaseURL() string {
	baseURL := strings.TrimSpace(h.kyon888Endpoint)
	if baseURL == "" {
		baseURL = strings.TrimSpace(os.Getenv("KYON888_API_URL"))
	}
	if baseURL == "" {
		baseURL = defaultKyon888APIURL
	}
	return strings.TrimRight(baseURL, "/")
}

func configuredKyon888CDK(settings interface {
	GetValue(context.Context, string) (string, error)
}, ctx context.Context) string {
	if cdk := strings.TrimSpace(os.Getenv("KYON888_CDK")); cdk != "" {
		return cdk
	}
	if settings != nil {
		if cdk, err := settings.GetValue(ctx, kyon888CDKSettingKey); err == nil {
			return strings.TrimSpace(cdk)
		}
	}
	return ""
}

func configuredKyon888Country(settings interface {
	GetValue(context.Context, string) (string, error)
}, ctx context.Context) string {
	if settings != nil {
		if country, err := settings.GetValue(ctx, kyon888CountrySettingKey); err == nil {
			if normalized := normalizeKyon888Country(country); normalized != "" {
				return normalized
			}
		}
	}
	if country := normalizeKyon888Country(os.Getenv("KYON888_COUNTRY")); country != "" {
		return country
	}
	return defaultKyon888Country
}

func normalizeKyon888Country(country string) string {
	country = strings.ToUpper(strings.TrimSpace(country))
	if len(country) > 16 {
		return ""
	}
	return country
}

func (h *EmailManagementHandler) kyon888JSONRequest(ctx context.Context, method, endpoint string, body []byte) ([]byte, error) {
	var reader io.Reader
	if len(body) > 0 {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return nil, fmt.Errorf("create kyon888 request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}

	client := h.client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("kyon888 request failed: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxKyon888ResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("read kyon888 response: %w", err)
	}
	if !json.Valid(raw) {
		return nil, fmt.Errorf("kyon888 returned non-JSON status %d", resp.StatusCode)
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		detail := kyon888ResponseError(raw)
		if detail == "" {
			return nil, fmt.Errorf("kyon888 returned HTTP status %d", resp.StatusCode)
		}
		return nil, fmt.Errorf("kyon888 returned HTTP status %d: %s", resp.StatusCode, detail)
	}
	return raw, nil
}

func parseKyon888BatchResponse(raw []byte, expectedEmails, jobIDs []string, batchID string) (kyon888BatchResult, kyon888PollState, error) {
	result := kyon888BatchResult{
		BatchID: batchID,
		Raw:     append(json.RawMessage(nil), raw...),
	}
	doc, err := decodeKyon888Object(raw)
	if err != nil {
		return result, kyon888PollFailed, fmt.Errorf("decode kyon888 batch response: %w", err)
	}
	if ok, present := kyon888BoolField(doc, "ok"); present && !ok {
		return result, kyon888PollFailed, fmt.Errorf("kyon888 batch query was rejected%s", kyon888ErrorSuffix(doc))
	}

	payload := doc
	if nested, ok := kyon888MapField(doc, "data", "result"); ok {
		if _, hasJobs := kyon888Value(doc, "jobs"); !hasJobs {
			payload = nested
		}
	}

	rawJobs := kyon888ArrayField(payload, "jobs")
	for index, rawJob := range rawJobs {
		jobMap, ok := rawJob.(map[string]any)
		if !ok {
			continue
		}
		job := parseKyon888Job(jobMap)
		if job.JobID == "" && index < len(jobIDs) {
			job.JobID = jobIDs[index]
		}
		if job.Email == "" && index < len(expectedEmails) {
			job.Email = expectedEmails[index]
		}
		result.Jobs = append(result.Jobs, job)
	}
	if len(result.Jobs) == 0 {
		status := strings.ToLower(strings.TrimSpace(kyon888StringField(payload, "status", "state")))
		if status != "" || hasKyon888Credentials(extractKyon888Credentials(payload)) {
			job := kyon888JobResult{
				JobID:       firstKyon888String(jobIDs),
				Email:       firstKyon888String(expectedEmails),
				Status:      status,
				OK:          true,
				Credentials: extractKyon888Credentials(payload),
				Raw:         append(json.RawMessage(nil), raw...),
			}
			if ok, present := kyon888BoolField(payload, "ok"); present {
				job.OK = ok
			}
			job.Error = kyon888ErrorField(payload)
			result.Jobs = append(result.Jobs, job)
		}
	}

	result.Progress = summarizeKyon888BatchProgress(payload, result.Jobs, len(expectedEmails))

	jobFailed := false
	jobSucceeded := false
	jobActive := false
	var firstFailure string
	for _, job := range result.Jobs {
		status := strings.ToLower(strings.TrimSpace(job.Status))
		switch {
		case !job.OK:
			jobFailed = true
			if firstFailure == "" {
				firstFailure = job.Error
			}
		case kyon888StatusFailed(status):
			jobFailed = true
			if firstFailure == "" {
				firstFailure = job.Error
			}
		case kyon888StatusSucceeded(status):
			jobSucceeded = true
		default:
			jobActive = true
		}
		if job.Error != "" && !kyon888StatusSucceeded(status) {
			jobFailed = true
			if firstFailure == "" {
				firstFailure = job.Error
			}
		}
	}

	if result.Progress.Queued > 0 || result.Progress.Running > 0 {
		return result, kyon888PollPending, nil
	}
	if jobFailed || result.Progress.Failed > 0 {
		if firstFailure == "" {
			firstFailure = "provider reported an authorization failure"
		}
		return result, kyon888PollFailed, fmt.Errorf("kyon888 authorization failed: %s", firstFailure)
	}
	if jobSucceeded || result.Progress.OK > 0 {
		return result, kyon888PollSuccess, nil
	}
	if jobActive {
		return result, kyon888PollPending, nil
	}

	// An empty but otherwise successful response is not enough to create an
	// account. Keep polling while the provider has not declared completion.
	return result, kyon888PollPending, nil
}

func summarizeKyon888BatchProgress(payload map[string]any, jobs []kyon888JobResult, expectedCount int) kyon888BatchProgress {
	var progress kyon888BatchProgress
	if summary, ok := kyon888MapField(payload, "summary"); ok {
		progress.Total = kyon888IntField(summary, "total", "count")
		progress.Queued = kyon888IntField(summary, "queued", "waiting", "pending")
		progress.Running = kyon888IntField(summary, "running", "processing", "active")
		progress.Failed = kyon888IntField(summary, "error", "errors", "failed")
		progress.OK = kyon888IntField(summary, "ok", "success", "completed")
		progress.Unknown = kyon888IntField(summary, "unknown")
	}

	if len(jobs) > 0 && progress.Queued == 0 && progress.Running == 0 && progress.OK == 0 && progress.Failed == 0 {
		progress = kyon888BatchProgress{Total: progress.Total}
		for _, job := range jobs {
			switch {
			case !job.OK || kyon888StatusFailed(job.Status):
				progress.Failed++
			case kyon888StatusSucceeded(job.Status):
				progress.OK++
			case kyon888StatusQueued(job.Status):
				progress.Queued++
			case kyon888StatusRunning(job.Status):
				progress.Running++
			default:
				progress.Unknown++
			}
		}
	}

	if progress.Total < len(jobs) {
		progress.Total = len(jobs)
	}
	if progress.Total < expectedCount {
		progress.Total = expectedCount
	}
	counted := progress.Queued + progress.Running + progress.OK + progress.Failed + progress.Unknown
	if progress.Total < counted {
		progress.Total = counted
	}
	if progress.Unknown == 0 && progress.Total > counted {
		progress.Unknown = progress.Total - counted
	}
	return progress
}

func formatKyon888BatchProgress(progress kyon888BatchProgress, jobs []kyon888JobResult) string {
	text := fmt.Sprintf(
		"queued=%d running=%d ok=%d error=%d unknown=%d jobs=%d/%d",
		progress.Queued, progress.Running, progress.OK, progress.Failed, progress.Unknown,
		len(jobs), progress.Total,
	)
	if statuses := formatKyon888JobStatuses(jobs); statuses != "" {
		text += "；" + statuses
	}
	return text
}

func formatKyon888JobStatuses(jobs []kyon888JobResult) string {
	if len(jobs) == 0 {
		return ""
	}
	const maxShown = 5
	parts := make([]string, 0, minInt(len(jobs), maxShown))
	for index, job := range jobs {
		if index >= maxShown {
			break
		}
		email := strings.TrimSpace(job.Email)
		if email == "" {
			email = fmt.Sprintf("job-%d", index+1)
		}
		status := strings.TrimSpace(job.Status)
		if status == "" {
			status = "unknown"
		}
		parts = append(parts, email+"="+status)
	}
	if len(jobs) > maxShown {
		parts = append(parts, fmt.Sprintf("+%d more", len(jobs)-maxShown))
	}
	return "jobs: " + strings.Join(parts, ", ")
}

func minInt(left, right int) int {
	if left < right {
		return left
	}
	return right
}

func parseKyon888Job(job map[string]any) kyon888JobResult {
	result := kyon888JobResult{
		JobID:       kyon888StringField(job, "job_id", "jobId", "id"),
		Email:       kyon888StringField(job, "email"),
		Status:      strings.ToLower(strings.TrimSpace(kyon888StringField(job, "status", "state"))),
		OK:          true,
		Credentials: extractKyon888Credentials(job),
	}
	if ok, present := kyon888BoolField(job, "ok"); present {
		result.OK = ok
	}
	result.Error = kyon888ErrorField(job)
	result.Raw, _ = json.Marshal(job)
	return result
}

func kyon888StatusSucceeded(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "ok", "success", "succeeded", "complete", "completed", "done", "authorized":
		return true
	default:
		return false
	}
}

func kyon888StatusFailed(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "error", "failed", "failure", "invalid", "rejected", "denied":
		return true
	default:
		return false
	}
}

func kyon888StatusQueued(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "queued", "pending", "waiting":
		return true
	default:
		return false
	}
}

func kyon888StatusRunning(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "running", "processing", "active", "in_progress", "authorizing":
		return true
	default:
		return false
	}
}

func emitKyon888Progress(progress kyon888ProgressFunc, level, message string) {
	if progress != nil {
		progress(level, message)
	}
}

func extractKyon888Credentials(value any) kyon888Credentials {
	var result kyon888Credentials
	var walk func(any)
	walk = func(current any) {
		switch typed := current.(type) {
		case []any:
			for _, item := range typed {
				walk(item)
			}
		case map[string]any:
			// Provider responses commonly put fresh credentials under result,
			// data, account, or credentials. Visit those containers first.
			for _, key := range []string{"result", "data", "account", "credentials"} {
				if nested, ok := kyon888Value(typed, key); ok {
					if text, ok := nested.(string); ok {
						var decoded any
						if json.Unmarshal([]byte(text), &decoded) == nil {
							walk(decoded)
						}
					} else {
						walk(nested)
					}
				}
			}
			for key, nested := range typed {
				normalized := normalizeKyon888Key(key)
				switch normalized {
				case "email":
					setKyonString(&result.Email, nested)
				case "phone":
					setKyonString(&result.Phone, nested)
				case "accesstoken":
					setKyonString(&result.AccessToken, nested)
				case "refreshtoken":
					setKyonString(&result.RefreshToken, nested)
				case "idtoken":
					setKyonString(&result.IDToken, nested)
				case "chatgptaccountid", "chatgptaccount", "accountid":
					setKyonString(&result.ChatGPTAccountID, nested)
				case "oaidid":
					setKyonString(&result.OaiDID, nested)
				case "ua", "useragent":
					setKyonString(&result.UserAgent, nested)
				case "plus1mfree":
					setKyonString(&result.Plus1MFree, nested)
				case "promo":
					setKyonString(&result.Promo, nested)
				}
			}
			for key, nested := range typed {
				if normalizeKyon888Key(key) != "result" &&
					normalizeKyon888Key(key) != "data" &&
					normalizeKyon888Key(key) != "account" &&
					normalizeKyon888Key(key) != "credentials" {
					walk(nested)
				}
			}
		}
	}
	walk(value)
	return result
}

func kyon888CredentialsFromRecord(record *EmailRecord) kyon888Credentials {
	if record == nil {
		return kyon888Credentials{}
	}
	result := kyon888Credentials{
		Email:            strings.TrimSpace(record.Email),
		Phone:            strings.TrimSpace(record.Phone),
		ChatGPTAccountID: strings.TrimSpace(record.ChatGPTAccountID),
	}
	if len(record.Raw) > 0 {
		var decoded any
		if json.Unmarshal(record.Raw, &decoded) == nil {
			result = mergeKyon888Credentials(extractKyon888Credentials(decoded), result)
		}
	}
	return result
}

func mergeKyon888Credentials(primary, fallback kyon888Credentials) kyon888Credentials {
	if primary.Email == "" {
		primary.Email = fallback.Email
	}
	if primary.Phone == "" {
		primary.Phone = fallback.Phone
	}
	if primary.AccessToken == "" {
		primary.AccessToken = fallback.AccessToken
	}
	if primary.RefreshToken == "" {
		primary.RefreshToken = fallback.RefreshToken
	}
	if primary.IDToken == "" {
		primary.IDToken = fallback.IDToken
	}
	if primary.ChatGPTAccountID == "" {
		primary.ChatGPTAccountID = fallback.ChatGPTAccountID
	}
	if primary.OaiDID == "" {
		primary.OaiDID = fallback.OaiDID
	}
	if primary.UserAgent == "" {
		primary.UserAgent = fallback.UserAgent
	}
	if primary.Plus1MFree == "" {
		primary.Plus1MFree = fallback.Plus1MFree
	}
	if primary.Promo == "" {
		primary.Promo = fallback.Promo
	}
	return primary
}

func (c kyon888Credentials) hasAccessToken() bool {
	return strings.TrimSpace(c.AccessToken) != ""
}

func hasKyon888Credentials(c kyon888Credentials) bool {
	return c.Email != "" ||
		c.Phone != "" ||
		c.AccessToken != "" ||
		c.RefreshToken != "" ||
		c.IDToken != "" ||
		c.ChatGPTAccountID != "" ||
		c.OaiDID != "" ||
		c.UserAgent != "" ||
		c.Plus1MFree != "" ||
		c.Promo != ""
}

func (c kyon888Credentials) accountCredentials() map[string]any {
	credentials := make(map[string]any)
	if c.AccessToken != "" {
		credentials["access_token"] = c.AccessToken
	}
	if c.RefreshToken != "" {
		credentials["refresh_token"] = c.RefreshToken
	}
	if c.IDToken != "" {
		credentials["id_token"] = c.IDToken
	}
	if c.Email != "" {
		credentials["email"] = c.Email
	}
	if c.ChatGPTAccountID != "" {
		credentials["chatgpt_account_id"] = c.ChatGPTAccountID
	}
	if c.UserAgent != "" {
		credentials["user_agent"] = c.UserAgent
	}
	return credentials
}

func (h *EmailManagementHandler) UpdateKyon888AuthResult(
	ctx context.Context,
	id int64,
	authStatus,
	authErr,
	batchID,
	jobID string,
	raw json.RawMessage,
	credentials kyon888Credentials,
) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	state, err := h.load(ctx)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	for index := range state.Items {
		if state.Items[index].ID != id {
			continue
		}
		item := &state.Items[index]
		if credentials.Email != "" {
			item.Email = strings.TrimSpace(credentials.Email)
		}
		if credentials.Phone != "" {
			item.Phone = strings.TrimSpace(credentials.Phone)
		}
		if credentials.ChatGPTAccountID != "" {
			item.ChatGPTAccountID = strings.TrimSpace(credentials.ChatGPTAccountID)
		}
		if strings.TrimSpace(batchID) != "" {
			item.AuthBatchID = strings.TrimSpace(batchID)
		}
		if strings.TrimSpace(jobID) != "" {
			item.AuthJobID = strings.TrimSpace(jobID)
		}
		if len(raw) > 0 {
			item.AuthRaw = append(item.AuthRaw[:0], raw...)
		}
		item.AuthStatus = strings.TrimSpace(authStatus)
		item.AuthError = strings.TrimSpace(authErr)
		item.AuthAt = &now
		item.UpdatedAt = now
		return h.save(ctx, state)
	}
	return fmt.Errorf("email record not found: %d", id)
}

func decodeKyon888Object(raw []byte) (map[string]any, error) {
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	return doc, nil
}

func kyon888Value(object map[string]any, keys ...string) (any, bool) {
	for _, key := range keys {
		if value, ok := object[key]; ok {
			return value, true
		}
	}
	for actual, value := range object {
		for _, key := range keys {
			if strings.EqualFold(actual, key) {
				return value, true
			}
		}
	}
	return nil, false
}

func kyon888MapField(object map[string]any, keys ...string) (map[string]any, bool) {
	value, ok := kyon888Value(object, keys...)
	if !ok {
		return nil, false
	}
	typed, ok := value.(map[string]any)
	return typed, ok
}

func kyon888ArrayField(object map[string]any, keys ...string) []any {
	value, ok := kyon888Value(object, keys...)
	if !ok {
		return nil
	}
	typed, _ := value.([]any)
	return typed
}

func kyon888StringField(object map[string]any, keys ...string) string {
	value, ok := kyon888Value(object, keys...)
	if !ok {
		return ""
	}
	return kyon888AnyString(value)
}

func kyon888StringSliceField(object map[string]any, keys ...string) []string {
	value, ok := kyon888Value(object, keys...)
	if !ok {
		return nil
	}
	array, ok := value.([]any)
	if !ok {
		return nil
	}
	result := make([]string, 0, len(array))
	for _, item := range array {
		if text := kyon888AnyString(item); text != "" {
			result = append(result, text)
		}
	}
	return result
}

func kyon888BoolField(object map[string]any, keys ...string) (bool, bool) {
	value, ok := kyon888Value(object, keys...)
	if !ok {
		return false, false
	}
	switch typed := value.(type) {
	case bool:
		return typed, true
	case string:
		parsed, err := strconv.ParseBool(strings.TrimSpace(typed))
		return parsed, err == nil
	default:
		return false, false
	}
}

func kyon888IntField(object map[string]any, keys ...string) int {
	value, ok := kyon888Value(object, keys...)
	if !ok {
		return 0
	}
	switch typed := value.(type) {
	case float64:
		return int(typed)
	case json.Number:
		n, _ := typed.Int64()
		return int(n)
	case int:
		return typed
	case string:
		n, _ := strconv.Atoi(strings.TrimSpace(typed))
		return n
	default:
		return 0
	}
}

func kyon888ErrorField(object map[string]any) string {
	value, ok := kyon888Value(object, "error", "message", "reason", "detail")
	if !ok {
		return ""
	}
	if text := kyon888AnyString(value); text != "" {
		return text
	}
	if nested, ok := value.(map[string]any); ok {
		return kyon888StringField(nested, "message", "error", "detail")
	}
	return ""
}

func kyon888ResponseError(value any) string {
	switch typed := value.(type) {
	case []byte:
		var decoded any
		if json.Unmarshal(typed, &decoded) != nil {
			return ""
		}
		return kyon888ResponseError(decoded)
	case map[string]any:
		if message := kyon888ErrorField(typed); message != "" {
			return sanitizeKyon888Error(message)
		}
		if code := kyon888StringField(typed, "code", "error_code", "errorCode"); code != "" {
			return sanitizeKyon888Error(code)
		}
		for _, key := range []string{"data", "result", "error"} {
			nested, ok := kyon888Value(typed, key)
			if ok {
				if message := kyon888ResponseError(nested); message != "" {
					return message
				}
			}
		}
	case string:
		return sanitizeKyon888Error(typed)
	}
	return ""
}

func kyon888ErrorSuffix(value any) string {
	if detail := kyon888ResponseError(value); detail != "" {
		return ": " + detail
	}
	return ""
}

func sanitizeKyon888Error(message string) string {
	message = strings.TrimSpace(strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, message))
	if message == "" {
		return ""
	}
	message = kyon888SensitiveErrorPattern.ReplaceAllString(message, `${1}[redacted]`)
	message = kyon888BearerTokenPattern.ReplaceAllString(message, "Bearer [redacted]")
	if len(message) > 512 {
		message = message[:512] + "..."
	}
	return message
}

func kyon888AnyString(value any) string {
	switch typed := value.(type) {
	case string:
		return strings.TrimSpace(typed)
	case json.Number:
		return strings.TrimSpace(typed.String())
	case float64:
		return strings.TrimSpace(strconv.FormatFloat(typed, 'f', -1, 64))
	case bool:
		return strconv.FormatBool(typed)
	default:
		return ""
	}
}

func setKyonString(target *string, value any) {
	if target == nil || *target != "" {
		return
	}
	*target = kyon888AnyString(value)
}

func normalizeKyon888Key(key string) string {
	key = strings.ToLower(strings.TrimSpace(key))
	key = strings.NewReplacer("_", "", "-", "", " ", "").Replace(key)
	return key
}

func firstKyon888String(values []string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}
