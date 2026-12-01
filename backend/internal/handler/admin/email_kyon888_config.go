package admin

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/response"
	"github.com/gin-gonic/gin"
)

type kyon888ConfigResponse struct {
	CDKConfigured bool   `json:"cdk_configured"`
	Country       string `json:"country"`
}

type kyon888CDKQuotaResponse struct {
	CDKConfigured bool      `json:"cdk_configured"`
	OK            bool      `json:"ok"`
	Remaining     int       `json:"remaining"`
	Quota         int       `json:"quota"`
	Used          int       `json:"used"`
	CheckedAt     time.Time `json:"checked_at"`
	Error         string    `json:"error,omitempty"`
}

type updateKyon888ConfigRequest struct {
	CDK     *string `json:"cdk"`
	Country string  `json:"country"`
}

// GetKyon888Config returns the global kyon888 configuration without exposing
// the CDK itself.
// GET /api/v1/admin/emails/kyon888/config
func (h *EmailManagementHandler) GetKyon888Config(c *gin.Context) {
	if h.settings == nil {
		response.InternalError(c, "email management settings repository is not configured")
		return
	}
	response.Success(c, h.kyon888ConfigResponse(c))
}

// UpdateKyon888Config saves the global kyon888 CDK and country. An empty CDK
// deliberately leaves the existing value unchanged, so a masked secret never
// needs to be sent back from the browser.
// PUT /api/v1/admin/emails/kyon888/config
func (h *EmailManagementHandler) UpdateKyon888Config(c *gin.Context) {
	if h.settings == nil {
		response.InternalError(c, "email management settings repository is not configured")
		return
	}

	var req updateKyon888ConfigRequest
	if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
		response.BadRequest(c, "invalid request: "+err.Error())
		return
	}

	country := normalizeKyon888Country(req.Country)
	if strings.TrimSpace(req.Country) != "" && country == "" {
		response.BadRequest(c, "country must be at most 16 characters")
		return
	}
	if country == "" {
		country = defaultKyon888Country
	}

	ctx := c.Request.Context()
	if req.CDK != nil {
		if cdk := strings.TrimSpace(*req.CDK); cdk != "" {
			if err := h.settings.Set(ctx, kyon888CDKSettingKey, cdk); err != nil {
				response.ErrorFrom(c, err)
				return
			}
		}
	}
	if err := h.settings.Set(ctx, kyon888CountrySettingKey, country); err != nil {
		response.ErrorFrom(c, err)
		return
	}

	response.Success(c, h.kyon888ConfigResponse(c))
}

// CheckKyon888CDK queries the provider for the global CDK quota without
// exposing the CDK to the browser.
// POST /api/v1/admin/emails/kyon888/cdk/check
func (h *EmailManagementHandler) CheckKyon888CDK(c *gin.Context) {
	if h.settings == nil {
		response.InternalError(c, "email management settings repository is not configured")
		return
	}

	quota, err := h.checkKyon888CDKQuota(c.Request.Context())
	if err != nil {
		response.Error(c, http.StatusBadGateway, err.Error())
		return
	}
	response.Success(c, quota)
}

func (h *EmailManagementHandler) kyon888ConfigResponse(c *gin.Context) kyon888ConfigResponse {
	return kyon888ConfigResponse{
		CDKConfigured: configuredKyon888CDK(h.settings, c.Request.Context()) != "",
		Country:       configuredKyon888Country(h.settings, c.Request.Context()),
	}
}

func (h *EmailManagementHandler) checkKyon888CDKQuota(ctx context.Context) (kyon888CDKQuotaResponse, error) {
	out := kyon888CDKQuotaResponse{CheckedAt: time.Now().UTC()}
	cdk := configuredKyon888CDK(h.settings, ctx)
	if cdk == "" {
		out.Error = "kyon888 CDK 未配置"
		return out, nil
	}
	out.CDKConfigured = true

	body, err := json.Marshal(map[string]string{"cdk": cdk})
	if err != nil {
		return out, err
	}
	requestCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	raw, err := h.kyon888JSONRequest(requestCtx, http.MethodPost, h.kyon888BaseURL()+"/api/cdk/check", body)
	if err != nil {
		return out, err
	}
	doc, err := decodeKyon888Object(raw)
	if err != nil {
		return out, err
	}
	ok, present := kyon888BoolField(doc, "ok", "success")
	if present {
		out.OK = ok
	} else {
		out.OK = true
	}
	out.Remaining = kyon888IntField(doc, "remaining", "left", "remain")
	out.Quota = kyon888IntField(doc, "quota", "total", "limit")
	out.Used = kyon888IntField(doc, "used", "usage")
	if !out.OK {
		out.Error = kyon888ResponseError(doc)
		if out.Error == "" {
			out.Error = "kyon888 CDK check failed"
		}
	}
	return out, nil
}
