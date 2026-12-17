package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

type siwcIneligibleAccountRepo struct {
	AccountRepository
	calls   int
	id      int64
	resetAt time.Time
}

func (r *siwcIneligibleAccountRepo) SetRateLimited(_ context.Context, id int64, resetAt time.Time) error {
	r.calls++
	r.id = id
	r.resetAt = resetAt
	return nil
}

func TestSIWCEligibilityRejectionRateLimitsAccountUntilManualClear(t *testing.T) {
	gin.SetMode(gin.TestMode)
	repo := &siwcIneligibleAccountRepo{}
	svc := &OpenAIGatewayService{accountRepo: repo}
	account := &Account{ID: 42, Name: "siwc", Platform: PlatformOpenAI, Type: AccountTypeOAuth, Extra: map[string]any{OpenAISIWCEnabledKey: true}}
	body := []byte(`{"error":{"code":"subscription_sharing_user_not_eligible","type":"invalid_request_error","message":"x"}}`)
	resp := &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{}}

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

	if err := svc.handleErrorResponsePassthrough(context.Background(), resp, c, account, []byte(`{"model":"gpt-5"}`), body); err == nil {
		t.Fatal("expected error")
	}
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d", w.Code)
	}
	if repo.calls != 1 || repo.id != 42 {
		t.Fatalf("SetRateLimited calls=%d id=%d", repo.calls, repo.id)
	}
	if repo.resetAt.Before(time.Now().Add(50 * 365 * 24 * time.Hour)) {
		t.Fatalf("resetAt too soon: %v", repo.resetAt)
	}
	if !svc.isOpenAIAccountRuntimeBlocked(account) {
		t.Fatal("expected runtime block")
	}
}

func TestSIWCOtherErrorDoesNotRateLimitAsIneligible(t *testing.T) {
	account := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Extra: map[string]any{OpenAISIWCEnabledKey: true}}
	if isSIWCEligibilityRejection(account, http.StatusForbidden, []byte(`{"error":{"code":"other"}}`)) {
		t.Fatal("unexpected match")
	}
}
