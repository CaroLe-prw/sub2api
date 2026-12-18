package service

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIsOpenAISubscriptionQuotaErrorRecognizesSIWCUsageLimit(t *testing.T) {
	for _, body := range []string{
		`{"error":{"code":"usage_limit_reached","message":"The ChatGPT user has reached their Subscription Sharing usage limit."}}`,
		`{"error":{"type":"usage_limit_reached","message":"limit reached"}}`,
		`{"type":"error","code":"usage_limit_reached"}`,
		`{"response":{"error":{"code":"subscription_sharing_usage_limit_exceeded"}}}`,
	} {
		require.True(t, IsOpenAISubscriptionQuotaError([]byte(body)), body)
	}
	require.False(t, IsOpenAISubscriptionQuotaError([]byte(`{"error":{"message":"usage_limit_reached"}}`)))
}

func TestSIWCUsageLimitStopsSameAccountRetriesAndSwitchesAccount(t *testing.T) {
	account := &Account{
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Extra:    map[string]any{OpenAISIWCEnabledKey: true},
	}
	body := []byte(`{"error":{"code":"usage_limit_reached","message":"The ChatGPT user has reached their Subscription Sharing usage limit."}}`)
	err := (&OpenAIGatewayService{}).newOpenAIAccountFailoverError(
		account, "gpt-6.1-sol", http.StatusTooManyRequests, nil, body, "limit reached", false, true, true,
	)

	require.Equal(t, http.StatusTooManyRequests, err.StatusCode)
	require.Equal(t, NextAccountRetry, err.NextAccountAction)
	require.True(t, err.ShouldRetryNextAccount())
	require.False(t, err.RetryableOnSameAccount)
	require.False(t, err.RetryableOnSameAccountIfNoOtherAccount)
	require.Equal(t, http.StatusTooManyRequests, err.ClientStatusCode)
}
