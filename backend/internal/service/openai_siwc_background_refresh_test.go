package service

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/stretchr/testify/require"
)

func newSIWCBackgroundRefreshService(t *testing.T, expiresIn time.Duration, mutate func(*Account)) (*OpenAISIWCService, *siwcReauthRepo) {
	t.Helper()
	account := &Account{
		ID: 7, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
		Status: StatusActive, Schedulable: true,
		Credentials: map[string]any{"email": "user@example.com", "chatgpt_account_id": "ws-1"},
		Extra:       map[string]any{OpenAISIWCEnabledKey: true},
	}
	if mutate != nil {
		mutate(account)
	}
	repo := &siwcReauthRepo{host: "urn:uuid:host"}
	repo.ciphertext = encryptedSIWCGrant(t, siwcGrant{
		AccessToken: "old-at", RefreshToken: "old-rt", ClientID: "issued-client",
		Subject: "sub", Email: "user@example.com", Workspace: "ws-1",
		Scope: openai.SIWCScopes, ExpiresAt: time.Now().Add(expiresIn).Unix(),
	})
	cfg := &config.Config{}
	cfg.Totp.EncryptionKeyConfigured = true
	client := &siwcReauthTokenClient{subject: "sub", email: "user@example.com"}
	return NewOpenAISIWCService(repo, &siwcReauthAccountRepo{account: account}, nil, client, siwcReauthEncryptor{}, cfg), repo
}

func TestSIWCBackgroundRefreshRenewsExpiringGrant(t *testing.T) {
	svc, repo := newSIWCBackgroundRefreshService(t, 5*time.Minute, nil)
	stats, err := svc.RefreshDueSIWCGrants(context.Background(), nil, siwcBackgroundRefreshWindow)
	require.NoError(t, err)
	require.Equal(t, SIWCBackgroundRefreshStats{Checked: 1, Refreshed: 1}, stats)
	grant, ok := svc.decodeSIWCGrant(repo.savedResult)
	require.True(t, ok)
	require.Equal(t, "at", grant.AccessToken)
	require.Equal(t, "rt", grant.RefreshToken)
	require.Greater(t, grant.ExpiresAt, time.Now().Add(30*time.Minute).Unix())
}

func TestSIWCBackgroundRefreshSkipsFreshGrant(t *testing.T) {
	svc, repo := newSIWCBackgroundRefreshService(t, 2*time.Hour, nil)
	stats, err := svc.RefreshDueSIWCGrants(context.Background(), nil, siwcBackgroundRefreshWindow)
	require.NoError(t, err)
	require.Equal(t, SIWCBackgroundRefreshStats{Checked: 1, Skipped: 1}, stats)
	require.Empty(t, repo.savedResult)
}

func TestSIWCBackgroundRefreshSkipsPausedAccount(t *testing.T) {
	for name, mutate := range map[string]func(*Account){
		"unschedulable": func(a *Account) { a.Schedulable = false },
		"error status":  func(a *Account) { a.Status = StatusError },
		"siwc disabled": func(a *Account) { a.Extra = map[string]any{} },
	} {
		t.Run(name, func(t *testing.T) {
			svc, repo := newSIWCBackgroundRefreshService(t, time.Minute, mutate)
			stats, err := svc.RefreshDueSIWCGrants(context.Background(), nil, siwcBackgroundRefreshWindow)
			require.NoError(t, err)
			require.Equal(t, SIWCBackgroundRefreshStats{Checked: 1, Skipped: 1}, stats)
			require.Empty(t, repo.savedResult)
		})
	}
}

func TestSIWCAccessTokenKeepsRequestSkew(t *testing.T) {
	svc, repo := newSIWCBackgroundRefreshService(t, 10*time.Minute, nil)
	account, err := svc.accountFor(context.Background(), 7)
	require.NoError(t, err)
	token, err := svc.SIWCAccessToken(context.Background(), account, nil)
	require.NoError(t, err)
	require.Equal(t, "old-at", token)
	require.Empty(t, repo.savedResult)
}

type countingSIWCRefresher struct {
	calls atomic.Int32
}

func (r *countingSIWCRefresher) RefreshDueSIWCGrants(context.Context, time.Duration) (SIWCBackgroundRefreshStats, error) {
	r.calls.Add(1)
	return SIWCBackgroundRefreshStats{}, nil
}

func TestTokenRefreshServiceRunsSIWCLoopAndStops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc := &TokenRefreshService{stopCh: make(chan struct{}), runCtx: ctx, runCancel: cancel}
	refresher := &countingSIWCRefresher{}
	svc.wg.Add(1)
	go svc.siwcRefreshLoop(refresher)
	require.Eventually(t, func() bool { return refresher.calls.Load() >= 1 }, time.Second, 10*time.Millisecond)
	done := make(chan struct{})
	go func() {
		svc.Stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("SIWC refresh loop did not stop")
	}
}

var _ siwcGrantRefresher = (*OpenAIGatewayService)(nil)
