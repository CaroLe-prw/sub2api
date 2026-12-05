package service

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func healthRecoverySchedulerFixture(t *testing.T) (*defaultOpenAIAccountScheduler, OpenAIAccountScheduleRequest, []Account) {
	t.Helper()
	accounts := []Account{
		{ID: 2699, Name: "recovered", Platform: PlatformOpenAI, Type: AccountTypeOAuth,
			Status: StatusActive, Schedulable: true, Concurrency: 80, Priority: 1},
		{ID: 2701, Name: "healthy", Platform: PlatformOpenAI, Type: AccountTypeOAuth,
			Status: StatusActive, Schedulable: true, Concurrency: 80, Priority: 100},
	}
	cfg := &config.Config{}
	cfg.Gateway.OpenAIWS.LBTopK = 1
	cfg.Gateway.OpenAIWS.SchedulerScoreWeights.Priority = 10
	svc := &OpenAIGatewayService{
		cfg: cfg, accountRepo: schedulerTestOpenAIAccountRepo{accounts: accounts},
		concurrencyService: NewConcurrencyService(schedulerTestConcurrencyCache{}),
	}
	scheduler, ok := newDefaultOpenAIAccountScheduler(svc, nil).(*defaultOpenAIAccountScheduler)
	require.True(t, ok)
	req := OpenAIAccountScheduleRequest{RequestedModel: "gpt-6.1-terra", RequiredTransport: OpenAIUpstreamTransportAny}
	return scheduler, req, accounts
}

func TestOpenAIHealthRecoveryRetriesQuarantinedAccount(t *testing.T) {
	for _, source := range []string{"traffic", "probe", "history"} {
		t.Run(source, func(t *testing.T) {
			scheduler, req, _ := healthRecoverySchedulerFixture(t)
			switch source {
			case "traffic":
				scheduler.ReportResult(2699, req.RequestedModel, false, nil)
				scheduler.ReportResult(2699, req.RequestedModel, false, nil)
			case "probe":
				scheduler.stats.reportProbe(2699, req.RequestedModel, false, nil)
				scheduler.stats.reportProbe(2699, req.RequestedModel, false, nil)
			case "history":
				scheduler.stats.replaceHistory([]OpenAISchedulerHealthSnapshot{{
					AccountID: 2699, Model: req.RequestedModel, FailureCount: 3,
				}})
			}
			selectAccount := func(wantID int64) OpenAIAccountScheduleDecision {
				t.Helper()
				selection, decision, err := scheduler.Select(context.Background(), req)
				require.NoError(t, err)
				require.NotNil(t, selection)
				t.Cleanup(selection.ReleaseFunc)
				require.Equal(t, wantID, selection.Account.ID)
				return decision
			}
			selectAccount(2701)
			stat := scheduler.stats.modelStat(2699, req.RequestedModel)
			stat.healthRecoveryAt.Store(time.Now().Add(-time.Second).UnixNano())
			decision := selectAccount(2699)
			var recoveryReason string
			for _, candidate := range decision.Candidates {
				if candidate.AccountID == 2699 {
					recoveryReason = candidate.Reason
				}
			}
			require.Equal(t, "health_recovery_probe", recoveryReason)
			selectAccount(2701)
			fast := 1000
			scheduler.ReportResult(2699, req.RequestedModel, true, &fast)
			require.Zero(t, stat.consecutiveErrors.Load())
			if source == "traffic" {
				require.Empty(t, scheduler.stats.healthGateReasonForRequest(2699, req.RequestedModel))
				selectAccount(2699)
			}
		})
	}
}

func TestOpenAIHealthRecoveryClaimsOneTrialAcrossConcurrentSelections(t *testing.T) {
	scheduler, req, accounts := healthRecoverySchedulerFixture(t)
	scheduler.ReportResult(2699, req.RequestedModel, false, nil)
	scheduler.ReportResult(2699, req.RequestedModel, false, nil)
	stat := scheduler.stats.modelStat(2699, req.RequestedModel)
	stat.healthRecoveryAt.Store(time.Now().Add(-time.Second).UnixNano())
	plan := scheduler.buildOpenAIAccountLoadPlan(context.Background(), req, []*Account{&accounts[0], &accounts[1]}, nil)
	var wg sync.WaitGroup
	selectedIDs := make(chan int64, 20)
	for i := 0; i < cap(selectedIDs); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			selection, _, err := scheduler.tryAcquireOpenAISelectionOrder(context.Background(), req, plan.selectionOrder)
			if err == nil && selection != nil {
				selectedIDs <- selection.Account.ID
				selection.ReleaseFunc()
			}
		}()
	}
	wg.Wait()
	close(selectedIDs)
	counts := make(map[int64]int)
	for id := range selectedIDs {
		counts[id]++
	}
	require.Equal(t, 1, counts[2699])
	require.Equal(t, 19, counts[2701])
}

func TestOpenAIHealthRecoveryRechecksAvailabilityBeforeTrial(t *testing.T) {
	for _, state := range []string{"disabled", "full"} {
		t.Run(state, func(t *testing.T) {
			scheduler, req, accounts := healthRecoverySchedulerFixture(t)
			scheduler.ReportResult(2699, req.RequestedModel, false, nil)
			scheduler.ReportResult(2699, req.RequestedModel, false, nil)
			stat := scheduler.stats.modelStat(2699, req.RequestedModel)
			due := time.Now().Add(-time.Second).UnixNano()
			stat.healthRecoveryAt.Store(due)
			plan := scheduler.buildOpenAIAccountLoadPlan(context.Background(), req, []*Account{&accounts[0], &accounts[1]}, nil)
			if state == "disabled" {
				accounts[0].Schedulable = false
				scheduler.service.accountRepo = schedulerTestOpenAIAccountRepo{accounts: accounts}
			} else {
				scheduler.service.concurrencyService = NewConcurrencyService(schedulerTestConcurrencyCache{
					acquireResults: map[int64]bool{2699: false},
				})
			}
			selection, _, err := scheduler.tryAcquireOpenAISelectionOrder(context.Background(), req, plan.selectionOrder)
			require.NoError(t, err)
			require.NotNil(t, selection)
			t.Cleanup(selection.ReleaseFunc)
			require.EqualValues(t, 2701, selection.Account.ID)
			require.Equal(t, due, stat.healthRecoveryAt.Load())
		})
	}
}

func TestOpenAIHealthRecoveryRespectsHealthySessionBinding(t *testing.T) {
	scheduler, req, _ := healthRecoverySchedulerFixture(t)
	scheduler.ReportResult(2699, req.RequestedModel, false, nil)
	scheduler.ReportResult(2699, req.RequestedModel, false, nil)
	stat := scheduler.stats.modelStat(2699, req.RequestedModel)
	due := time.Now().Add(-time.Second).UnixNano()
	stat.healthRecoveryAt.Store(due)
	scheduler.service.cache = &schedulerTestGatewayCache{
		sessionBindings: map[string]int64{"openai:healthy-session": 2701},
	}
	req.SessionHash = "healthy-session"
	selection, decision, err := scheduler.Select(context.Background(), req)
	require.NoError(t, err)
	require.NotNil(t, selection)
	t.Cleanup(selection.ReleaseFunc)
	require.EqualValues(t, 2701, selection.Account.ID)
	require.True(t, decision.StickySessionHit)
	require.Equal(t, due, stat.healthRecoveryAt.Load())
}

func TestOpenAIHealthRecoveryFailureStartsAnotherHoldoff(t *testing.T) {
	scheduler, req, _ := healthRecoverySchedulerFixture(t)
	scheduler.ReportResult(2699, req.RequestedModel, false, nil)
	scheduler.ReportResult(2699, req.RequestedModel, false, nil)
	stat := scheduler.stats.modelStat(2699, req.RequestedModel)
	stat.healthRecoveryAt.Store(time.Now().Add(-time.Second).UnixNano())
	selection, _, err := scheduler.Select(context.Background(), req)
	require.NoError(t, err)
	require.NotNil(t, selection)
	require.EqualValues(t, 2699, selection.Account.ID)
	selection.ReleaseFunc()
	beforeFailure := time.Now()
	scheduler.ReportResult(2699, req.RequestedModel, false, nil)
	require.GreaterOrEqual(t, stat.healthRecoveryAt.Load(), beforeFailure.Add(time.Minute).UnixNano())
	selection, _, err = scheduler.Select(context.Background(), req)
	require.NoError(t, err)
	require.NotNil(t, selection)
	t.Cleanup(selection.ReleaseFunc)
	require.EqualValues(t, 2701, selection.Account.ID)
}
