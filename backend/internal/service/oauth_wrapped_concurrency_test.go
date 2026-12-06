//go:build unit

package service

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func TestOAuthWrappedConcurrencyFailureDoesNotPauseCredentials(t *testing.T) {
	message := `authentication failed (status=503): {"error":"Too many concurrent requests"}`
	for _, shape := range []string{"http", "error", "response.failed"} {
		t.Run(shape, func(t *testing.T) {
			repo := &rateLimitAccountRepoStub{}
			invalidator := &tokenCacheInvalidatorRecorder{}
			limiter := NewRateLimitService(repo, nil, &config.Config{}, nil, nil)
			limiter.SetTokenCacheInvalidator(invalidator)
			account := &Account{ID: 412, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
				Status: StatusActive, Schedulable: true,
				Credentials: map[string]any{"refresh_token": "refresh"}}
			errorValue := map[string]any{"type": "authentication_error", "message": message}
			payload := map[string]any{"error": errorValue}
			if shape == "response.failed" {
				payload = map[string]any{"type": shape, "response": map[string]any{"error": errorValue}}
			} else if shape == "error" {
				payload["type"] = shape
			}
			body, err := json.Marshal(payload)
			require.NoError(t, err)
			if shape == "http" {
				require.False(t, limiter.HandleUpstreamError(context.Background(), account, http.StatusUnauthorized, nil, body))
			} else {
				svc := &OpenAIGatewayService{rateLimitService: limiter}
				svc.handleOpenAIWSFailureAccountSideEffects(context.Background(), account, "gpt-5.5", nil, body)
				require.Equal(t, http.StatusServiceUnavailable, openAIStreamFailedEventSemanticStatus(body, message))
				require.True(t, isOpenAIStreamRetryableUpstreamFailure(body, message))
				require.True(t, openAIStreamFailedEventShouldFailover(body, message))
				require.True(t, openAIStreamErrorEventShouldFailover(body, message))
			}
			require.Zero(t, repo.tempCalls)
			require.Zero(t, repo.setErrorCalls)
			require.Zero(t, repo.rateLimitedCalls)
			require.Empty(t, invalidator.accounts)
			require.True(t, account.IsSchedulable())
		})
	}
}

func TestOpenAIWrappedConcurrencyErrorRequiresSpecificCause(t *testing.T) {
	for _, message := range []string{
		`authentication failed (status=503): {"error":"service unavailable"}`,
		`authentication failed (status=401): {"error":"Too many concurrent requests"}`,
		`invalid credentials; Too many concurrent requests`,
		`authentication failed (status=503): invalid JSON Too many concurrent requests`,
	} {
		require.False(t, isOpenAIWrappedConcurrencyError(nil, message), message)
	}
	message := `authentication failed (status=503): {"error":"Too many concurrent requests"}`
	for _, path := range []string{"error", "response.error"} {
		errorValue := map[string]any{"code": "token_revoked", "type": "authentication_error", "message": message}
		payload := map[string]any{"error": errorValue}
		if path == "response.error" {
			payload = map[string]any{"response": map[string]any{"error": errorValue}}
		}
		body, err := json.Marshal(payload)
		require.NoError(t, err)
		require.False(t, isOpenAIWrappedConcurrencyError(body, message))
		require.Equal(t, http.StatusUnauthorized, openAIStreamFailedEventSemanticStatus(body, message))
	}
}
