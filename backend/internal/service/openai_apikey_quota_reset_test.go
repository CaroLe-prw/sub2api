package service

import (
	"context"
	"fmt"
	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
	"testing"
	"time"
)

type quotaResetRepo struct {
	AccountRepository
	id    int64
	reset time.Time
}

func (r *quotaResetRepo) SetRateLimited(_ context.Context, id int64, reset time.Time) error {
	r.id = id
	r.reset = reset
	return nil
}
func TestOpenAIAPIKeyQuotaReset(t *testing.T) {
	cfg := &config.Config{}
	cfg.Gateway.OpenAIScheduler.PreserveAccountOn429 = true
	repo := &quotaResetRepo{}
	s := &OpenAIGatewayService{cfg: cfg, accountRepo: repo}
	a := &Account{ID: 42, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
	reset := time.Now().Unix() + 10513
	body := []byte(fmt.Sprintf(`{"error":{"type":"usage_limit_reached","code":"usage_limit_reached","resets_at":%d,"resets_in_seconds":15}}`, reset))
	require.True(t, s.handleOpenAIAccountUpstreamError(context.Background(), a, 429, nil, body))
	require.Equal(t, a.ID, repo.id)
	require.Equal(t, reset, repo.reset.Unix())
	require.True(t, s.isOpenAIAccountRuntimeBlocked(a))
	err := s.newOpenAIAccountFailoverError(a, "model", 429, nil, body, "", true, true, true)
	require.True(t, err.ShouldRetryNextAccount())
	require.False(t, err.RetryableOnSameAccount)
	require.False(t, err.RetryableOnSameAccountIfNoOtherAccount)
	require.Equal(t, 429, err.ClientStatusCode)
	relative, ok := openAIAPIKeyQuotaReset(a, 429, []byte(`{"error":{"code":"usage_limit_reached","resets_in_seconds":"60"}}`))
	require.True(t, ok)
	require.WithinDuration(t, time.Now().Add(time.Minute), relative, 2*time.Second)
	for _, bad := range []string{`{"error":{"type":"usage_limit_reached","resets_at":1}}`, `{"error":{"type":"usage_limit_reached","resets_in_seconds":-1}}`, `{"error":{"type":"rate_limit_exceeded","resets_in_seconds":20}}`} {
		_, ok = openAIAPIKeyQuotaReset(a, 429, []byte(bad))
		require.False(t, ok)
	}
	a.Type = AccountTypeOAuth
	require.False(t, s.handleOpenAIAccountUpstreamError(context.Background(), a, 429, nil, body))
	require.False(t, s.newOpenAIAccountFailoverError(a, "model", 429, nil, body, "", false, false).ShouldRetryNextAccount())
}
