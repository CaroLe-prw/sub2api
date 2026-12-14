package admin

import (
	"strconv"

	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

type OpenAISIWCHandler struct {
	service *service.OpenAISIWCService
}

func NewOpenAISIWCHandler(svc *service.OpenAISIWCService) *OpenAISIWCHandler {
	return &OpenAISIWCHandler{service: svc}
}

func parseSIWCAccountID(c *gin.Context) (int64, bool) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		response.BadRequest(c, "Invalid account ID")
		return 0, false
	}
	return id, true
}

func (h *OpenAISIWCHandler) Status(c *gin.Context) {
	id, ok := parseSIWCAccountID(c)
	if !ok {
		return
	}
	status, err := h.service.SIWCStatus(c.Request.Context(), id)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, status)
}

func (h *OpenAISIWCHandler) Authorize(c *gin.Context) {
	id, ok := parseSIWCAccountID(c)
	if !ok {
		return
	}
	auth, err := h.service.BeginSIWCAuthorization(c.Request.Context(), id)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, auth)
}

func (h *OpenAISIWCHandler) Callback(c *gin.Context) {
	id, ok := parseSIWCAccountID(c)
	if !ok {
		return
	}
	var input struct {
		SessionID   string `json:"session_id" binding:"required"`
		CallbackURL string `json:"callback_url" binding:"required"`
	}
	if c.ShouldBindJSON(&input) != nil {
		response.BadRequest(c, "Session and callback URL are required")
		return
	}
	if err := h.service.CompleteSIWCAuthorization(c.Request.Context(), id, input.SessionID, input.CallbackURL); err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, gin.H{"bound": true})
}
