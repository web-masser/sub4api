package admin

// EmailManagementHandler implements the administrator's mailbox inventory.
//
// Mailbox records are intentionally stored in the existing settings table.  The
// settings table is already present on every supported database, so adding this
// module does not require a schema migration.  The value is a versioned JSON
// document and is protected by a process-local mutex while it is read/updated.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/response"
	"github.com/MACOS-DO/sub4api/internal/reauthorize"
	"github.com/MACOS-DO/sub4api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const (
	emailManagementSettingKey = "admin_email_management_records"
	defaultACRedeemURL        = "https://ac.getmodel.net/api/redeem"
	maxEmailImportBytes       = 2 << 20
	maxEmailImportLines       = 10000
	maxEmailBatchNameLength   = 128
)

const (
	emailTypeMicrosoft = "microsoft"
	emailTypeICloud    = "icloud"
	emailTypeAC        = "ac"
	emailTypeCamodel   = "camodel"
	emailType2FA       = "2fa"
	emailTypeKyon888   = "kyon888"
)

// EmailRecord is the JSON representation returned to the admin UI. Raw keeps
// the complete imported record, including fields that this server does not
// need to understand. AuthRaw stores the most recent kyon888 provider result.
type EmailRecord struct {
	ID               int64           `json:"id"`
	Type             string          `json:"type"`
	Email            string          `json:"email,omitempty"`
	Phone            string          `json:"phone,omitempty"`
	ChatGPTAccountID string          `json:"chatgpt_account_id,omitempty"`
	Password         string          `json:"password,omitempty"`
	ClientID         string          `json:"client_id,omitempty"`
	Token            string          `json:"token,omitempty"`
	PickupAddress    string          `json:"pickup_address,omitempty"`
	TotpSecret       string          `json:"totp_secret,omitempty"`
	Code             string          `json:"code,omitempty"`
	ResultToken      string          `json:"result_token,omitempty"`
	Status           string          `json:"status,omitempty"`
	Error            string          `json:"error,omitempty"`
	AuthStatus       string          `json:"auth_status,omitempty"` // "pending" | "authorized" | "failed"
	AuthError        string          `json:"auth_error,omitempty"`
	AuthAt           *time.Time      `json:"auth_at,omitempty"`
	TotpRunStatus    string          `json:"totp_run_status,omitempty"` // idle | running | success | failed
	TotpError        string          `json:"totp_error,omitempty"`
	TotpChangedAt    *time.Time      `json:"totp_changed_at,omitempty"`
	TotpAccountState string          `json:"totp_account_state,omitempty"`
	TotpPlan         string          `json:"totp_plan,omitempty"`
	TotpLog          []Change2FALogLine `json:"totp_log,omitempty"`
	Raw              json.RawMessage `json:"raw,omitempty"`
	AuthBatchID      string          `json:"auth_batch_id,omitempty"`
	AuthJobID        string          `json:"auth_job_id,omitempty"`
	AuthRaw          json.RawMessage `json:"auth_raw,omitempty"`
	BatchID          string          `json:"batch_id,omitempty"`
	BatchName        string          `json:"batch_name,omitempty"`
	BatchCreatedAt   time.Time       `json:"batch_created_at,omitempty"`
	CreatedAt        time.Time       `json:"created_at"`
	UpdatedAt        time.Time       `json:"updated_at"`
}

// EmailBatch summarizes one import operation. A batch is global by ID, while
// the optional type filter on the delete endpoint can scope removal to one
// mailbox type. Count reflects the records included in the current list
// filter.
type EmailBatch struct {
	BatchID        string    `json:"batch_id"`
	BatchName      string    `json:"batch_name"`
	Type           string    `json:"type"`
	BatchCreatedAt time.Time `json:"batch_created_at"`
	Count          int       `json:"count"`
}

type emailManagementState struct {
	Version int           `json:"version"`
	NextID  int64         `json:"next_id"`
	Items   []EmailRecord `json:"items"`
}

// EmailManagementHandler handles mailbox imports and AC redemption.
type EmailManagementHandler struct {
	settings            service.SettingRepository
	client              *http.Client
	endpoint            string
	kyon888Endpoint     string
	kyon888PollInterval time.Duration
	kyon888Timeout      time.Duration
	mu                  sync.Mutex
}

// NewEmailManagementHandler is the Wire constructor used by the production
// server. The AC endpoint and credentials are read from environment variables
// at request time (see redeemAndPopulate), allowing rotation without a restart.
func NewEmailManagementHandler(settings service.SettingRepository) *EmailManagementHandler {
	return NewEmailManagementHandlerWithHTTP(settings, &http.Client{Timeout: 30 * time.Second}, "")
}

// NewEmailManagementHandlerWithHTTP is useful for tests and for embedders that
// need to provide a custom transport or AC endpoint.
func NewEmailManagementHandlerWithHTTP(settings service.SettingRepository, client *http.Client, endpoint string) *EmailManagementHandler {
	return NewEmailManagementHandlerWithEndpoints(settings, client, endpoint, "")
}

// NewEmailManagementHandlerWithEndpoints is useful for tests that need to
// provide both the AC redeem endpoint and the kyon888 API endpoint.
func NewEmailManagementHandlerWithEndpoints(settings service.SettingRepository, client *http.Client, endpoint, kyon888Endpoint string) *EmailManagementHandler {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	return &EmailManagementHandler{
		settings:            settings,
		client:              client,
		endpoint:            strings.TrimSpace(endpoint),
		kyon888Endpoint:     strings.TrimSpace(kyon888Endpoint),
		kyon888PollInterval: defaultKyon888PollInterval,
		kyon888Timeout:      defaultKyon888Timeout,
	}
}

// List handles GET /api/v1/admin/emails?type=...
func (h *EmailManagementHandler) List(c *gin.Context) {
	h.mu.Lock()
	defer h.mu.Unlock()
	state, err := h.load(c.Request.Context())
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	if err := h.reconcileStaleTotpRunsLocked(c.Request.Context(), state); err != nil {
		response.ErrorFrom(c, err)
		return
	}
	typ, err := normalizeEmailType(c.Query("type"), true)
	if err != nil {
		response.BadRequest(c, err.Error())
		return
	}
	items := make([]EmailRecord, 0, len(state.Items))
	for _, item := range state.Items {
		if typ == "" || item.Type == typ {
			listed := item
			listed.TotpLog = nil
			items = append(items, listed)
		}
	}
	batches := summarizeEmailBatches(items)
	response.Success(c, gin.H{
		"items":       items,
		"total":       len(items),
		"batches":     batches,
		"batch_count": len(batches),
	})
}

// Get handles GET /api/v1/admin/emails/:id.
func (h *EmailManagementHandler) Get(c *gin.Context) {
	id, ok := parseEmailID(c)
	if !ok {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	state, err := h.load(c.Request.Context())
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	for _, item := range state.Items {
		if item.ID == id {
			response.Success(c, item)
			return
		}
	}
	response.NotFound(c, "email record not found")
}

type importEmailsRequest struct {
	Type       string   `json:"type"`
	Content    string   `json:"content"`
	Lines      []string `json:"lines"`
	Items      []string `json:"items"`
	BatchName  string   `json:"batch_name"`
	BatchLabel string   `json:"batch_label"` // compatibility alias used by older clients
}

type importFailure struct {
	Line  int    `json:"line"`
	Input string `json:"input,omitempty"`
	Error string `json:"error"`
}

// refreshFailure identifies an AC record that could not be refreshed. The
// record itself is still returned in the batch response with status="error"
// and its error field populated, so callers can render the latest state.
type refreshFailure struct {
	ID    int64  `json:"id"`
	Code  string `json:"code,omitempty"`
	Error string `json:"error"`
}

// Import handles POST /api/v1/admin/emails/import. Content may be pasted text;
// the frontend's file picker sends the same field after reading the file.
func (h *EmailManagementHandler) Import(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxEmailImportBytes)
	var req importEmailsRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "invalid request: "+err.Error())
		return
	}
	typ, err := normalizeEmailType(req.Type, false)
	if err != nil {
		response.BadRequest(c, err.Error())
		return
	}
	lines := make([]string, 0)
	if req.Content != "" {
		lines = append(lines, strings.Split(strings.ReplaceAll(req.Content, "\r\n", "\n"), "\n")...)
	}
	lines = append(lines, req.Lines...)
	lines = append(lines, req.Items...)
	if len(lines) == 0 {
		response.BadRequest(c, "content must contain at least one line")
		return
	}
	if len(lines) > maxEmailImportLines {
		response.BadRequest(c, fmt.Sprintf("too many lines (maximum %d)", maxEmailImportLines))
		return
	}
	batchCreatedAt := time.Now().UTC()
	batchName := strings.TrimSpace(req.BatchName)
	if batchName == "" {
		batchName = strings.TrimSpace(req.BatchLabel)
	}
	if len([]rune(batchName)) > maxEmailBatchNameLength {
		response.BadRequest(c, fmt.Sprintf("batch_name is too long (maximum %d characters)", maxEmailBatchNameLength))
		return
	}
	if batchName == "" {
		batchName = defaultEmailBatchName(typ, batchCreatedAt)
	}
	batchID := newEmailBatchID()

	h.mu.Lock()
	defer h.mu.Unlock()
	state, err := h.load(c.Request.Context())
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	imported := make([]EmailRecord, 0, len(lines))
	failures := make([]importFailure, 0)
	for index, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		record, parseErr := parseEmailLine(typ, line)
		if parseErr != nil {
			failures = append(failures, importFailure{Line: index + 1, Input: line, Error: parseErr.Error()})
			continue
		}
		record.ID = state.NextID
		state.NextID++
		now := time.Now().UTC()
		record.CreatedAt, record.UpdatedAt = now, now
		record.BatchID = batchID
		record.BatchName = batchName
		record.BatchCreatedAt = batchCreatedAt
		if isRedeemableEmailType(typ) {
			if redeemErr := h.redeemAndPopulate(c.Request.Context(), &record); redeemErr != nil {
				record.Status = "error"
				record.Error = redeemErr.Error()
				if len(record.Raw) == 0 {
					record.Raw = errorRaw(redeemErr)
				}
				failures = append(failures, importFailure{Line: index + 1, Input: line, Error: redeemErr.Error()})
			} else {
				record.Status = "redeemed"
			}
		} else {
			record.Status = "imported"
		}
		state.Items = append(state.Items, record)
		imported = append(imported, record)
	}
	if len(imported) == 0 {
		response.BadRequest(c, "no valid records to import")
		return
	}
	if err := h.save(c.Request.Context(), state); err != nil {
		response.ErrorFrom(c, err)
		return
	}
	batch := EmailBatch{
		BatchID:        batchID,
		BatchName:      batchName,
		Type:           typ,
		BatchCreatedAt: batchCreatedAt,
		Count:          len(imported),
	}
	response.Success(c, gin.H{
		"items":      imported,
		"imported":   len(imported),
		"failed":     failures,
		"batch":      batch,
		"batch_id":   batchID,
		"batch_name": batchName,
	})
}

// Delete handles DELETE /api/v1/admin/emails/:id.
func (h *EmailManagementHandler) Delete(c *gin.Context) {
	id, ok := parseEmailID(c)
	if !ok {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	state, err := h.load(c.Request.Context())
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	for i, item := range state.Items {
		if item.ID == id {
			state.Items = append(state.Items[:i], state.Items[i+1:]...)
			if err := h.save(c.Request.Context(), state); err != nil {
				response.ErrorFrom(c, err)
				return
			}
			response.Success(c, gin.H{"deleted": id})
			return
		}
	}
	response.NotFound(c, "email record not found")
}

// DeleteBatch handles DELETE /api/v1/admin/emails/batches/:batch_id. When a
// type query parameter is supplied, only records of that mailbox type are
// removed; without it the batch ID is treated as global.
func (h *EmailManagementHandler) DeleteBatch(c *gin.Context) {
	batchID := strings.TrimSpace(c.Param("batch_id"))
	if batchID == "" {
		batchID = strings.TrimSpace(c.Query("batch_id"))
	}
	h.deleteBatch(c, batchID)
}

// deleteBatch contains the shared implementation for the path-based batch
// endpoint and the backwards-compatible DELETE /emails?batch_id=... form.
func (h *EmailManagementHandler) deleteBatch(c *gin.Context, batchID string) {
	if batchID == "" || len(batchID) > 256 {
		response.BadRequest(c, "invalid email batch ID")
		return
	}
	typ, err := normalizeEmailType(c.Query("type"), true)
	if err != nil {
		response.BadRequest(c, err.Error())
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	state, err := h.load(c.Request.Context())
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	kept := make([]EmailRecord, 0, len(state.Items))
	removed := 0
	for _, item := range state.Items {
		if item.BatchID == batchID && (typ == "" || item.Type == typ) {
			removed++
			continue
		}
		kept = append(kept, item)
	}
	if removed == 0 {
		response.NotFound(c, "email batch not found")
		return
	}
	state.Items = kept
	if err := h.save(c.Request.Context(), state); err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, gin.H{
		"batch_id": batchID,
		"type":     typ,
		"deleted":  removed,
	})
}

// Clear handles DELETE /api/v1/admin/emails (optionally ?type=... or
// ?batch_id=... for clients that use the original collection endpoint).
func (h *EmailManagementHandler) Clear(c *gin.Context) {
	if batchID := strings.TrimSpace(c.Query("batch_id")); batchID != "" {
		h.deleteBatch(c, batchID)
		return
	}
	typ, err := normalizeEmailType(c.Query("type"), true)
	if err != nil {
		response.BadRequest(c, err.Error())
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	state, err := h.load(c.Request.Context())
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	removed := 0
	if typ == "" {
		removed = len(state.Items)
		state.Items = []EmailRecord{}
	} else {
		kept := state.Items[:0]
		for _, item := range state.Items {
			if item.Type == typ {
				removed++
				continue
			}
			kept = append(kept, item)
		}
		state.Items = kept
	}
	if err := h.save(c.Request.Context(), state); err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, gin.H{"deleted": removed})
}

// Refresh handles POST /api/v1/admin/emails/:id/refresh for AC records.
func (h *EmailManagementHandler) Refresh(c *gin.Context) {
	id, ok := parseEmailID(c)
	if !ok {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	state, err := h.load(c.Request.Context())
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	for i := range state.Items {
		if state.Items[i].ID != id {
			continue
		}
		if !isRedeemableEmailType(state.Items[i].Type) {
			response.BadRequest(c, "only AC or CAMODEL records can be refreshed")
			return
		}
		state.Items[i].Error = ""
		state.Items[i].UpdatedAt = time.Now().UTC()
		if err := h.redeemAndPopulate(c.Request.Context(), &state.Items[i]); err != nil {
			state.Items[i].Status = "error"
			state.Items[i].Error = err.Error()
			if len(state.Items[i].Raw) == 0 {
				state.Items[i].Raw = errorRaw(err)
			}
			// Preserve the failed refresh state whenever possible, but do not hide
			// a persistence failure behind the upstream 502 response. Returning the
			// repository error makes the failure actionable and avoids telling the
			// caller that the record was saved when it was not.
			if saveErr := h.save(c.Request.Context(), state); saveErr != nil {
				response.ErrorFrom(c, saveErr)
				return
			}
			response.Error(c, http.StatusBadGateway, "AC redeem failed: "+err.Error())
			return
		}
		state.Items[i].Status = "redeemed"
		if err := h.save(c.Request.Context(), state); err != nil {
			response.ErrorFrom(c, err)
			return
		}
		response.Success(c, state.Items[i])
		return
	}
	response.NotFound(c, "email record not found")
}

// RefreshAllAC handles POST /api/v1/admin/emails/ac/refresh-all.
func (h *EmailManagementHandler) RefreshAllAC(c *gin.Context) {
	h.refreshAllRedeemable(c, emailTypeAC)
}

// RefreshAllCamodel handles POST /api/v1/admin/emails/camodel/refresh-all.
func (h *EmailManagementHandler) RefreshAllCamodel(c *gin.Context) {
	h.refreshAllRedeemable(c, emailTypeCamodel)
}

// refreshAllRedeemable retries every persisted authorization code of the given
// redeemable mailbox type in one request, saving successful and failed
// outcomes together. A redeem failure is recorded per item and does not abort
// the remaining refreshes; the response contains summary counts and the
// current records for the UI.
func (h *EmailManagementHandler) refreshAllRedeemable(c *gin.Context, typ string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	state, err := h.load(c.Request.Context())
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	items := make([]EmailRecord, 0)
	failures := make([]refreshFailure, 0)
	refreshed := 0
	for i := range state.Items {
		if state.Items[i].Type != typ {
			continue
		}
		state.Items[i].Error = ""
		state.Items[i].UpdatedAt = time.Now().UTC()
		if redeemErr := h.redeemAndPopulate(c.Request.Context(), &state.Items[i]); redeemErr != nil {
			state.Items[i].Status = "error"
			state.Items[i].Error = redeemErr.Error()
			if len(state.Items[i].Raw) == 0 {
				state.Items[i].Raw = errorRaw(redeemErr)
			}
			failures = append(failures, refreshFailure{
				ID: state.Items[i].ID, Code: state.Items[i].Code, Error: redeemErr.Error(),
			})
		} else {
			state.Items[i].Status = "redeemed"
			state.Items[i].Error = ""
			refreshed++
		}
		items = append(items, state.Items[i])
	}

	if err := h.save(c.Request.Context(), state); err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, gin.H{
		"items":     items,
		"total":     len(items),
		"refreshed": refreshed,
		"failed":    len(failures),
		"failures":  failures,
	})
}

// FindByEmail returns the mailbox inventory records whose Email equals the
// given address (case-insensitive), in 2fa → microsoft → camodel → icloud → ac → kyon888
// priority order.
// It backs the 重新授权 auto-match flow: the account email is looked up here so
// the matching 取件方式 is resolved without any manual selection.
func (h *EmailManagementHandler) FindByEmail(ctx context.Context, email string) ([]EmailRecord, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		return nil, nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	state, err := h.load(ctx)
	if err != nil {
		return nil, err
	}
	priority := emailMatchPriority()
	matches := make([]EmailRecord, 0, 3)
	for _, item := range state.Items {
		if strings.ToLower(strings.TrimSpace(item.Email)) == email {
			matches = append(matches, item)
		}
	}
	sort.SliceStable(matches, func(i, j int) bool {
		return priority[matches[i].Type] < priority[matches[j].Type]
	})
	return matches, nil
}

// ACCredentials exposes the configured AC redeem request credentials (cookie
// and/or authorization header) so the reauthorize flow can call
// /api/redeem/<resultToken>/mail/latest with the same auth as this handler.
func (h *EmailManagementHandler) ACCredentials(ctx context.Context) (cookie, authorization string) {
	return configuredACCookie(h.settings, ctx), configuredACAuthorization(h.settings, ctx)
}

func (h *EmailManagementHandler) load(ctx context.Context) (*emailManagementState, error) {
	if h.settings == nil {
		return nil, errors.New("email management settings repository is not configured")
	}
	raw, err := h.settings.GetValue(ctx, emailManagementSettingKey)
	if err != nil {
		if errors.Is(err, service.ErrSettingNotFound) {
			return &emailManagementState{Version: 1, NextID: 1, Items: []EmailRecord{}}, nil
		}
		return nil, err
	}
	var state emailManagementState
	if err := json.Unmarshal([]byte(raw), &state); err != nil {
		return nil, fmt.Errorf("decode email management records: %w", err)
	}
	if state.Version == 0 {
		state.Version = 1
	}
	if state.NextID < 1 {
		state.NextID = 1
	}
	// Reconcile NextID against every persisted item, rather than only doing so
	// when the field is missing. This prevents ID reuse if an older/corrupted
	// settings value contains a stale (but positive) next_id.
	for _, item := range state.Items {
		if item.ID >= state.NextID {
			state.NextID = item.ID + 1
		}
	}
	if state.Items == nil {
		state.Items = []EmailRecord{}
	}
	normalizeEmailBatchFields(state.Items)
	return &state, nil
}

const (
	legacyEmailBatchName = "Legacy records"
	zeroEmailBatchTime   = int64(0)
)

// normalizeEmailBatchFields adds deterministic synthetic batch metadata to
// records written by versions predating batch support. It also fills missing
// metadata on partially migrated records, without requiring a database
// migration or changing the persisted value until the next write.
func normalizeEmailBatchFields(items []EmailRecord) {
	if len(items) == 0 {
		return
	}
	legacyTimes := make(map[string]time.Time)
	batchTimes := make(map[string]time.Time)
	for i := range items {
		items[i].BatchID = strings.TrimSpace(items[i].BatchID)
		items[i].BatchName = strings.TrimSpace(items[i].BatchName)
	}
	for _, item := range items {
		candidate := item.BatchCreatedAt
		if candidate.IsZero() {
			candidate = item.CreatedAt
		}
		if item.BatchID == "" {
			key := legacyEmailBatchID(item.Type)
			if candidate.IsZero() {
				continue
			}
			if previous, ok := legacyTimes[key]; !ok || candidate.Before(previous) {
				legacyTimes[key] = candidate
			}
			continue
		}
		if candidate.IsZero() {
			continue
		}
		if previous, ok := batchTimes[item.BatchID]; !ok || candidate.Before(previous) {
			batchTimes[item.BatchID] = candidate
		}
	}
	for i := range items {
		item := &items[i]
		if item.BatchID == "" {
			item.BatchID = legacyEmailBatchID(item.Type)
			item.BatchName = legacyEmailBatchName
			item.BatchCreatedAt = legacyTimes[item.BatchID]
			if item.BatchCreatedAt.IsZero() {
				item.BatchCreatedAt = time.Unix(zeroEmailBatchTime, 0).UTC()
			}
			continue
		}
		if item.BatchName == "" {
			item.BatchName = "Imported batch"
		}
		if item.BatchCreatedAt.IsZero() {
			item.BatchCreatedAt = batchTimes[item.BatchID]
		}
		if item.BatchCreatedAt.IsZero() {
			item.BatchCreatedAt = item.CreatedAt
		}
		if item.BatchCreatedAt.IsZero() {
			item.BatchCreatedAt = time.Unix(zeroEmailBatchTime, 0).UTC()
		}
	}
}

func legacyEmailBatchID(typ string) string {
	typ = strings.ToLower(strings.TrimSpace(typ))
	if typ == "" {
		typ = "unknown"
	}
	return "legacy-" + typ
}

func newEmailBatchID() string {
	return "batch-" + uuid.NewString()
}

func defaultEmailBatchName(typ string, createdAt time.Time) string {
	return fmt.Sprintf("%s import %s", typ, createdAt.Format("2006-01-02 15:04:05"))
}

// summarizeEmailBatches groups records by the globally unique batch ID. A
// batch normally contains one mailbox type because imports are type-scoped;
// if hand-edited legacy data mixes types, Type is left empty to indicate that
// the batch is mixed rather than emitting duplicate batch IDs.
func summarizeEmailBatches(items []EmailRecord) []EmailBatch {
	groups := make(map[string]EmailBatch)
	for _, item := range items {
		batchID := item.BatchID
		if batchID == "" {
			batchID = legacyEmailBatchID(item.Type)
		}
		key := batchID
		batch, ok := groups[key]
		if !ok {
			batch = EmailBatch{
				BatchID:        batchID,
				BatchName:      item.BatchName,
				Type:           item.Type,
				BatchCreatedAt: item.BatchCreatedAt,
			}
		} else if batch.Type != item.Type {
			batch.Type = ""
		}
		if batch.BatchName == "" {
			batch.BatchName = "Imported batch"
		}
		if batch.BatchCreatedAt.IsZero() || (!item.BatchCreatedAt.IsZero() && item.BatchCreatedAt.Before(batch.BatchCreatedAt)) {
			batch.BatchCreatedAt = item.BatchCreatedAt
		}
		batch.Count++
		groups[key] = batch
	}
	batches := make([]EmailBatch, 0, len(groups))
	for _, batch := range groups {
		batches = append(batches, batch)
	}
	sort.SliceStable(batches, func(i, j int) bool {
		if batches[i].BatchCreatedAt.Equal(batches[j].BatchCreatedAt) {
			return batches[i].BatchID < batches[j].BatchID
		}
		return batches[i].BatchCreatedAt.After(batches[j].BatchCreatedAt)
	})
	return batches
}

func (h *EmailManagementHandler) save(ctx context.Context, state *emailManagementState) error {
	if state == nil {
		return errors.New("nil email management state")
	}
	if state.Items == nil {
		state.Items = []EmailRecord{}
	}
	state.Version = 1
	b, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("encode email management records: %w", err)
	}
	return h.settings.Set(ctx, emailManagementSettingKey, string(b))
}

func normalizeEmailType(raw string, allowEmpty bool) (string, error) {
	typ := strings.ToLower(strings.TrimSpace(raw))
	if typ == "" && allowEmpty {
		return "", nil
	}
	switch typ {
	case emailType2FA, emailTypeMicrosoft, emailTypeICloud, emailTypeAC, emailTypeCamodel, emailTypeKyon888:
		return typ, nil
	default:
		return "", fmt.Errorf("type must be 2fa, microsoft, icloud, ac, camodel, or kyon888")
	}
}

func isRedeemableEmailType(typ string) bool {
	return typ == emailTypeAC || typ == emailTypeCamodel
}

func emailMatchPriority() map[string]int {
	return map[string]int{
		emailType2FA:       0,
		emailTypeMicrosoft: 1,
		emailTypeCamodel:   2,
		emailTypeICloud:    3,
		emailTypeAC:        4,
		emailTypeKyon888:   5,
	}
}

func microsoftPickupRaw(rec EmailRecord) string {
	return strings.Join([]string{rec.Email, rec.Password, rec.ClientID, rec.Token}, "----")
}

func hasMicrosoftPickup(rec EmailRecord) bool {
	return strings.TrimSpace(rec.Email) != "" &&
		strings.TrimSpace(rec.Password) != "" &&
		strings.TrimSpace(rec.ClientID) != "" &&
		strings.TrimSpace(rec.Token) != ""
}

func parseEmailLine(typ, line string) (EmailRecord, error) {
	parts := strings.Split(line, "----")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	switch typ {
	case emailTypeMicrosoft:
		if len(parts) != 4 || parts[0] == "" || parts[1] == "" || parts[2] == "" || parts[3] == "" {
			return EmailRecord{}, errors.New("Microsoft format must be email----password----clientid----token")
		}
		return EmailRecord{Type: typ, Email: parts[0], Password: parts[1], ClientID: parts[2], Token: parts[3]}, nil
	case emailTypeICloud:
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			return EmailRecord{}, errors.New("iCloud format must be email----pickup address")
		}
		return EmailRecord{Type: typ, Email: parts[0], PickupAddress: parts[1]}, nil
	case emailTypeAC:
		if len(parts) != 1 || len(parts[0]) > 256 {
			return EmailRecord{}, errors.New("invalid AC authorization code")
		}
		return EmailRecord{Type: typ, Code: parts[0]}, nil
	case emailTypeCamodel:
		if len(parts) != 1 || len(parts[0]) > 256 {
			return EmailRecord{}, errors.New("invalid CAMODEL authorization code")
		}
		return EmailRecord{Type: typ, Code: parts[0]}, nil
	case emailType2FA:
		if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
			return EmailRecord{}, errors.New("2FA format must be email----password----BASE32 secret")
		}
		secret, err := reauthorize.NormalizeTotpSecret(parts[2])
		if err != nil {
			return EmailRecord{}, err
		}
		return EmailRecord{Type: typ, Email: parts[0], Password: parts[1], TotpSecret: secret}, nil
	case emailTypeKyon888:
		var payload map[string]json.RawMessage
		if err := json.Unmarshal([]byte(line), &payload); err != nil {
			return EmailRecord{}, fmt.Errorf("kyon888 format must be one JSON object per line: %w", err)
		}
		email := jsonStringField(payload, "email")
		if email == "" {
			return EmailRecord{}, errors.New("kyon888 JSON record requires a non-empty email field")
		}
		raw := json.RawMessage(append([]byte(nil), []byte(strings.TrimSpace(line))...))
		return EmailRecord{
			Type:             typ,
			Email:            email,
			Phone:            jsonStringField(payload, "phone"),
			ChatGPTAccountID: jsonStringField(payload, "chatgpt_account_id"),
			Raw:              raw,
		}, nil
	default:
		return EmailRecord{}, errors.New("unsupported email type")
	}
}

func jsonStringField(payload map[string]json.RawMessage, key string) string {
	raw, ok := payload[key]
	if !ok || len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var value string
	if err := json.Unmarshal(raw, &value); err == nil {
		return strings.TrimSpace(value)
	}
	var number json.Number
	if err := json.Unmarshal(raw, &number); err == nil {
		return strings.TrimSpace(number.String())
	}
	return ""
}

func parseEmailID(c *gin.Context) (int64, bool) {
	id, err := strconv.ParseInt(strings.TrimSpace(c.Param("id")), 10, 64)
	if err != nil || id <= 0 {
		response.BadRequest(c, "invalid email record ID")
		return 0, false
	}
	return id, true
}

func errorRaw(err error) json.RawMessage {
	b, _ := json.Marshal(gin.H{"error": err.Error()})
	return b
}

type acRedeemAccount struct {
	Email string `json:"email"`
}

type acRedeemMailbox struct {
	Email     string `json:"email"`
	HasPickup bool   `json:"hasPickup"`
	Outlook   struct {
		Email        string `json:"email"`
		Password     string `json:"password"`
		ClientID     string `json:"clientId"`
		RefreshToken string `json:"refreshToken"`
		Line         string `json:"line"`
	} `json:"outlook"`
}

// acRedeemPayload is the redeem payload used by both the legacy flat response
// and the nested result object returned by ac.getmodel.net.
type acRedeemPayload struct {
	Status      string           `json:"status"`
	ResultToken string           `json:"resultToken"`
	Account     acRedeemAccount  `json:"account"`
	Mailbox     acRedeemMailbox  `json:"mailbox"`
}

type acRedeemResponse struct {
	acRedeemPayload
	Result *acRedeemPayload `json:"result"`
}

func (r acRedeemResponse) payload() acRedeemPayload {
	if r.Result == nil {
		return r.acRedeemPayload
	}
	out := *r.Result
	if strings.TrimSpace(out.ResultToken) == "" {
		out.ResultToken = r.ResultToken
	}
	if strings.TrimSpace(out.Account.Email) == "" {
		out.Account = r.Account
	}
	if strings.TrimSpace(out.Mailbox.Email) == "" && strings.TrimSpace(out.Mailbox.Outlook.Email) == "" && strings.TrimSpace(out.Mailbox.Outlook.Line) == "" {
		out.Mailbox = r.Mailbox
	}
	return out
}

func isFailedACRedeemStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "error", "invalid", "failed":
		return true
	default:
		return false
	}
}

func (h *EmailManagementHandler) redeemAndPopulate(ctx context.Context, record *EmailRecord) error {
	if record == nil || record.Code == "" {
		if record != nil && record.Type == emailTypeCamodel {
			return errors.New("CAMODEL code is empty")
		}
		return errors.New("AC code is empty")
	}
	endpoint := h.endpoint
	if endpoint == "" {
		endpoint = strings.TrimSpace(os.Getenv("AC_REDEEM_URL"))
		if endpoint == "" {
			endpoint = defaultACRedeemURL
		}
	}
	body, err := json.Marshal(struct {
		Code string `json:"code"`
	}{Code: record.Code})
	if err != nil {
		return err
	}
	redeemCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(redeemCtx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("create AC redeem request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Origin", "https://ac.getmodel.net")
	req.Header.Set("Referer", "https://ac.getmodel.net/")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	if cookie := configuredACCookie(h.settings, redeemCtx); cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	if auth := configuredACAuthorization(h.settings, redeemCtx); auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return fmt.Errorf("AC redeem request: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return fmt.Errorf("read AC redeem response: %w", err)
	}
	if !json.Valid(raw) {
		return fmt.Errorf("AC redeem returned non-JSON status %d", resp.StatusCode)
	}
	var parsed acRedeemResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return fmt.Errorf("decode AC redeem response: %w", err)
	}
	record.Raw = append(record.Raw[:0], raw...)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("AC redeem returned status %d", resp.StatusCode)
	}
	if isFailedACRedeemStatus(parsed.Status) {
		return fmt.Errorf("AC redeem status: %s", parsed.Status)
	}
	payload := parsed.payload()
	if isFailedACRedeemStatus(payload.Status) {
		return fmt.Errorf("AC redeem status: %s", payload.Status)
	}
	record.ResultToken = strings.TrimSpace(payload.ResultToken)
	if payload.Account.Email != "" {
		record.Email = payload.Account.Email
	} else if payload.Mailbox.Email != "" {
		record.Email = payload.Mailbox.Email
	}
	if record.Type == emailTypeCamodel {
		if err := applyCamodelOutlook(record, payload); err != nil {
			return err
		}
	} else if record.ResultToken == "" {
		return errors.New("AC redeem response missing resultToken")
	}
	return nil
}

func applyCamodelOutlook(record *EmailRecord, parsed acRedeemPayload) error {
	if record == nil {
		return errors.New("CAMODEL record is empty")
	}
	line := strings.TrimSpace(parsed.Mailbox.Outlook.Line)
	if line != "" {
		outlook, err := parseEmailLine(emailTypeMicrosoft, line)
		if err != nil {
			return fmt.Errorf("CAMODEL outlook line: %w", err)
		}
		record.Email = outlook.Email
		record.Password = outlook.Password
		record.ClientID = outlook.ClientID
		record.Token = outlook.Token
		return nil
	}

	email := strings.TrimSpace(parsed.Mailbox.Outlook.Email)
	if email == "" {
		email = strings.TrimSpace(parsed.Mailbox.Email)
	}
	if email == "" {
		email = strings.TrimSpace(parsed.Account.Email)
	}
	password := strings.TrimSpace(parsed.Mailbox.Outlook.Password)
	clientID := strings.TrimSpace(parsed.Mailbox.Outlook.ClientID)
	token := strings.TrimSpace(parsed.Mailbox.Outlook.RefreshToken)
	if email == "" || password == "" || clientID == "" || token == "" {
		return errors.New("CAMODEL redeem response missing mailbox.outlook credentials")
	}
	record.Email = email
	record.Password = password
	record.ClientID = clientID
	record.Token = token
	return nil
}

// configuredACCookie supports either a complete Cookie header or the raw
// card_exchange_admin value. Secrets are never included in API responses.
func configuredACCookie(settings service.SettingRepository, ctx context.Context) string {
	cookie := strings.TrimSpace(os.Getenv("AC_REDEEM_COOKIE"))
	if cookie == "" {
		cookie = strings.TrimSpace(os.Getenv("AC_REDEEM_ADMIN_COOKIE"))
	}
	if cookie == "" && settings != nil {
		if v, err := settings.GetValue(ctx, "admin_email_ac_redeem_cookie"); err == nil {
			cookie = strings.TrimSpace(v)
		}
	}
	if cookie != "" && !strings.Contains(cookie, "=") {
		cookie = "card_exchange_admin=" + cookie
	}
	return cookie
}

func configuredACAuthorization(settings service.SettingRepository, ctx context.Context) string {
	auth := strings.TrimSpace(os.Getenv("AC_REDEEM_AUTHORIZATION"))
	if auth == "" && settings != nil {
		if v, err := settings.GetValue(ctx, "admin_email_ac_redeem_authorization"); err == nil {
			auth = strings.TrimSpace(v)
		}
	}
	return auth
}
