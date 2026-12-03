//go:build unit

package handler

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// Exercise forwarding across repeated client requests. Each 429 gets three retries
// on the bound account, including when healthy alternatives exist.
func TestOpenAIOAuth429PreservesAccountAcrossRequests(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name              string
		endpoint          string
		maxSwitches       int
		healthyID         int64
		retryAfter        string
		recoverOnRetry    bool
		streamError       bool
		hardBudgetSeconds int
	}{
		{"responses keeps first account", "responses", 5, 9404, "1", false, false, 0},
		{"responses recovers on same account", "responses", 5, 9404, "1", true, false, 0},
		{"messages recovers on same account", "messages", 5, 9404, "1", true, false, 0},
		{"chat completions recovers on same account", "chat/completions", 5, 9404, "1", true, false, 0},
		{"messages keeps first account", "messages", 5, 9404, "1", false, false, 0},
		{"chat completions keeps first account", "chat/completions", 5, 9404, "1", false, false, 0},
		{"responses stream error keeps first account", "responses", 5, 9404, "", false, true, 0},
		{"messages stream error keeps first account", "messages", 5, 9404, "", false, true, 0},
		{"chat completions stream error keeps first account", "chat/completions", 5, 9404, "", false, true, 0},
		{"rate limit without retry header keeps first account", "responses", 5, 9404, "", false, false, 0},
		{"hard time budget stops before another attempt", "responses", 5, 9404, "1", false, false, 1},
		{"single switch budget keeps first account", "responses", 1, 9404, "1", false, false, 0},
		{"all candidates limited returns an error", "responses", 5, 0, "1", false, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			accounts := make([]service.Account, 0, 4)
			for i := 0; i < 4; i++ {
				accounts = append(accounts, service.Account{
					ID: int64(9401 + i), Name: fmt.Sprintf("oauth-%d", i), Platform: service.PlatformOpenAI,
					Type: service.AccountTypeOAuth, Status: service.StatusActive, Schedulable: true,
					Priority: 1, CreatedAt: time.Date(2026, 1, i+1, 0, 0, 0, 0, time.UTC),
					Credentials: map[string]any{"access_token": "test-oauth-token"},
				})
			}
			cfg := &config.Config{RunMode: config.RunModeSimple}
			cfg.Gateway.OpenAIScheduler.PreserveAccountOn429 = true
			cfg.Default.RateMultiplier = 1
			cfg.Gateway.MaxAccountSwitches = tc.maxSwitches
			cfg.Gateway.OpenAIFailover.HardBudgetSeconds = tc.hardBudgetSeconds
			repo := &openAIWSFailoverHandlerAccountRepoStub{accounts: accounts}
			upstream := &openAIOAuthCapacityFailoverUpstream{healthyID: tc.healthyID, retryAfter: tc.retryAfter, recoverOnRetry: tc.recoverOnRetry, streamError: tc.streamError}
			cache := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
			t.Cleanup(cache.Stop)
			stickyCache := &openAIStickyCredentialFailoverCache{accountID: 9401}
			gateway := service.NewOpenAIGatewayService(
				repo, nil, nil, nil, nil, nil, stickyCache, cfg, nil, nil,
				service.NewBillingService(cfg, nil), nil, cache, upstream,
				&service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil,
			)
			h := NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(nil), cache,
				service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg), nil, nil, nil, nil, cfg)
			groupID := int64(9400)
			for attempt := 0; attempt < 3; attempt++ {
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/"+tc.endpoint,
					strings.NewReader(fmt.Sprintf(`{"model":"gpt-5.4","input":"hello","messages":[{"role":"user","content":"hello"}],"max_tokens":32,"stream":%t}`, attempt%2 == 0)))
				c.Request.Header.Set("Content-Type", "application/json")
				c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{
					ID: 9405, GroupID: &groupID, User: &service.User{ID: 9406, Status: service.StatusActive},
					Group: &service.Group{ID: groupID, Platform: service.PlatformOpenAI, Status: service.StatusActive, AllowMessagesDispatch: true},
				})
				c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 9406})
				switch tc.endpoint {
				case "responses":
					h.Responses(c)
				case "messages":
					h.Messages(c)
				case "chat/completions":
					h.ChatCompletions(c)
				}
				if tc.recoverOnRetry {
					require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				} else {
					require.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())
					require.Contains(t, rec.Body.String(), "rate_limit_error")
				}
				require.Equal(t, int64(9401), stickyCache.currentAccountID())
				if !tc.recoverOnRetry {
					require.Equal(t, tc.retryAfter, rec.Header().Get("Retry-After"))
				}
			}
			wantCalls := 12
			if tc.hardBudgetSeconds > 0 {
				wantCalls = 3
			}
			require.Len(t, upstream.accountIDs, wantCalls)
			for _, accountID := range upstream.accountIDs {
				require.Equal(t, int64(9401), accountID)
			}
		})
	}
}

type openAIOAuthCapacityFailoverUpstream struct {
	service.HTTPUpstream
	healthyID      int64
	retryAfter     string
	recoverOnRetry bool
	streamError    bool
	accountIDs     []int64
}

func (u *openAIOAuthCapacityFailoverUpstream) Do(req *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	if req.Body != nil {
		_, _ = io.Copy(io.Discard, req.Body)
	}
	u.accountIDs = append(u.accountIDs, accountID)
	if accountID == u.healthyID || (u.recoverOnRetry && len(u.accountIDs)%4 == 0) {
		return preContentSSEResponse(io.NopCloser(strings.NewReader(preContentHandlerSuccess))), nil
	}
	if u.streamError {
		return preContentSSEResponse(io.NopCloser(strings.NewReader("data: {\"type\":\"response.failed\",\"response\":{\"status\":\"failed\",\"error\":{\"code\":\"rate_limit_exceeded\",\"message\":\"Rate limit exceeded\"}}}\n\n"))), nil
	}
	headers := http.Header{"Content-Type": []string{"application/json"}}
	// The gateway waits before its retry and forwards Retry-After on exhaustion.
	if u.retryAfter != "" {
		headers.Set("Retry-After", u.retryAfter)
	}
	return &http.Response{
		StatusCode: http.StatusTooManyRequests,
		Header:     headers,
		Body:       io.NopCloser(strings.NewReader(`{"detail":"Rate limit exceeded","error":{"code":"route_rate_limit_exceeded","message":"Rate limit exceeded"}}`)),
	}, nil
}
