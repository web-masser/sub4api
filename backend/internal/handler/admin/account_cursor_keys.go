package admin

import (
	"strconv"

	"github.com/MACOS-DO/sub4api/internal/pkg/response"
	"github.com/MACOS-DO/sub4api/internal/server/middleware"
	"github.com/MACOS-DO/sub4api/internal/service"
	"github.com/gin-gonic/gin"
)

// GetCursorEditKeys is intentionally separate from account details, usage
// polling and lists. Its route has the same step-up guard as credential export.
func (h *AccountHandler) GetCursorEditKeys(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	// Plaintext is for the interactive edit dialog, even on installations
	// where the configurable step-up requirement has been switched off.
	if reason, machine := middleware.MachineCredentialReason(c); machine {
		middleware.AbortWithError(c, 403, reason, "Cursor keys can only be read in an administrator session")
		return
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		response.BadRequest(c, "Invalid account ID")
		return
	}
	a, err := h.adminService.GetAccount(c.Request.Context(), id)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	keys, err := service.CursorKeysForEdit(a)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, keys)
}

func (h *AccountHandler) GetCursorKeyStatuses(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	var req struct {
		IDs []int64 `form:"id" binding:"required,min=1,max=100,dive,gt=0"`
	}
	if err := c.ShouldBindQuery(&req); err != nil {
		response.BadRequest(c, "Expected 1 to 100 account IDs")
		return
	}
	ctx := c.Request.Context()
	accounts, err := h.adminService.GetAccountsByIDs(ctx, req.IDs)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	reader, ok := h.adminService.(service.CursorKeyStatusReader)
	if !ok {
		response.Error(c, 503, "Cursor key status unavailable")
		return
	}
	statuses, err := reader.CursorKeyStatuses(ctx, accounts)
	if err != nil {
		response.Error(c, 503, "Cursor key status unavailable")
		return
	}
	response.Success(c, statuses)
}
