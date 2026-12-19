package service

import (
	"context"
	"log/slog"
	"time"
)

const (
	siwcBackgroundRefreshInterval       = 5 * time.Minute
	siwcBackgroundRefreshWindow         = 15 * time.Minute
	siwcBackgroundRefreshAttemptTimeout = 60 * time.Second
)

type SIWCBackgroundRefreshStats struct {
	Checked   int
	Refreshed int
	Skipped   int
	Failed    int
}

type siwcGrantRefresher interface {
	RefreshDueSIWCGrants(ctx context.Context, window time.Duration) (SIWCBackgroundRefreshStats, error)
}

func (s *OpenAISIWCService) RefreshDueSIWCGrants(ctx context.Context, cache OpenAITokenCache, window time.Duration) (SIWCBackgroundRefreshStats, error) {
	var stats SIWCBackgroundRefreshStats
	if err := s.ready(); err != nil {
		return stats, err
	}
	ids, err := s.repo.ListSIWCAccountIDs(ctx)
	if err != nil {
		return stats, err
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			return stats, ctx.Err()
		}
		stats.Checked++
		account, err := s.accountFor(ctx, id)
		if err != nil || !account.IsSIWCEnabled() || siwcRefreshAccountPaused(account) {
			stats.Skipped++
			continue
		}
		_, grant, err := s.readSIWCGrant(ctx, id)
		if err != nil || grant == nil || validateSIWCGrant(account, grant) != nil {
			stats.Skipped++
			continue
		}
		if grant.ExpiresAt > time.Now().Add(window).Unix() {
			stats.Skipped++
			continue
		}
		attemptCtx, cancel := context.WithTimeout(ctx, siwcBackgroundRefreshAttemptTimeout)
		_, err = s.siwcAccessToken(attemptCtx, account, cache, window)
		cancel()
		if err != nil {
			stats.Failed++
			slog.Warn("siwc_background_refresh.failed", "account_id", id, "error", err)
			continue
		}
		stats.Refreshed++
	}
	return stats, nil
}

func (s *OpenAIGatewayService) RefreshDueSIWCGrants(ctx context.Context, window time.Duration) (SIWCBackgroundRefreshStats, error) {
	if s == nil || s.siwcService == nil {
		return SIWCBackgroundRefreshStats{}, nil
	}
	var cache OpenAITokenCache
	if s.openAITokenProvider != nil {
		cache = s.openAITokenProvider.tokenCache
	}
	return s.siwcService.RefreshDueSIWCGrants(ctx, cache, window)
}

func (s *TokenRefreshService) siwcRefreshLoop(refresher siwcGrantRefresher) {
	defer s.wg.Done()
	ctx := s.runCtx
	if ctx == nil {
		ctx = context.Background()
	}
	ticker := time.NewTicker(siwcBackgroundRefreshInterval)
	defer ticker.Stop()
	for {
		s.runSIWCRefreshCycle(ctx, refresher)
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		case <-s.stopCh:
			return
		}
	}
}

func (s *TokenRefreshService) runSIWCRefreshCycle(ctx context.Context, refresher siwcGrantRefresher) {
	stats, err := refresher.RefreshDueSIWCGrants(ctx, siwcBackgroundRefreshWindow)
	if err != nil {
		slog.Debug("siwc_background_refresh.cycle_skipped", "error", err)
		return
	}
	if stats.Refreshed > 0 || stats.Failed > 0 {
		slog.Info("siwc_background_refresh.cycle",
			"checked", stats.Checked, "refreshed", stats.Refreshed, "skipped", stats.Skipped, "failed", stats.Failed)
	}
}
