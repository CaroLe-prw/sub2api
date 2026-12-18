package service

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// IsOpenAISubscriptionQuotaError reads protocol error codes only. A quoted
// message or input item is never evidence that an account exhausted quota.
func IsOpenAISubscriptionQuotaError(payload []byte) bool {
	if !gjson.ValidBytes(payload) {
		return false
	}
	const (
		legacyCode = "subscription_sharing_usage_limit_exceeded"
		usageCode  = "usage_limit_reached"
	)
	for _, path := range []string{"error.code", "error.type", "response.error.code", "response.error.type"} {
		switch strings.ToLower(strings.TrimSpace(gjson.GetBytes(payload, path).String())) {
		case legacyCode, usageCode:
			return true
		}
	}
	topLevelCode := strings.ToLower(strings.TrimSpace(gjson.GetBytes(payload, "code").String()))
	return strings.EqualFold(strings.TrimSpace(gjson.GetBytes(payload, "type").String()), "error") &&
		(topLevelCode == legacyCode || topLevelCode == usageCode)
}

const siwcNotEligibleCode = "subscription_sharing_user_not_eligible"
const siwcNotEligibleMessage = "ChatGPT plan usage is unavailable for the selected user, workspace, or policy. Review SIWC eligibility before trying again."

// Only inspect known error objects, never arbitrary nested strings or echoed
// request data. A 502 wrapper must retain structured evidence of the rejection.
func isSIWCEligibilityRejection(account *Account, status int, body []byte) bool {
	if !account.IsSIWCEnabled() || (status != http.StatusForbidden && status != http.StatusBadGateway) {
		return false
	}
	var payload struct {
		Error struct {
			Code          string `json:"code"`
			Type          string `json:"type"`
			Message       string `json:"message"`
			UpstreamError struct {
				Code string `json:"code"`
				Type string `json:"type"`
			} `json:"upstream_error"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return false
	}
	e := payload.Error
	if e.Code == siwcNotEligibleCode || e.Type == siwcNotEligibleCode || e.UpstreamError.Code == siwcNotEligibleCode || e.UpstreamError.Type == siwcNotEligibleCode {
		return true
	}
	// Legacy text is accepted only as a complete, unambiguous diagnostic in the
	// error message of a direct 403; it is never treated as evidence of risk flags.
	return status == http.StatusForbidden && strings.EqualFold(strings.TrimSpace(e.Message), "User is not eligible for subscription sharing.")
}

func writeSIWCEligibilityRejection(c *gin.Context, account *Account, resp *http.Response) error {
	MarkResponseCommitted(c)
	setOpsUpstreamError(c, resp.StatusCode, siwcNotEligibleCode, "")
	// Clear a previous attempt's optional detail, even when body logging is on.
	c.Set(OpsUpstreamErrorDetailKey, "")
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		ProxyID: opsUpstreamProxyID(account), ProxyName: opsUpstreamProxyName(account),
		Platform: account.Platform, AccountID: account.ID, AccountName: account.Name,
		UpstreamStatusCode: resp.StatusCode, UpstreamRequestID: resp.Header.Get("x-request-id"),
		Passthrough: true, Kind: "siwc_eligibility", Message: siwcNotEligibleCode,
	})
	body, _ := json.Marshal(gin.H{"error": gin.H{"type": "upstream_error", "code": siwcNotEligibleCode, "message": siwcNotEligibleMessage}})
	if !writeOpenAICompactSSEBridge(c, http.StatusBadGateway, body) {
		writeOpenAIPassthroughErrorHeaders(c.Writer.Header(), nil)
		c.Data(http.StatusBadGateway, "application/json; charset=utf-8", body)
	}
	return errors.New("SIWC eligibility rejected: " + siwcNotEligibleCode)
}

const siwcIneligibleRateLimitDuration = 100 * 365 * 24 * time.Hour

func (s *OpenAIGatewayService) markSIWCIneligible(ctx context.Context, account *Account) {
	if s == nil || account == nil {
		return
	}
	until := time.Now().Add(siwcIneligibleRateLimitDuration)
	s.BlockAccountScheduling(account, until, siwcNotEligibleCode)
	repo := s.accountRepo
	if repo == nil && s.rateLimitService != nil {
		repo = s.rateLimitService.accountRepo
	}
	if repo == nil {
		return
	}
	stateCtx, cancel := openAIAccountStateContext(ctx)
	defer cancel()
	if err := repo.SetRateLimited(stateCtx, account.ID, until); err != nil {
		slog.Warn("siwc_ineligible_rate_limit_failed", "account_id", account.ID, "error", err)
		return
	}
	slog.Warn("siwc_ineligible_rate_limited", "account_id", account.ID, "account_name", account.Name)
}
