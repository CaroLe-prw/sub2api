package service

import (
	"container/heap"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"golang.org/x/sync/singleflight"
)

const (
	openAIAccountScheduleLayerPreviousResponse       = "previous_response_id"
	openAIAccountScheduleLayerGuardianParent         = "guardian_parent"
	openAIAccountScheduleLayerSessionSticky          = "session_hash"
	openAIAccountScheduleLayerLoadBalance            = "load_balance"
	openAIAdvancedSchedulerSettingKey                = "openai_advanced_scheduler_enabled"
	openAIStickyEscapeConsecutiveErrors        int64 = 2
	openAIHealthGateConsecutiveErrors          int64 = 2
	openAIHealthRecoveryInterval                     = time.Minute
	openAIWeightedStickyMaxScoreGapRatio             = 0.15
)

const (
	openAIAdvancedSchedulerSettingCacheTTL  = 5 * time.Second
	openAIAdvancedSchedulerSettingDBTimeout = 2 * time.Second
	// ponytail: cap probes added when cost ordering expands configured Top-K;
	// use bulk acquisition if a measured workload needs a higher ceiling.
	openAIAccountSelectionProbeLimit = 64
)

const (
	openAIQuotaHeadroomNeutralFactor           = 0.5
	openAIQuotaHeadroomSecondaryLowRemain      = 0.10
	openAIQuotaHeadroomSnapshotStaleAfter      = 8 * time.Hour
	openAIUpstreamCostNeutralFactor            = 0.5
	defaultOpenAIOAuthSchedulingRateMultiplier = 1.0
	openAISchedulerHealthHistoryWindow         = 30 * time.Minute
	openAISchedulerHealthRefreshInterval       = 5 * time.Minute
	openAISchedulerProbeSignalTTL              = 2 * time.Hour
)

type cachedOpenAIAdvancedSchedulerSetting struct {
	lowUpstreamRatePriorityEnabled      bool
	oauthSchedulingRateMultiplier       *float64
	enabled                             bool
	stickyWeightedEnabled               bool
	subscriptionPriorityEnabled         bool
	schedulerObservabilityEnabled       bool
	schedulerObservabilityMaxTraces     int
	schedulerObservabilityRetentionDays int
	lbTopKOverride                      int
	weightOverrides                     map[string]float64
	schedulerTemplates                  OpenAISchedulerTemplates
	expiresAt                           int64
}

type openAIAdvancedSchedulerRuntimeSettings struct {
	lowUpstreamRatePriorityEnabled      bool
	oauthSchedulingRateMultiplier       *float64
	enabled                             bool
	stickyWeightedEnabled               bool
	subscriptionPriorityEnabled         bool
	schedulerObservabilityEnabled       bool
	schedulerObservabilityMaxTraces     int
	schedulerObservabilityRetentionDays int
	lbTopKOverride                      int
	weightOverrides                     map[string]float64
	schedulerTemplates                  OpenAISchedulerTemplates
}

var openAIAdvancedSchedulerSettingCache atomic.Value // *cachedOpenAIAdvancedSchedulerSetting
var openAIAdvancedSchedulerSettingSF singleflight.Group

type OpenAIAccountScheduleRequest struct {
	GroupID                 *int64
	Platform                string
	SessionHash             string
	StickyAccountID         int64
	GuardianParentAccountID int64
	StickyPreviousAccountID int64
	PinnedAccountID         int64
	StickyWeighted          bool
	SubscriptionPriority    bool
	PreserveStickyBinding   bool
	preferredAccount        bool
	// DisableStickyEscape keeps task-owner lookups on their account even when
	// generic sticky health or concurrency heuristics would prefer another.
	DisableStickyEscape     bool
	RequirePrivacySet       bool
	PreviousResponseID      string
	PreviousResponseCanMove bool
	UseUpstreamTokenCost    bool
	RequestedModel          string
	RequiredTransport       OpenAIUpstreamTransport
	RequiredCapability      OpenAIEndpointCapability
	RequiredImageCapability OpenAIImagesCapability
	// RequireCompact is only for legacy /responses/compact capability filtering
	// and compact_model_mapping; native remote compaction v2 leaves it false.
	RequireCompact bool
	ExcludedIDs    map[int64]struct{}
	observation    *openAIAccountScheduleObservation
	// Retry latency-only sticky candidates after every ordinary pool has had
	// a chance to acquire, including lower subscription/capability tiers.
	allowStickyTTFTFallback bool
	// A final retry of a user preference may bypass latency vetoes only.
	preferredLatencyFallback bool
}

type openAIGroupSchedulerPolicyContextKey struct{}

type openAIGroupSchedulingContextKey struct{}

type openAIPinnedRetryAccountContextKey struct{}

type openAIGroupSchedulingContext struct {
	groupID int64
	group   *Group
}

type openAIGroupSchedulerPolicy struct {
	profile string
	config  resolvedGroupOpenAISchedulerConfig
}

type OpenAIAccountScheduleDecision struct {
	Layer               string
	StickyPreviousHit   bool
	StickySessionHit    bool
	CandidateCount      int
	TopK                int
	LatencyMs           int64
	LoadSkew            float64
	SelectedAccountID   int64
	SelectedAccountType string
	StickyEscapeReason  string
	Candidates          []OpenAISchedulerObservabilityCandidate
}

type openAIAccountScheduleObservation struct {
	preferredLatencyFallbackID int64
	stickyEscapeReason         string
	stickyEscapeReasons        map[int64]string
	candidates                 []OpenAISchedulerObservabilityCandidate
	candidateReasons           map[int64]string
}

type OpenAIAccountSchedulerMetricsSnapshot struct {
	SelectTotal              int64
	StickyPreviousHitTotal   int64
	StickySessionHitTotal    int64
	LoadBalanceSelectTotal   int64
	AccountSwitchTotal       int64
	SchedulerLatencyMsTotal  int64
	SchedulerLatencyMsAvg    float64
	StickyHitRatio           float64
	AccountSwitchRate        float64
	LoadSkewAvg              float64
	RuntimeStatsAccountCount int
}

type OpenAIAccountScheduler interface {
	Select(ctx context.Context, req OpenAIAccountScheduleRequest) (*AccountSelectionResult, OpenAIAccountScheduleDecision, error)
	ReportResult(accountID int64, model string, success bool, firstTokenMs *int)
	ReportSwitch()
	SnapshotMetrics() OpenAIAccountSchedulerMetricsSnapshot
}

type openAIAccountSchedulerMetrics struct {
	selectTotal            atomic.Int64
	stickyPreviousHitTotal atomic.Int64
	stickySessionHitTotal  atomic.Int64
	stickyHitTotal         atomic.Int64
	loadBalanceSelectTotal atomic.Int64
	accountSwitchTotal     atomic.Int64
	latencyMsTotal         atomic.Int64
	loadSkewMilliTotal     atomic.Int64
}

type openAIAccountLoadPlan struct {
	allCandidates             []openAIAccountCandidateScore
	candidates                []openAIAccountCandidateScore
	staleSnapshotCompactRetry []openAIAccountCandidateScore
	selectionOrder            []openAIAccountCandidateScore
	candidateCount            int
	topK                      int
	loadSkew                  float64
	ttftPreferenceWeight      float64
	includeOverflowFallback   bool
}

type openAIAccountLoadSelectionAttempt struct {
	result              *AccountSelectionResult
	selectionOrder      []openAIAccountCandidateScore
	candidateCount      int
	topK                int
	loadSkew            float64
	compactBlocked      bool
	noCompactCandidates bool
	err                 error
}

func (m *openAIAccountSchedulerMetrics) recordSelect(decision OpenAIAccountScheduleDecision) {
	if m == nil {
		return
	}
	m.selectTotal.Add(1)
	m.latencyMsTotal.Add(decision.LatencyMs)
	m.loadSkewMilliTotal.Add(int64(math.Round(decision.LoadSkew * 1000)))
	if decision.StickyPreviousHit {
		m.stickyPreviousHitTotal.Add(1)
	}
	if decision.StickySessionHit {
		m.stickySessionHitTotal.Add(1)
	}
	if decision.StickyPreviousHit || decision.StickySessionHit {
		m.stickyHitTotal.Add(1)
	}
	if decision.Layer == openAIAccountScheduleLayerLoadBalance {
		m.loadBalanceSelectTotal.Add(1)
	}
}

func (m *openAIAccountSchedulerMetrics) recordSwitch() {
	if m == nil {
		return
	}
	m.accountSwitchTotal.Add(1)
}

type openAIAccountRuntimeStats struct {
	accounts          sync.Map
	models            sync.Map
	accountCount      atomic.Int64
	historyGen        atomic.Uint64
	historyRefreshMu  sync.Mutex
	historyAccountIDs map[int64]struct{}
	historyModelKeys  map[openAIAccountModelKey]struct{}
}

type openAIAccountRuntimeStat struct {
	cacheEvidence     atomic.Pointer[schedulerCacheEvidence]
	trafficTTFT       schedulerTTFTWindow
	probeTTFT         schedulerTTFTWindow
	historyTTFT       atomic.Pointer[schedulerTTFTEvidence]
	slowFirstOutput   openAISlowFirstOutputHealth
	errorRateEWMABits atomic.Uint64
	ttftEWMABits      atomic.Uint64
	consecutiveErrors atomic.Int64
	healthRecoveryAt  atomic.Int64
	liveSamples       atomic.Int64
	probeErrorBits    atomic.Uint64
	probeTTFTBits     atomic.Uint64
	probeSamples      atomic.Int64
	probeObservedAt   atomic.Int64
	historyErrorBits  atomic.Uint64
	historyTTFTBits   atomic.Uint64
	historySamples    atomic.Int64
	historyGeneration atomic.Uint64
}

func newOpenAIAccountRuntimeStats() *openAIAccountRuntimeStats {
	return &openAIAccountRuntimeStats{}
}

func (s *openAIAccountRuntimeStats) loadOrCreate(accountID int64) *openAIAccountRuntimeStat {
	if value, ok := s.accounts.Load(accountID); ok {
		stat, _ := value.(*openAIAccountRuntimeStat)
		if stat != nil {
			return stat
		}
	}

	stat := &openAIAccountRuntimeStat{}
	stat.ttftEWMABits.Store(math.Float64bits(math.NaN()))
	stat.probeTTFTBits.Store(math.Float64bits(math.NaN()))
	stat.historyTTFTBits.Store(math.Float64bits(math.NaN()))
	actual, loaded := s.accounts.LoadOrStore(accountID, stat)
	if !loaded {
		s.accountCount.Add(1)
		return stat
	}
	existing, _ := actual.(*openAIAccountRuntimeStat)
	if existing != nil {
		return existing
	}
	return stat
}

func updateEWMAAtomic(target *atomic.Uint64, sample float64, alpha float64) {
	for {
		oldBits := target.Load()
		oldValue := math.Float64frombits(oldBits)
		newValue := alpha*sample + (1-alpha)*oldValue
		if target.CompareAndSwap(oldBits, math.Float64bits(newValue)) {
			return
		}
	}
}

func (s *openAIAccountRuntimeStats) report(accountID int64, success bool, firstTokenMs *int) {
	s.reportTraffic(accountID, "", success, firstTokenMs)
}

func (s *openAIAccountRuntimeStats) reportTraffic(accountID int64, model string, success bool, firstTokenMs *int) {
	if s == nil || accountID <= 0 {
		return
	}
	s.reportTrafficStat(s.loadOrCreate(accountID), success, firstTokenMs)
	if stat := s.loadOrCreateModel(accountID, model); stat != nil {
		s.reportTrafficStat(stat, success, firstTokenMs)
		if success && firstTokenMs != nil {
			stat.slowFirstOutput.record(*firstTokenMs, time.Now())
		}
	}
}

func (s *openAIAccountRuntimeStats) reportTrafficStat(stat *openAIAccountRuntimeStat, success bool, firstTokenMs *int) {
	if stat == nil {
		return
	}
	const alpha = 0.2
	stat.liveSamples.Add(1)
	if success && firstTokenMs != nil {
		stat.trafficTTFT.record(*firstTokenMs, time.Now())
	}

	errorSample := 1.0
	if success {
		errorSample = 0.0
		stat.consecutiveErrors.Store(0)
		stat.healthRecoveryAt.Store(0)
	} else {
		stat.consecutiveErrors.Add(1)
		stat.healthRecoveryAt.Store(time.Now().Add(openAIHealthRecoveryInterval).UnixNano())
	}
	updateEWMAAtomic(&stat.errorRateEWMABits, errorSample, alpha)

	if firstTokenMs != nil && *firstTokenMs > 0 {
		ttft := float64(*firstTokenMs)
		ttftBits := math.Float64bits(ttft)
		for {
			oldBits := stat.ttftEWMABits.Load()
			oldValue := math.Float64frombits(oldBits)
			if math.IsNaN(oldValue) {
				if stat.ttftEWMABits.CompareAndSwap(oldBits, ttftBits) {
					break
				}
				continue
			}
			newValue := alpha*ttft + (1-alpha)*oldValue
			if stat.ttftEWMABits.CompareAndSwap(oldBits, math.Float64bits(newValue)) {
				break
			}
		}
	}
}

func (s *openAIAccountRuntimeStats) reportProbe(accountID int64, model string, success bool, firstTokenMs *int) {
	if s == nil || accountID <= 0 {
		return
	}
	for _, stat := range []*openAIAccountRuntimeStat{s.loadOrCreate(accountID), s.loadOrCreateModel(accountID, model)} {
		if stat == nil {
			continue
		}
		const alpha = 0.35
		stat.probeObservedAt.Store(time.Now().UnixNano())
		samples := stat.probeSamples.Add(1)
		errorSample := 1.0
		if success {
			errorSample = 0
			stat.consecutiveErrors.Store(0)
			stat.healthRecoveryAt.Store(0)
		} else {
			stat.consecutiveErrors.Add(1)
			stat.healthRecoveryAt.Store(time.Now().Add(openAIHealthRecoveryInterval).UnixNano())
		}
		if samples == 1 {
			stat.probeErrorBits.Store(math.Float64bits(errorSample))
		} else {
			updateEWMAAtomic(&stat.probeErrorBits, errorSample, alpha)
		}
		updateOptionalEWMAAtomic(&stat.probeTTFTBits, firstTokenMs, alpha)
		if success && firstTokenMs != nil {
			stat.probeTTFT.record(*firstTokenMs, time.Now())
		}
	}
}

func updateOptionalEWMAAtomic(target *atomic.Uint64, sample *int, alpha float64) {
	if sample == nil || *sample <= 0 {
		return
	}
	value := float64(*sample)
	for {
		oldBits := target.Load()
		oldValue := math.Float64frombits(oldBits)
		newValue := value
		if !math.IsNaN(oldValue) {
			newValue = alpha*value + (1-alpha)*oldValue
		}
		if target.CompareAndSwap(oldBits, math.Float64bits(newValue)) {
			return
		}
	}
}

func (s *openAIAccountRuntimeStats) loadOrCreateModel(accountID int64, model string) *openAIAccountRuntimeStat {
	key, ok := openAIAccountModelTransientKey(accountID, model)
	if !ok {
		return nil
	}
	if value, loaded := s.models.Load(key); loaded {
		stat, _ := value.(*openAIAccountRuntimeStat)
		return stat
	}
	stat := &openAIAccountRuntimeStat{}
	stat.ttftEWMABits.Store(math.Float64bits(math.NaN()))
	stat.probeTTFTBits.Store(math.Float64bits(math.NaN()))
	stat.historyTTFTBits.Store(math.Float64bits(math.NaN()))
	actual, _ := s.models.LoadOrStore(key, stat)
	result, _ := actual.(*openAIAccountRuntimeStat)
	return result
}

func (s *openAIAccountRuntimeStats) snapshot(accountID int64) (errorRate float64, ttft float64, hasTTFT bool) {
	if s == nil || accountID <= 0 {
		return 0, 0, false
	}
	value, ok := s.accounts.Load(accountID)
	if !ok {
		return 0, 0, false
	}
	stat, _ := value.(*openAIAccountRuntimeStat)
	if stat == nil {
		return 0, 0, false
	}
	return s.snapshotStat(stat)
}

// modelStat never falls back to account-wide evidence: an unmeasured model is
// unknown even when another model on this account is slow or failing.
func (s *openAIAccountRuntimeStats) modelStat(accountID int64, model string) *openAIAccountRuntimeStat {
	if s == nil {
		return nil
	}
	key, ok := openAIAccountModelTransientKey(accountID, model)
	if !ok {
		return nil
	}
	value, found := s.models.Load(key)
	if !found {
		return nil
	}
	stat, _ := value.(*openAIAccountRuntimeStat)
	return stat
}

func (s *openAIAccountRuntimeStats) snapshotForRequest(accountID int64, model string) (float64, float64, bool) {
	return s.snapshotStat(s.modelStat(accountID, model))
}

func (s *openAIAccountRuntimeStats) consecutiveErrorCountForRequest(accountID int64, model string) int64 {
	if stat := s.modelStat(accountID, model); stat != nil {
		return stat.consecutiveErrors.Load()
	}
	return 0
}

type openAIHealthSignal struct {
	errorRate float64
	ttft      float64
	hasTTFT   bool
	weight    float64
}

func (s *openAIAccountRuntimeStats) snapshotStat(stat *openAIAccountRuntimeStat) (float64, float64, bool) {
	return combineOpenAIHealthSignals(s.signalsForStat(stat))
}

func (s *openAIAccountRuntimeStats) signalsForStat(stat *openAIAccountRuntimeStat) []openAIHealthSignal {
	if stat == nil {
		return nil
	}
	signals := make([]openAIHealthSignal, 0, 3)
	if samples := stat.liveSamples.Load(); samples > 0 {
		signals = append(signals, openAIHealthSignal{
			errorRate: clamp01(math.Float64frombits(stat.errorRateEWMABits.Load())),
			ttft:      math.Float64frombits(stat.ttftEWMABits.Load()), hasTTFT: !math.IsNaN(math.Float64frombits(stat.ttftEWMABits.Load())),
			weight: math.Min(float64(samples), 10),
		})
	}
	if samples := stat.probeSamples.Load(); samples > 0 && openAIProbeSignalIsFresh(stat, time.Now()) {
		signals = append(signals, openAIHealthSignal{
			errorRate: clamp01(math.Float64frombits(stat.probeErrorBits.Load())),
			ttft:      math.Float64frombits(stat.probeTTFTBits.Load()), hasTTFT: !math.IsNaN(math.Float64frombits(stat.probeTTFTBits.Load())),
			weight: math.Min(float64(samples), 4),
		})
	}
	if samples := stat.historySamples.Load(); samples > 0 && stat.historyGeneration.Load() == s.historyGen.Load() {
		signals = append(signals, openAIHealthSignal{
			errorRate: clamp01(math.Float64frombits(stat.historyErrorBits.Load())),
			ttft:      math.Float64frombits(stat.historyTTFTBits.Load()), hasTTFT: !math.IsNaN(math.Float64frombits(stat.historyTTFTBits.Load())),
			weight: math.Min(float64(samples), 20),
		})
	}
	return signals
}

func openAIProbeSignalIsFresh(stat *openAIAccountRuntimeStat, now time.Time) bool {
	if stat == nil {
		return false
	}
	observedAt := stat.probeObservedAt.Load()
	if observedAt <= 0 {
		return false
	}
	age := now.Sub(time.Unix(0, observedAt))
	return age >= 0 && age <= openAISchedulerProbeSignalTTL
}

func combineOpenAIHealthSignals(signals []openAIHealthSignal) (errorRate float64, ttft float64, hasTTFT bool) {
	var weightSum, ttftWeight float64
	for _, signal := range signals {
		if signal.weight <= 0 {
			continue
		}
		errorRate += signal.errorRate * signal.weight
		weightSum += signal.weight
		if signal.hasTTFT && signal.ttft > 0 {
			ttft += signal.ttft * signal.weight
			ttftWeight += signal.weight
		}
	}
	if weightSum > 0 {
		errorRate = clamp01(errorRate / weightSum)
	}
	if ttftWeight > 0 {
		ttft /= ttftWeight
		hasTTFT = true
	}
	return
}

func (s *openAIAccountRuntimeStats) consecutiveErrorCount(accountID int64) int64 {
	if s == nil || accountID <= 0 {
		return 0
	}
	value, ok := s.accounts.Load(accountID)
	if !ok {
		return 0
	}
	stat, _ := value.(*openAIAccountRuntimeStat)
	if stat == nil {
		return 0
	}
	return stat.consecutiveErrors.Load()
}

// healthGateReasonForRequest only evaluates this account's effective upstream
// model. Missing or unattributed samples must not quarantine a different model.
func (s *openAIAccountRuntimeStats) healthGateReasonForRequest(accountID int64, model string) string {
	reason, _ := s.healthGateReasonForStat(s.modelStat(accountID, model))
	return reason
}

func (s *openAIAccountRuntimeStats) healthGateReasonForStat(stat *openAIAccountRuntimeStat) (string, bool) {
	if stat == nil {
		return "", false
	}
	if stat.consecutiveErrors.Load() >= openAIHealthGateConsecutiveErrors {
		return "consecutive_errors", true
	}
	signals := s.signalsForStat(stat)
	var evidenceWeight float64
	for _, signal := range signals {
		evidenceWeight += signal.weight
	}
	if evidenceWeight < 2 {
		return "", evidenceWeight > 0
	}
	errorRate, _, _ := combineOpenAIHealthSignals(signals)
	if errorRate > 0.5 {
		return "error_rate", true
	}
	return "", true
}

func (stat *openAIAccountRuntimeStat) healthRecoveryDue(now time.Time) bool {
	next := stat.healthRecoveryAt.Load()
	if next == 0 {
		// Historical failures need a bounded holdoff on their first evaluation.
		stat.healthRecoveryAt.CompareAndSwap(0, now.Add(openAIHealthRecoveryInterval).UnixNano())
		return false
	}
	return now.UnixNano() >= next
}

func (stat *openAIAccountRuntimeStat) claimHealthRecovery(now time.Time) bool {
	next := stat.healthRecoveryAt.Load()
	return next > 0 && now.UnixNano() >= next &&
		stat.healthRecoveryAt.CompareAndSwap(next, now.Add(openAIHealthRecoveryInterval).UnixNano())
}

func (s *openAIAccountRuntimeStats) size() int {
	if s == nil {
		return 0
	}
	return int(s.accountCount.Load())
}

// OpenAISchedulerHealthSnapshot is a bounded recent-history aggregate. Success
// samples come from usage logs; failures are restricted to provider-owned,
// account-attributable upstream errors so client cancellations and bad requests
// do not poison channel health.
type OpenAISchedulerHealthSnapshot struct {
	AccountID            int64
	Model                string
	SuccessCount         int64
	FailureCount         int64
	AvgTTFTMs            *float64
	TTFTSampleCount      int64
	LastTTFTSampleAt     *time.Time
	WeightedTTFTMs       *float64
	TTFTEffectiveSamples float64
	TTFTObservedAt       time.Time
	LastSuccessAt        *time.Time
	LastFailureAt        *time.Time
	CacheReadTokens      int64
	CacheEligibleTokens  int64
	CacheSampleCount     int64
	LastCacheSampleAt    *time.Time
}

type openAISchedulerHealthSnapshotRepository interface {
	GetOpenAISchedulerHealthSnapshots(ctx context.Context, since time.Time) ([]OpenAISchedulerHealthSnapshot, error)
}

func (s *openAIAccountRuntimeStats) replaceHistory(snapshots []OpenAISchedulerHealthSnapshot) {
	if s == nil {
		return
	}
	s.historyRefreshMu.Lock()
	defer s.historyRefreshMu.Unlock()
	generation := s.historyGen.Add(1)
	refreshedAt := time.Now()
	accountTotals := make(map[int64]OpenAISchedulerHealthSnapshot)
	newAccountIDs := make(map[int64]struct{})
	newModelKeys := make(map[openAIAccountModelKey]struct{})
	for _, snapshot := range snapshots {
		if snapshot.AccountID <= 0 || snapshot.SuccessCount+snapshot.FailureCount <= 0 {
			continue
		}
		apply := func(stat *openAIAccountRuntimeStat) {
			if stat == nil {
				return
			}
			total := snapshot.SuccessCount + snapshot.FailureCount
			stat.historyErrorBits.Store(math.Float64bits(float64(snapshot.FailureCount) / float64(total)))
			if snapshot.AvgTTFTMs != nil && *snapshot.AvgTTFTMs > 0 {
				stat.historyTTFTBits.Store(math.Float64bits(*snapshot.AvgTTFTMs))
			} else {
				stat.historyTTFTBits.Store(math.Float64bits(math.NaN()))
			}
			stat.historySamples.Store(total)
			stat.historyGeneration.Store(generation)
			stat.historyTTFT.Store(nil)
			if snapshot.WeightedTTFTMs != nil && snapshot.LastTTFTSampleAt != nil {
				stat.historyTTFT.Store(&schedulerTTFTEvidence{
					mean: *snapshot.WeightedTTFTMs, samples: snapshot.TTFTSampleCount,
					effectiveSamples: snapshot.TTFTEffectiveSamples,
					lastSampleAt:     *snapshot.LastTTFTSampleAt, observedAt: snapshot.TTFTObservedAt,
					generation: generation,
				})
			}
			evidence := &schedulerCacheEvidence{
				readTokens: snapshot.CacheReadTokens, eligibleTokens: snapshot.CacheEligibleTokens,
				samples: snapshot.CacheSampleCount, refreshedAt: refreshedAt, generation: generation,
			}
			if snapshot.LastCacheSampleAt != nil {
				evidence.lastSampleAt = *snapshot.LastCacheSampleAt
			}
			stat.cacheEvidence.Store(evidence)
		}
		key, hasModel := openAIAccountModelTransientKey(snapshot.AccountID, snapshot.Model)
		if hasModel {
			apply(s.loadOrCreateModel(snapshot.AccountID, snapshot.Model))
			newModelKeys[key] = struct{}{}
		}
		total := accountTotals[snapshot.AccountID]
		total.AccountID = snapshot.AccountID
		total.SuccessCount += snapshot.SuccessCount
		total.FailureCount += snapshot.FailureCount
		if snapshot.AvgTTFTMs != nil && snapshot.SuccessCount > 0 {
			weighted := *snapshot.AvgTTFTMs * float64(snapshot.SuccessCount)
			if total.AvgTTFTMs != nil {
				weighted += *total.AvgTTFTMs * float64(total.SuccessCount-snapshot.SuccessCount)
			}
			value := weighted / float64(total.SuccessCount)
			total.AvgTTFTMs = &value
		}
		accountTotals[snapshot.AccountID] = total
	}
	for accountID, total := range accountTotals {
		stat := s.loadOrCreate(accountID)
		count := total.SuccessCount + total.FailureCount
		stat.historyErrorBits.Store(math.Float64bits(float64(total.FailureCount) / float64(count)))
		if total.AvgTTFTMs != nil {
			stat.historyTTFTBits.Store(math.Float64bits(*total.AvgTTFTMs))
		} else {
			stat.historyTTFTBits.Store(math.Float64bits(math.NaN()))
		}
		stat.historySamples.Store(count)
		stat.historyGeneration.Store(generation)
		newAccountIDs[accountID] = struct{}{}
	}
	for accountID := range s.historyAccountIDs {
		if _, ok := newAccountIDs[accountID]; ok {
			continue
		}
		if value, ok := s.accounts.Load(accountID); ok {
			clearOpenAIHistorySignal(value)
		}
	}
	for key := range s.historyModelKeys {
		if _, ok := newModelKeys[key]; ok {
			continue
		}
		if value, ok := s.models.Load(key); ok {
			clearOpenAIHistorySignal(value)
		}
	}
	s.historyAccountIDs = newAccountIDs
	s.historyModelKeys = newModelKeys
}

func clearOpenAIHistorySignal(value any) {
	stat, _ := value.(*openAIAccountRuntimeStat)
	if stat == nil {
		return
	}
	stat.historySamples.Store(0)
	stat.historyTTFT.Store(nil)
	stat.cacheEvidence.Store(nil)
	stat.historyGeneration.Store(0)
	stat.historyTTFTBits.Store(math.Float64bits(math.NaN()))
}

type defaultOpenAIAccountScheduler struct {
	service                *OpenAIGatewayService
	metrics                openAIAccountSchedulerMetrics
	stats                  *openAIAccountRuntimeStats
	grokFreeQuotaGateCache sync.Map // key: int64(accountID), value: grokFreeQuotaGateCacheEntry
}

type openAISelectionProbeBudget struct {
	acquires  int
	rechecks  int
	attempted map[int64]struct{}
	limited   bool
}

func newOpenAISelectionProbeBudget() *openAISelectionProbeBudget {
	return &openAISelectionProbeBudget{attempted: make(map[int64]struct{})}
}

func (b *openAISelectionProbeBudget) enableLimit() {
	if b != nil {
		b.limited = true
	}
}

func (b *openAISelectionProbeBudget) recordAcquire(accountID int64) bool {
	if b == nil {
		return false
	}
	if !b.limited {
		return true
	}
	if b.acquires >= openAIAccountSelectionProbeLimit {
		return false
	}
	if b.attempted == nil {
		b.attempted = make(map[int64]struct{})
	}
	b.acquires++
	b.attempted[accountID] = struct{}{}
	return true
}

func (b *openAISelectionProbeBudget) recordRecheck() bool {
	if b == nil {
		return false
	}
	if !b.limited {
		return true
	}
	if b.rechecks >= openAIAccountSelectionProbeLimit {
		return false
	}
	b.rechecks++
	return true
}

func (b *openAISelectionProbeBudget) acquireExhausted() bool {
	return b != nil && b.limited && b.acquires >= openAIAccountSelectionProbeLimit
}

func (b *openAISelectionProbeBudget) wasAttempted(accountID int64) bool {
	if b == nil {
		return false
	}
	_, ok := b.attempted[accountID]
	return ok
}

type openAIStickyEscapeConfig struct {
	enabled   bool
	ttftMs    float64
	errorRate float64
}

func newDefaultOpenAIAccountScheduler(service *OpenAIGatewayService, stats *openAIAccountRuntimeStats) OpenAIAccountScheduler {
	if stats == nil {
		stats = newOpenAIAccountRuntimeStats()
	}
	return &defaultOpenAIAccountScheduler{
		service: service,
		stats:   stats,
	}
}

// attemptPreviousResponseLayer 尝试 previous_response_id 归属层：高级调度器
// Select 与 legacy+active composite pool 两条路径共用同一套 pin 选择与
// 兼容/transport/group/model/profit 复检。attempted=true 表示本层已执行（无论
// 是否命中）；selection 非 nil 即命中（含 owner WaitPlan），decision 已置
// StickyPreviousHit 与层名。
func (s *defaultOpenAIAccountScheduler) attemptPreviousResponseLayer(
	ctx context.Context,
	req OpenAIAccountScheduleRequest,
	decision *OpenAIAccountScheduleDecision,
) (*AccountSelectionResult, bool, error) {
	previousResponseID := strings.TrimSpace(req.PreviousResponseID)
	if previousResponseID == "" || NormalizeOpenAICompatiblePlatform(req.Platform) != PlatformOpenAI ||
		(req.StickyWeighted && req.PreviousResponseCanMove) {
		return nil, false, nil
	}
	selection, err := s.service.selectAccountByPreviousResponseIDForCapability(
		ctx,
		req.GroupID,
		previousResponseID,
		req.RequestedModel,
		req.ExcludedIDs,
		req.RequiredCapability,
		req.RequireCompact,
	)
	if err != nil {
		return nil, true, err
	}
	if selection != nil && selection.Account != nil {
		compatible, _ := s.isAccountRequestCompatibleReason(withOpenAIImageSizeStickyAccount(ctx, selection.Account.ID), selection.Account, req)
		hasGroupMetadata := len(selection.Account.GroupIDs) > 0 || len(selection.Account.AccountGroups) > 0
		groupCompatible := !hasGroupMetadata || selection.Account.matchesSchedulingGroup(req.GroupID)
		if hasGroupMetadata && s.service != nil {
			groupCompatible = s.service.openAIAccountMatchesSchedulingGroup(selection.Account, req.GroupID)
		}
		if !groupCompatible ||
			!compatible || !s.isAccountTransportCompatible(selection.Account, req.RequiredTransport) {
			if selection.ReleaseFunc != nil {
				selection.ReleaseFunc()
			}
			selection = nil
		}
	}
	if selection != nil && selection.Account != nil && req.PreviousResponseCanMove {
		if slow, _ := s.slowAccountStatus(selection.Account, req); slow {
			req.observation.recordStickyEscape(selection.Account.ID, openAISlowFirstOutputReason)
			if selection.ReleaseFunc != nil {
				selection.ReleaseFunc()
			}
			return nil, true, nil
		}
	}
	if selection != nil && selection.Account != nil {
		decision.Layer = openAIAccountScheduleLayerPreviousResponse
		decision.StickyPreviousHit = true
		decision.SelectedAccountID = selection.Account.ID
		decision.SelectedAccountType = selection.Account.Type
		if req.SessionHash != "" {
			_ = s.service.bindOpenAIStickySessionDuringSelection(ctx, req.GroupID, req.SessionHash, selection.Account.ID)
		}
		return selection, true, nil
	}
	return nil, true, nil
}

func (s *defaultOpenAIAccountScheduler) Select(
	ctx context.Context,
	req OpenAIAccountScheduleRequest,
) (selectionResult *AccountSelectionResult, decision OpenAIAccountScheduleDecision, selectionErr error) {
	ctx = withCompactScheduling(ctx, req.RequireCompact)
	observation := &openAIAccountScheduleObservation{}
	req.observation = observation
	if s != nil && s.service != nil && s.service.openAIGroupRequiresPrivacySet(ctx, req.GroupID) {
		req.RequirePrivacySet = true
	}
	ctx = withOpenAIImageSizeStickyAccount(withOpenAIImageSizeStickyAccount(ctx, req.StickyAccountID), req.StickyPreviousAccountID)
	start := time.Now()
	// 命名返回值保证 defer 写入的耗时同时返回给调用方。
	defer func() {
		decision.LatencyMs = time.Since(start).Milliseconds()
		decision.StickyEscapeReason = observation.stickyEscapeReason
		if len(observation.candidates) == 0 && selectionResult != nil && selectionResult.Account != nil {
			observation.candidates = []OpenAISchedulerObservabilityCandidate{{
				AccountID:   selectionResult.Account.ID,
				AccountName: selectionResult.Account.Name,
				Rank:        1,
				State:       "selected",
			}}
		}
		decision.Candidates = cloneSchedulerCandidates(observation.candidates)
		s.metrics.recordSelect(decision)
		if s.service != nil {
			s.service.RecordOpenAISchedulerObservabilitySelection(ctx, req, decision, selectionResult, selectionErr)
		}
	}()

	if req.PinnedAccountID > 0 {
		selection, _, err := s.selectBySessionHash(ctx, req)
		if err != nil {
			return nil, decision, err
		}
		decision.Layer = openAIAccountScheduleLayerLoadBalance
		if selection == nil || selection.Account == nil {
			return nil, decision, ErrNoAvailableAccounts
		}
		decision.SelectedAccountID = selection.Account.ID
		decision.SelectedAccountType = selection.Account.Type
		return selection, decision, nil
	}
	selection, attempted, err := s.attemptPreviousResponseLayer(ctx, req, &decision)
	if err != nil {
		return nil, decision, err
	}
	if attempted && selection != nil {
		return selection, decision, nil
	}
	if observation.stickyEscapeReason == openAISlowFirstOutputReason {
		req.PreserveStickyBinding = true
	}

	if req.GuardianParentAccountID > 0 {
		parentReq := req
		parentReq.StickyAccountID = req.GuardianParentAccountID
		parentReq.PreserveStickyBinding = true
		selection, _, err := s.selectBySessionHash(ctx, parentReq)
		if err != nil {
			return nil, decision, err
		}
		if selection != nil && selection.Account != nil {
			decision.Layer = openAIAccountScheduleLayerGuardianParent
			decision.StickySessionHit = true
			decision.SelectedAccountID = selection.Account.ID
			decision.SelectedAccountType = selection.Account.Type
			return selection, decision, nil
		}
	}

	if preferred := s.selectUserPreferredAccount(ctx, req); preferred != nil {
		decision.Layer = userPreferredAccountLayer
		decision.SelectedAccountID = preferred.Account.ID
		decision.SelectedAccountType = preferred.Account.Type
		return preferred, decision, nil
	}
	callerExcludedIDs := req.ExcludedIDs
	// Finish before the observation defer. Keep caller exclusions, but honor
	// binding-preservation flags raised by the ordinary sticky escape below.
	defer func() {
		fallbackReq := req
		fallbackReq.ExcludedIDs = callerExcludedIDs
		s.finishUserPreferredLatencyFallback(ctx, fallbackReq, &selectionResult, &decision, &selectionErr)
	}()

	req.ExcludedIDs = excludeUserPreferredAccount(ctx, req.GroupID, req.ExcludedIDs)

	// An established session owns its account while that account remains healthy.
	// Weighted scoring is used for initial placement and failover, not to reshuffle
	// a healthy conversation on every turn.
	{
		selection, stickyEscapeReason, err := s.selectBySessionHash(ctx, req)
		if err != nil {
			return nil, decision, err
		}
		if selection != nil && selection.Account != nil && (selection.Acquired || observation.preferredLatencyFallbackID == 0) {
			decision.Layer = openAIAccountScheduleLayerSessionSticky
			decision.StickySessionHit = true
			decision.SelectedAccountID = selection.Account.ID
			decision.SelectedAccountType = selection.Account.Type
			return selection, decision, nil
		}
		if stickyEscapeReason != "" {
			observation.stickyEscapeReason = stickyEscapeReason
			req.PreserveStickyBinding = true
		}
	}

	selection, candidateCount, topK, loadSkew, err := s.selectByLoadBalance(ctx, req)
	if (selection == nil || !selection.Acquired) &&
		(err == nil || errors.Is(err, ErrNoAvailableAccounts) || errors.Is(err, ErrNoAvailableCompactAccounts)) &&
		observation.hasStickyTTFTFallback() {
		req.allowStickyTTFTFallback = true
		fallback, fallbackCount, fallbackTopK, fallbackSkew, fallbackErr := s.selectByLoadBalance(ctx, req)
		// Keep an existing ordinary wait plan unless the fallback can start now.
		if selection == nil || (fallbackErr == nil && fallback != nil && fallback.Acquired) {
			selection, candidateCount, topK, loadSkew, err = fallback, fallbackCount, fallbackTopK, fallbackSkew, fallbackErr
		}
	}
	decision.Layer = openAIAccountScheduleLayerLoadBalance
	decision.CandidateCount = candidateCount
	decision.TopK = topK
	decision.LoadSkew = loadSkew
	if err != nil {
		return nil, decision, err
	}
	if selection != nil && selection.Account != nil {
		decision.SelectedAccountID = selection.Account.ID
		decision.SelectedAccountType = selection.Account.Type
		if req.StickyWeighted {
			if req.StickyPreviousAccountID > 0 && selection.Account.ID == req.StickyPreviousAccountID {
				decision.StickyPreviousHit = true
			}
			if req.StickyAccountID > 0 && selection.Account.ID == req.StickyAccountID {
				decision.StickySessionHit = true
			}
		}
	}
	return selection, decision, nil
}

func (s *defaultOpenAIAccountScheduler) selectBySessionHash(
	ctx context.Context,
	req OpenAIAccountScheduleRequest,
) (*AccountSelectionResult, string, error) {
	sessionHash := strings.TrimSpace(req.SessionHash)
	pinned := req.PinnedAccountID > 0
	if s == nil || s.service == nil || (!pinned && !req.preferredAccount && (sessionHash == "" || s.service.cache == nil)) {
		return nil, "", nil
	}

	accountID := req.PinnedAccountID
	if accountID <= 0 {
		accountID = req.StickyAccountID
	}
	clearBinding := func() {
		if !pinned && !req.PreserveStickyBinding {
			_ = s.service.deleteStickySessionAccountID(ctx, req.GroupID, sessionHash)
		}
	}
	if accountID <= 0 {
		var err error
		accountID, err = s.service.getStickySessionAccountID(ctx, req.GroupID, sessionHash)
		if err != nil || accountID <= 0 {
			return nil, "", nil
		}
	}
	if accountID <= 0 {
		return nil, "", nil
	}
	if req.ExcludedIDs != nil {
		if _, excluded := req.ExcludedIDs[accountID]; excluded {
			return nil, "", nil
		}
	}
	ctx = withOpenAIImageSizeStickyAccount(ctx, accountID)

	account, err := s.service.getSchedulableAccount(ctx, accountID)
	if err != nil || account == nil {
		clearBinding()
		return nil, "", nil
	}
	// composite pool denied 平台：sticky 账号只是暂时排除——必须在
	// shouldClearStickySession / recheck 等会 clearBinding 的分支之前跳过，
	// 保留绑定回落其它候选。
	if compositePoolPlatformDenied(ctx, account.Platform) {
		return nil, "", nil
	}
	if shouldClearStickySession(account, req.RequestedModel) || !openAISchedulingPlatformMatchesAccount(ctx, account, req.Platform) || !account.IsOpenAICompatible() || !account.IsSchedulable() {
		clearBinding()
		return nil, "", nil
	}
	if !s.isAccountRequestCompatible(ctx, account, req) {
		return nil, "", nil
	}
	if !s.isAccountTransportCompatible(account, req.RequiredTransport) {
		clearBinding()
		return nil, "", nil
	}
	account = s.service.recheckSelectedOpenAIAccountFromDB(ctx, account, req.GroupID, req.Platform, req.RequestedModel, req.RequireCompact, req.RequiredCapability)
	if account == nil || !s.service.openAIAccountMatchesSchedulingGroup(account, req.GroupID) || !s.isAccountRequestCompatible(ctx, account, req) || !s.isAccountTransportCompatible(account, req.RequiredTransport) {
		clearBinding()
		return nil, "", nil
	}
	// Free-tier soft gate: sticky session must not pin an over-quota free OAuth account.
	// Admin QueryQuota / import probes do not use this path.
	if account != nil && len(s.filterGrokFreeQuotaAccounts(ctx, []Account{*account})) == 0 {
		clearBinding()
		return nil, "", nil
	}
	// Team+model cool: sticky must not pin a sibling under the same team 429 window.
	now := time.Now()
	upstreamModel := canonicalOpenAIAccountSchedulingModel(account, req.RequestedModel)
	if account != nil && isGrokTeamModelRateLimited(account, upstreamModel, now) {
		clearBinding()
		return nil, "", nil
	}
	if account != nil && isGrokModelQuotaBlocked(account.ID, upstreamModel, now) {
		clearBinding()
		return nil, "", nil
	}
	if req.preferredAccount && s.stats.healthGateReasonForRequest(accountID, openAIAccountHealthModel(account, req)) != "" {
		return nil, "", nil
	}
	escapeCfg := s.service.openAIStickyEscapeConfig()
	allowPreferredLatency := req.preferredAccount && req.preferredLatencyFallback
	if slow, _ := s.slowAccountStatus(account, req); slow && !pinned && !req.DisableStickyEscape && !allowPreferredLatency {
		req.observation.recordStickyEscape(accountID, openAISlowFirstOutputReason)
		return nil, openAISlowFirstOutputReason, nil
	}
	if reason, errorRate, ttft, shouldEscape := s.shouldEscapeStickyAccount(accountID, openAIAccountHealthModel(account, req), escapeCfg); !pinned && !req.DisableStickyEscape && shouldEscape && (!allowPreferredLatency || reason != "ttft") {
		slog.Info("sticky_escape_triggered",
			"account_id", accountID,
			"model", openAIAccountHealthModel(account, req),
			"reason", reason,
			"error_rate", errorRate,
			"ttft", ttft,
		)
		req.observation.recordStickyEscape(accountID, reason)
		return nil, reason, nil
	}
	result, acquireErr := s.service.tryAcquireAccountSlot(ctx, accountID, account.Concurrency)
	if acquireErr != nil && req.DisableStickyEscape {
		return nil, "", acquireErr
	}
	if acquireErr == nil && result != nil && result.Acquired {
		if !pinned && !req.PreserveStickyBinding {
			_ = s.service.refreshStickySessionTTL(ctx, req.GroupID, sessionHash, s.service.openAIWSSessionStickyTTL())
		}
		return attachSelectionProfitGate(ctx, &AccountSelectionResult{
			Account:     account,
			Acquired:    true,
			ReleaseFunc: result.ReleaseFunc,
		}), "", nil
	}

	// A preference never makes a request queue while other accounts can serve it.
	if req.preferredAccount {
		return nil, "", nil
	}

	cfg := s.service.schedulingConfig()
	// WaitPlan.MaxConcurrency 使用 Concurrency（非 EffectiveLoadFactor），因为 WaitPlan 控制的是 Redis 实际并发槽位等待。
	if s.service.concurrencyService != nil {
		// Load-aware scheduling must not defeat the cache binding it exists to
		// preserve: a full sticky account joins its bounded wait queue first and
		// only spills to a cache-cold account once that queue is full. This keeps
		// the advanced scheduler aligned with the legacy path, which has always
		// waited before spilling (selectAccountForModelWithExclusions).
		if s.shouldSpillStickyOnConcurrencyFull(ctx, req, accountID, escapeCfg, acquireErr, result) {
			errorRate, ttft, _ := s.stats.snapshotForRequest(accountID, openAIAccountHealthModel(account, req))
			slog.Info("sticky_escape_triggered",
				"account_id", accountID,
				"model", openAIAccountHealthModel(account, req),
				"reason", "concurrency_full",
				"error_rate", errorRate,
				"ttft", ttft,
			)
			req.observation.recordStickyEscape(accountID, "concurrency_full")
			return nil, "concurrency_full", nil
		}
		return attachSelectionProfitGate(ctx, &AccountSelectionResult{
			Account: account,
			WaitPlan: &AccountWaitPlan{
				AccountID:      accountID,
				MaxConcurrency: account.Concurrency,
				Timeout:        cfg.StickySessionWaitTimeout,
				MaxWaiting:     cfg.StickySessionMaxWaiting,
			},
		}), "", nil
	}
	return nil, "", nil
}

// shouldSpillStickyOnConcurrencyFull decides whether a full sticky account
// should immediately spill to a cache-cold account instead of waiting for its
// own slot to free up.
//
// Waiting is the default: the whole point of the sticky binding is that the
// conversation keeps hitting the same upstream account, because prompt caches
// are account-scoped and a spill throws away every cached token in the context.
// A bounded wait therefore costs a little first-token latency and saves a full
// cache miss, and the wait is bounded twice over (MaxWaiting queue slots and
// StickySessionWaitTimeout). Only spill when:
//
//   - the caller pinned the account (pinned tasks must never move), or
//   - the escape feature is off for this request, or
//   - load already has no free slot AND the account's wait queue is already
//     full, i.e. queueing would be rejected anyway and the request would fail
//     with 429 rather than make progress on another account.
//
// Reading the wait queue costs one Redis GET, and only on the rare path where
// the slot acquisition already failed.
func (s *defaultOpenAIAccountScheduler) shouldSpillStickyOnConcurrencyFull(
	ctx context.Context,
	req OpenAIAccountScheduleRequest,
	accountID int64,
	escapeCfg openAIStickyEscapeConfig,
	acquireErr error,
	result *AcquireResult,
) bool {
	if req.PinnedAccountID > 0 || req.DisableStickyEscape {
		return false
	}
	if !escapeCfg.enabled || acquireErr != nil || result == nil || result.Acquired {
		return false
	}
	// No concurrency service means no queue either; the caller falls through to
	// its own handling, so never report a spill here.
	if s == nil || s.service == nil || s.service.concurrencyService == nil {
		return false
	}
	cfg := s.service.schedulingConfig()
	if cfg.StickySessionMaxWaiting <= 0 {
		return true
	}
	waitingCount, err := s.service.concurrencyService.GetAccountWaitingCount(ctx, accountID)
	if err != nil {
		// Fail open to the old behaviour (spill) rather than park the request on a
		// queue we cannot observe; a broken counter must not stall traffic.
		return true
	}
	return waitingCount >= cfg.StickySessionMaxWaiting
}

func openAIAccountSchedulingPriority(account *Account, groupID *int64) int {
	if account == nil {
		return 0
	}
	if groupID != nil {
		for _, accountGroup := range account.AccountGroups {
			if accountGroup.GroupID == *groupID {
				return accountGroup.Priority
			}
		}
	}
	return account.Priority
}

// Match handler-side result attribution, including compact-only mappings and
// passthrough accounts that preserve the incoming model.
func openAIAccountHealthModel(account *Account, req OpenAIAccountScheduleRequest) string {
	if account != nil && account.IsOpenAI() {
		return ResolveOpenAIAccountUpstreamModelForRequest(account, req.RequestedModel, req.RequireCompact)
	}
	return canonicalOpenAIAccountSchedulingModel(account, req.RequestedModel)
}

func (s *defaultOpenAIAccountScheduler) shouldEscapeStickyAccount(accountID int64, model string, cfg openAIStickyEscapeConfig) (reason string, errorRate float64, ttft float64, shouldEscape bool) {
	if !cfg.enabled || s == nil || s.stats == nil || accountID <= 0 {
		return "", 0, 0, false
	}
	errorRate, ttft, hasTTFT := s.stats.snapshotForRequest(accountID, model)
	if s.stats.consecutiveErrorCountForRequest(accountID, model) >= openAIStickyEscapeConsecutiveErrors {
		return "consecutive_errors", errorRate, ttft, true
	}
	if errorRate > cfg.errorRate {
		return "error_rate", errorRate, ttft, true
	}
	// Only latency is eligible for a last-resort fallback. Do not let a slow
	// measurement hide an error-rate exclusion for the same account.
	if hasTTFT && ttft > cfg.ttftMs {
		return "ttft", errorRate, ttft, true
	}
	return "", errorRate, ttft, false
}

type openAIAccountCandidateScore struct {
	ttftEvidence        schedulerTTFTSnapshot
	cacheHitRate        *float64
	cacheSampleCount    int64
	cacheScore          float64
	account             *Account
	loadInfo            *AccountLoadInfo
	loadKnown           bool
	excluded            bool
	primaryScore        float64
	baseScore           float64
	score               float64
	priority            int
	errorRate           float64
	ttft                float64
	hasTTFT             bool
	slowDeprioritized   bool
	slowProbeDue        bool
	slowRecoveryProbe   bool
	healthRecoveryProbe bool
	stickyTTFTFallback  bool
}

func (o *openAIAccountScheduleObservation) recordStickyEscape(accountID int64, reason string) {
	if o == nil || strings.TrimSpace(reason) == "" {
		return
	}
	if o.stickyEscapeReason == "" {
		o.stickyEscapeReason = reason
	}
	if accountID > 0 && reason != openAISlowFirstOutputReason {
		if o.stickyEscapeReasons == nil {
			o.stickyEscapeReasons = make(map[int64]string)
		}
		o.stickyEscapeReasons[accountID] = reason
	}
	o.recordCandidateReason(accountID, reason)
}

func (o *openAIAccountScheduleObservation) isStickyEscapeAccount(accountID int64) bool {
	if o == nil || accountID <= 0 {
		return false
	}
	reason := o.stickyEscapeReasons[accountID]
	return reason != "" && reason != "ttft"
}

func (o *openAIAccountScheduleObservation) isStickyTTFTFallback(accountID int64) bool {
	return o != nil && o.stickyEscapeReasons[accountID] == "ttft"
}

func (o *openAIAccountScheduleObservation) hasStickyTTFTFallback() bool {
	if o == nil {
		return false
	}
	for _, reason := range o.stickyEscapeReasons {
		if reason == "ttft" {
			return true
		}
	}
	return false
}

func (o *openAIAccountScheduleObservation) recordCandidateReason(accountID int64, reason string) {
	if o == nil || accountID <= 0 || strings.TrimSpace(reason) == "" {
		return
	}
	if o.candidateReasons == nil {
		o.candidateReasons = make(map[int64]string)
	}
	o.candidateReasons[accountID] = reason
}

func (o *openAIAccountScheduleObservation) captureCandidates(candidates []openAIAccountCandidateScore) {
	if o == nil || len(candidates) == 0 {
		return
	}
	ranked := append([]openAIAccountCandidateScore(nil), candidates...)
	sort.SliceStable(ranked, func(i, j int) bool {
		return isOpenAIAccountCandidateBetter(ranked[i], ranked[j])
	})
	if len(ranked) > 12 {
		ranked = ranked[:12]
	}
	o.candidates = make([]OpenAISchedulerObservabilityCandidate, 0, len(ranked))
	for index, candidate := range ranked {
		if candidate.account == nil {
			continue
		}
		state := "eligible"
		if candidate.slowDeprioritized || candidate.stickyTTFTFallback {
			state = "deprioritized"
		}
		if candidate.excluded {
			state = "excluded"
		}
		o.candidates = append(o.candidates, OpenAISchedulerObservabilityCandidate{
			TTFTMs:           candidate.ttftEvidence.observedMS(),
			TTFTSampleCount:  candidate.ttftEvidence.samples,
			TTFTLastSampleAt: candidate.ttftEvidence.observedAt(),
			TTFTConfidence:   candidate.ttftEvidence.confidence,
			TTFTSource:       candidate.ttftEvidence.source,
			AccountID:        candidate.account.ID,
			AccountName:      candidate.account.Name,
			Rank:             index + 1,
			BaseScore:        candidate.baseScore,
			StickyBonus:      candidate.score - candidate.baseScore,
			TotalScore:       candidate.score,
			CacheHitRate:     candidate.cacheHitRate,
			CacheSampleCount: candidate.cacheSampleCount,
			CacheScore:       candidate.cacheScore,
			State:            state,
			Reason:           o.candidateReasons[candidate.account.ID],
		})
	}
}

func openAIWeightedStickyWithinScoreGap(baseScore float64, bestBaseScore float64) bool {
	if math.IsNaN(baseScore) || math.IsInf(baseScore, 0) || math.IsNaN(bestBaseScore) || math.IsInf(bestBaseScore, 0) {
		return false
	}
	if baseScore >= bestBaseScore {
		return true
	}
	scale := math.Max(math.Abs(bestBaseScore), 1)
	return bestBaseScore-baseScore <= scale*openAIWeightedStickyMaxScoreGapRatio
}

type openAIAccountCandidateHeap []openAIAccountCandidateScore

func (h openAIAccountCandidateHeap) Len() int {
	return len(h)
}

func (h openAIAccountCandidateHeap) Less(i, j int) bool {
	// 最小堆根节点保存“最差”候选，便于 O(log k) 维护 topK。
	return isOpenAIAccountCandidateBetter(h[j], h[i])
}

func (h openAIAccountCandidateHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
}

func (h *openAIAccountCandidateHeap) Push(x any) {
	candidate, ok := x.(openAIAccountCandidateScore)
	if !ok {
		panic("openAIAccountCandidateHeap: invalid element type")
	}
	*h = append(*h, candidate)
}

func (h *openAIAccountCandidateHeap) Pop() any {
	old := *h
	n := len(old)
	last := old[n-1]
	*h = old[:n-1]
	return last
}

type openAIAccountPrimaryCandidateHeap []openAIAccountCandidateScore

func (h openAIAccountPrimaryCandidateHeap) Len() int {
	return len(h)
}

func (h openAIAccountPrimaryCandidateHeap) Less(i, j int) bool {
	return isOpenAIAccountCandidatePrimaryBetter(h[j], h[i])
}

func (h openAIAccountPrimaryCandidateHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
}

func (h *openAIAccountPrimaryCandidateHeap) Push(x any) {
	candidate, ok := x.(openAIAccountCandidateScore)
	if !ok {
		panic("openAIAccountPrimaryCandidateHeap: invalid element type")
	}
	*h = append(*h, candidate)
}

func (h *openAIAccountPrimaryCandidateHeap) Pop() any {
	old := *h
	n := len(old)
	last := old[n-1]
	*h = old[:n-1]
	return last
}

func isOpenAIAccountCandidateBetter(left openAIAccountCandidateScore, right openAIAccountCandidateScore) bool {
	if left.score != right.score {
		return left.score > right.score
	}
	if left.account.Priority != right.account.Priority {
		return left.account.Priority < right.account.Priority
	}
	if left.loadInfo.LoadRate != right.loadInfo.LoadRate {
		return left.loadInfo.LoadRate < right.loadInfo.LoadRate
	}
	if left.loadInfo.WaitingCount != right.loadInfo.WaitingCount {
		return left.loadInfo.WaitingCount < right.loadInfo.WaitingCount
	}
	return left.account.ID < right.account.ID
}

func isOpenAIAccountCandidatePrimaryBetter(left openAIAccountCandidateScore, right openAIAccountCandidateScore) bool {
	if left.primaryScore != right.primaryScore {
		return left.primaryScore > right.primaryScore
	}
	// TTFT may break an exact primary-policy tie, but cannot override a better
	// result from the preset's non-TTFT factors.
	return isOpenAIAccountCandidateBetter(left, right)
}

func selectTopKOpenAICandidates(candidates []openAIAccountCandidateScore, topK int) []openAIAccountCandidateScore {
	if len(candidates) == 0 {
		return nil
	}
	if topK <= 0 {
		topK = 1
	}
	if topK >= len(candidates) {
		ranked := append([]openAIAccountCandidateScore(nil), candidates...)
		sort.Slice(ranked, func(i, j int) bool {
			return isOpenAIAccountCandidateBetter(ranked[i], ranked[j])
		})
		return ranked
	}

	best := make(openAIAccountCandidateHeap, 0, topK)
	for _, candidate := range candidates {
		if len(best) < topK {
			heap.Push(&best, candidate)
			continue
		}
		if isOpenAIAccountCandidateBetter(candidate, best[0]) {
			best[0] = candidate
			heap.Fix(&best, 0)
		}
	}

	ranked := make([]openAIAccountCandidateScore, len(best))
	copy(ranked, best)
	sort.Slice(ranked, func(i, j int) bool {
		return isOpenAIAccountCandidateBetter(ranked[i], ranked[j])
	})
	return ranked
}

func selectTopKOpenAIPrimaryCandidates(candidates []openAIAccountCandidateScore, topK int) []openAIAccountCandidateScore {
	if len(candidates) == 0 {
		return nil
	}
	if topK <= 0 {
		topK = 1
	}
	if topK >= len(candidates) {
		ranked := append([]openAIAccountCandidateScore(nil), candidates...)
		sort.Slice(ranked, func(i, j int) bool {
			return isOpenAIAccountCandidatePrimaryBetter(ranked[i], ranked[j])
		})
		return ranked
	}

	best := make(openAIAccountPrimaryCandidateHeap, 0, topK)
	for _, candidate := range candidates {
		if len(best) < topK {
			heap.Push(&best, candidate)
			continue
		}
		if isOpenAIAccountCandidatePrimaryBetter(candidate, best[0]) {
			best[0] = candidate
			heap.Fix(&best, 0)
		}
	}

	ranked := make([]openAIAccountCandidateScore, len(best))
	copy(ranked, best)
	sort.Slice(ranked, func(i, j int) bool {
		return isOpenAIAccountCandidatePrimaryBetter(ranked[i], ranked[j])
	})
	return ranked
}

type openAISelectionRNG struct {
	state uint64
}

func newOpenAISelectionRNG(seed uint64) openAISelectionRNG {
	if seed == 0 {
		seed = 0x9e3779b97f4a7c15
	}
	return openAISelectionRNG{state: seed}
}

func (r *openAISelectionRNG) nextUint64() uint64 {
	// xorshift64*
	x := r.state
	x ^= x >> 12
	x ^= x << 25
	x ^= x >> 27
	r.state = x
	return x * 2685821657736338717
}

func (r *openAISelectionRNG) nextFloat64() float64 {
	// [0,1)
	return float64(r.nextUint64()>>11) / (1 << 53)
}

func deriveOpenAISelectionSeed(req OpenAIAccountScheduleRequest) uint64 {
	hasher := fnv.New64a()
	writeValue := func(value string) {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			return
		}
		_, _ = hasher.Write([]byte(trimmed))
		_, _ = hasher.Write([]byte{0})
	}

	writeValue(req.SessionHash)
	writeValue(req.PreviousResponseID)
	writeValue(req.RequestedModel)
	if req.GroupID != nil {
		_, _ = hasher.Write([]byte(strconv.FormatInt(*req.GroupID, 10)))
	}

	seed := hasher.Sum64()
	// 对“无会话锚点”的纯负载均衡请求引入时间熵，避免固定命中同一账号。
	if strings.TrimSpace(req.SessionHash) == "" && strings.TrimSpace(req.PreviousResponseID) == "" {
		seed ^= uint64(time.Now().UnixNano())
	}
	if seed == 0 {
		seed = uint64(time.Now().UnixNano()) ^ 0x9e3779b97f4a7c15
	}
	return seed
}

func buildOpenAIWeightedSelectionOrder(
	candidates []openAIAccountCandidateScore,
	req OpenAIAccountScheduleRequest,
) []openAIAccountCandidateScore {
	return buildOpenAIWeightedSelectionOrderWithTTFTBias(candidates, req, 0)
}

// buildOpenAIWeightedSelectionOrderWithTTFTBias keeps every candidate's draw
// weight positive while giving faster measured TTFT a bounded multiplier. It
// deliberately remains probabilistic: latency is a preference, not a hard
// routing rule, and unmeasured accounts keep an exploration path.
func buildOpenAIWeightedSelectionOrderWithTTFTBias(
	candidates []openAIAccountCandidateScore,
	req OpenAIAccountScheduleRequest,
	ttftPreferenceWeight float64,
) []openAIAccountCandidateScore {
	if len(candidates) <= 1 {
		return append([]openAIAccountCandidateScore(nil), candidates...)
	}

	pool := append([]openAIAccountCandidateScore(nil), candidates...)
	weights := make([]float64, len(pool))
	ttftMultipliers := openAITTFTSelectionMultipliers(pool, ttftPreferenceWeight)
	minScore := pool[0].score
	for i := 1; i < len(pool); i++ {
		if pool[i].score < minScore {
			minScore = pool[i].score
		}
	}
	for i := range pool {
		// 将 top-K 分值平移到正区间，避免“单一最高分账号”长期垄断。
		weight := (pool[i].score - minScore) + 1.0
		if math.IsNaN(weight) || math.IsInf(weight, 0) || weight <= 0 {
			weight = 1.0
		}
		weights[i] = weight * ttftMultipliers[i]
	}

	order := make([]openAIAccountCandidateScore, 0, len(pool))
	rng := newOpenAISelectionRNG(deriveOpenAISelectionSeed(req))
	for len(pool) > 0 {
		total := 0.0
		for _, w := range weights {
			total += w
		}

		selectedIdx := 0
		if total > 0 {
			r := rng.nextFloat64() * total
			acc := 0.0
			for i, w := range weights {
				acc += w
				if r <= acc {
					selectedIdx = i
					break
				}
			}
		} else {
			selectedIdx = int(rng.nextUint64() % uint64(len(pool)))
		}

		order = append(order, pool[selectedIdx])
		pool = append(pool[:selectedIdx], pool[selectedIdx+1:]...)
		weights = append(weights[:selectedIdx], weights[selectedIdx+1:]...)
		ttftMultipliers = append(ttftMultipliers[:selectedIdx], ttftMultipliers[selectedIdx+1:]...)
	}
	return order
}

func openAITTFTSelectionMultipliers(candidates []openAIAccountCandidateScore, preferenceWeight float64) []float64 {
	multipliers := make([]float64, len(candidates))
	for i := range multipliers {
		multipliers[i] = 1
	}
	if preferenceWeight <= 0 || math.IsNaN(preferenceWeight) || math.IsInf(preferenceWeight, 0) {
		return multipliers
	}

	// A configuration can intentionally request a strong TTFT preference, but
	// cap the extra draw multiplier so slower accounts always retain a non-zero
	// exploration path.
	strength := math.Min(preferenceWeight, 4)
	for i, factor := range openAITTFTFactors(candidates) {
		// Keep the original maximum fast/slow multiplier ratio (1+strength),
		// with unknown evidence neutral at 1.
		multipliers[i] = math.Exp(math.Log1p(strength) * (factor - 0.5))
	}
	return multipliers
}

func validOpenAICandidateTTFT(candidate openAIAccountCandidateScore) bool {
	return candidate.hasTTFT && candidate.ttft > 0 && !math.IsNaN(candidate.ttft) && !math.IsInf(candidate.ttft, 0)
}

func (s *defaultOpenAIAccountScheduler) buildOpenAIAccountLoadPlan(
	ctx context.Context,
	req OpenAIAccountScheduleRequest,
	filtered []*Account,
	loadMap map[int64]*AccountLoadInfo,
) openAIAccountLoadPlan {
	now := time.Now()
	allCandidates := make([]openAIAccountCandidateScore, 0, len(filtered))
	for _, account := range filtered {
		loadInfo, loadKnown := loadMap[account.ID]
		if !loadKnown || loadInfo == nil {
			loadInfo = &AccountLoadInfo{AccountID: account.ID}
			loadKnown = false
		}
		errorRate := 0.0
		if s.stats != nil {
			errorRate, _, _ = s.stats.snapshotForRequest(
				account.ID,
				openAIAccountHealthModel(account, req),
			)
		}
		allCandidates = append(allCandidates, openAIAccountCandidateScore{
			account:            account,
			loadInfo:           loadInfo,
			loadKnown:          loadKnown,
			excluded:           len(filtered) > 1 && req.observation.isStickyEscapeAccount(account.ID),
			stickyTTFTFallback: req.observation.isStickyTTFTFallback(account.ID),
			errorRate:          errorRate,
		})
		item := &allCandidates[len(allCandidates)-1]
		item.setTTFT(s.stats.ttftForRequestNow(account.ID, openAIAccountHealthModel(account, req)))
		item.slowDeprioritized, item.slowProbeDue = s.slowAccountStatus(account, req)
		if item.slowDeprioritized && !item.stickyTTFTFallback {
			req.observation.recordCandidateReason(account.ID, openAISlowFirstOutputReason)
		}
	}

	candidates := allCandidates
	staleSnapshotCompactRetry := make([]openAIAccountCandidateScore, 0, len(allCandidates))
	if req.RequireCompact {
		candidates = make([]openAIAccountCandidateScore, 0, len(allCandidates))
		for _, candidate := range allCandidates {
			if openAICompactSupportTier(candidate.account) == 0 {
				staleSnapshotCompactRetry = append(staleSnapshotCompactRetry, candidate)
				continue
			}
			candidates = append(candidates, candidate)
		}
	}

	// Health is otherwise only a soft score and can be outweighed by priority,
	// cost, load or sticky bonuses. Quarantine a known-bad model only when a
	// non-quarantined alternative exists; if the whole pool is bad, retain the
	// degraded pool as a last-resort fallback.
	if s.stats != nil && len(candidates) > 1 {
		healthReasons := make([]string, len(candidates))
		healthyAlternatives := 0
		for i := range candidates {
			candidate := &candidates[i]
			healthReasons[i] = s.stats.healthGateReasonForRequest(
				candidate.account.ID,
				openAIAccountHealthModel(candidate.account, req),
			)
			if !candidate.excluded && healthReasons[i] == "" {
				healthyAlternatives++
			}
		}
		if healthyAlternatives > 0 {
			for i := range candidates {
				if healthReasons[i] == "" || candidates[i].excluded {
					continue
				}
				candidates[i].excluded = true
				stat := s.stats.modelStat(candidates[i].account.ID, openAIAccountHealthModel(candidates[i].account, req))
				candidates[i].healthRecoveryProbe = stat != nil && stat.healthRecoveryDue(now)
				req.observation.recordCandidateReason(candidates[i].account.ID, healthReasons[i])
			}
		}
	}

	plan := openAIAccountLoadPlan{
		allCandidates:             allCandidates,
		candidates:                candidates,
		staleSnapshotCompactRetry: staleSnapshotCompactRetry,
		candidateCount:            len(candidates),
		// The avoided account may be in a different subscription pool. Exhaust
		// this pool's alternatives before making that account eligible again.
		includeOverflowFallback: req.observation.hasStickyTTFTFallback() || (req.observation != nil && req.observation.preferredLatencyFallbackID > 0),
	}
	for _, candidate := range candidates {
		if candidate.slowDeprioritized || candidate.stickyTTFTFallback {
			plan.includeOverflowFallback = true
			break
		}
	}
	if len(candidates) == 0 {
		plan.selectionOrder = s.buildOpenAISelectionOrder(req, plan)
		return plan
	}

	minPriority, maxPriority := openAIAccountSchedulingPriority(candidates[0].account, req.GroupID), openAIAccountSchedulingPriority(candidates[0].account, req.GroupID)
	maxWaiting := 1
	loadRateSum := 0.0
	loadRateSumSquares := 0.0
	for i := range candidates {
		candidate := &candidates[i]
		candidate.priority = openAIAccountSchedulingPriority(candidate.account, req.GroupID)
		if candidate.priority < minPriority {
			minPriority = candidate.priority
		}
		if candidate.priority > maxPriority {
			maxPriority = candidate.priority
		}
		if candidate.loadInfo.WaitingCount > maxWaiting {
			maxWaiting = candidate.loadInfo.WaitingCount
		}
		loadRate := float64(candidate.loadInfo.LoadRate)
		loadRateSum += loadRate
		loadRateSumSquares += loadRate * loadRate
	}
	plan.loadSkew = calcLoadSkewByMoments(loadRateSum, loadRateSumSquares, len(candidates))

	weights := s.service.openAIWSSchedulerWeightsForRequest(ctx)
	cacheWeight := schedulerCachePlacementWeight(weights.CacheHitRate, candidates, req.StickyAccountID, req.StickyPreviousAccountID)
	plan.ttftPreferenceWeight = weights.TTFT
	upstreamCostFactors := map[int64]float64(nil)
	if req.UseUpstreamTokenCost && weights.UpstreamCost > 0 {
		accounts := make([]*Account, 0, len(candidates))
		for _, candidate := range candidates {
			accounts = append(accounts, candidate.account)
		}
		upstreamCostFactors = openAIUpstreamCostFactors(accounts, now, s.service.openAIOAuthSchedulingRateMultiplier(ctx))
		for _, factor := range upstreamCostFactors {
			if factor != openAIUpstreamCostNeutralFactor {
				plan.includeOverflowFallback = true
				break
			}
		}
	}

	// Reset 因子（use-it-or-lose-it）：优先读取 Codex 5h 重置时间，回退到会话窗口。
	// 剩余时间越短 → 因子越接近 1（越早重置越优先用尽）。无活跃窗口的账号因子为 0。
	// 仅在 weights.Reset > 0 时计算，默认关闭不影响原有行为。
	minResetRemaining, maxResetRemaining := 0.0, 0.0
	hasResetSample := false
	if weights.Reset > 0 {
		for _, candidate := range candidates {
			end, ok := openAISchedulingResetWindowEnd(candidate.account, now)
			if !ok {
				continue
			}
			remaining := end.Sub(now).Seconds()
			if !hasResetSample {
				minResetRemaining, maxResetRemaining = remaining, remaining
				hasResetSample = true
				continue
			}
			if remaining < minResetRemaining {
				minResetRemaining = remaining
			}
			if remaining > maxResetRemaining {
				maxResetRemaining = remaining
			}
		}
	}

	if req.StickyWeighted {
		escapeCfg := s.service.openAIStickyEscapeConfig()
		for i := range candidates {
			item := &candidates[i]
			previousMatch := req.PreviousResponseCanMove && req.StickyPreviousAccountID > 0 && item.account.ID == req.StickyPreviousAccountID
			sessionMatch := req.StickyAccountID > 0 && item.account.ID == req.StickyAccountID
			if item.excluded || item.slowDeprioritized || item.stickyTTFTFallback || (!previousMatch && !sessionMatch) {
				continue
			}
			if reason, errorRate, ttft, shouldEscape := s.shouldEscapeStickyAccount(item.account.ID, openAIAccountHealthModel(item.account, req), escapeCfg); shouldEscape {
				slog.Info("sticky_escape_triggered",
					"account_id", item.account.ID,
					"model", openAIAccountHealthModel(item.account, req),
					"reason", reason,
					"error_rate", errorRate,
					"ttft", ttft,
					"weighted", true,
				)
				if reason == "ttft" {
					item.stickyTTFTFallback = true
					plan.includeOverflowFallback = true
				} else {
					item.excluded = true
				}
				req.observation.recordStickyEscape(item.account.ID, reason)
			}
		}
	}

	ttftFactors := openAITTFTFactors(candidates)
	bestPrimaryScore := -math.MaxFloat64
	for i := range candidates {
		item := &candidates[i]
		priorityFactor := 1.0
		if maxPriority > minPriority {
			priorityFactor = 1 - float64(item.priority-minPriority)/float64(maxPriority-minPriority)
		}
		loadFactor := 1 - clamp01(float64(item.loadInfo.LoadRate)/100.0)
		queueFactor := 1 - clamp01(float64(item.loadInfo.WaitingCount)/float64(maxWaiting))
		errorFactor := 1 - clamp01(item.errorRate)
		ttftFactor := ttftFactors[i]
		resetFactor := 0.0
		if weights.Reset > 0 && hasResetSample {
			if end, ok := openAISchedulingResetWindowEnd(item.account, now); ok {
				if maxResetRemaining > minResetRemaining {
					resetFactor = 1 - clamp01((end.Sub(now).Seconds()-minResetRemaining)/(maxResetRemaining-minResetRemaining))
				} else {
					// 所有有窗口的账号剩余时间相同：一律给满分，让其优于无窗口账号。
					resetFactor = 1
				}
			}
		}
		quotaHeadroomFactor := 0.0
		if weights.QuotaHeadroom > 0 {
			quotaHeadroomFactor = openAIQuotaHeadroomFactor(item.account, now)
		}
		upstreamCostFactor := openAIUpstreamCostNeutralFactor
		if factor, ok := upstreamCostFactors[item.account.ID]; ok {
			upstreamCostFactor = factor
		}

		var cacheFactor float64
		item.cacheHitRate, item.cacheSampleCount, cacheFactor = s.stats.cacheHitRateForRequest(item.account.ID, openAIAccountHealthModel(item.account, req), now)
		item.cacheScore = cacheWeight * (cacheFactor - schedulerCacheNeutralFactor)
		item.primaryScore = item.cacheScore + weights.Priority*priorityFactor +
			weights.Load*loadFactor +
			weights.Queue*queueFactor +
			weights.ErrorRate*errorFactor +
			weights.Reset*resetFactor +
			weights.QuotaHeadroom*quotaHeadroomFactor +
			weights.UpstreamCost*(upstreamCostFactor-openAIUpstreamCostNeutralFactor)
		item.baseScore = item.primaryScore + weights.TTFT*ttftFactor
		item.score = item.baseScore
		if !item.excluded && item.primaryScore > bestPrimaryScore {
			bestPrimaryScore = item.primaryScore
		}
	}
	if req.StickyWeighted {
		for i := range candidates {
			item := &candidates[i]
			if item.excluded || item.stickyTTFTFallback {
				continue
			}
			previousMatch := req.PreviousResponseCanMove && req.StickyPreviousAccountID > 0 && item.account.ID == req.StickyPreviousAccountID
			sessionMatch := req.StickyAccountID > 0 && item.account.ID == req.StickyAccountID
			if !previousMatch && !sessionMatch {
				continue
			}
			if !openAIWeightedStickyWithinScoreGap(item.primaryScore, bestPrimaryScore) {
				slog.Debug("weighted_sticky_score_gap_exceeded",
					"account_id", item.account.ID,
					"primary_score", item.primaryScore,
					"best_primary_score", bestPrimaryScore,
					"max_gap_ratio", openAIWeightedStickyMaxScoreGapRatio,
				)
				req.observation.recordCandidateReason(item.account.ID, "score_gap")
				continue
			}
			if previousMatch {
				item.primaryScore += weights.Previous
				item.score += weights.Previous
			}
			if sessionMatch {
				item.primaryScore += weights.SessionSticky
				item.score += weights.SessionSticky
			}
		}
	}
	req.observation.captureCandidates(candidates)
	plan.candidates = candidates

	plan.topK = s.service.openAIWSLBTopKForRequest(ctx)
	if plan.topK > len(candidates) {
		plan.topK = len(candidates)
	}
	if plan.topK <= 0 {
		plan.topK = 1
	}

	plan.selectionOrder = s.buildOpenAISelectionOrder(req, plan)
	return plan
}

func (s *defaultOpenAIAccountScheduler) buildOpenAISelectionOrder(
	req OpenAIAccountScheduleRequest,
	plan openAIAccountLoadPlan,
) []openAIAccountCandidateScore {
	selectableCandidates := func(pool []openAIAccountCandidateScore) []openAIAccountCandidateScore {
		selectable := make([]openAIAccountCandidateScore, 0, len(pool))
		for _, candidate := range pool {
			if !candidate.excluded && (req.allowStickyTTFTFallback || !candidate.stickyTTFTFallback) {
				selectable = append(selectable, candidate)
			}
		}
		return selectable
	}
	rankSelectionPool := func(pool []openAIAccountCandidateScore) []openAIAccountCandidateScore {
		pool = selectableCandidates(pool)
		if len(pool) == 0 || plan.topK <= 0 {
			return nil
		}
		groupTopK := plan.topK
		if groupTopK > len(pool) {
			groupTopK = len(pool)
		}
		// Every preset applies its non-TTFT policy first. TTFT can break an exact
		// primary-score tie and then biases the probabilistic draw inside Top-K.
		ranked := selectTopKOpenAIPrimaryCandidates(pool, groupTopK)
		primary := buildOpenAIWeightedSelectionOrderWithTTFTBias(ranked, req, plan.ttftPreferenceWeight)
		if !plan.includeOverflowFallback || groupTopK >= len(pool) {
			return primary
		}

		selected := make(map[int64]struct{}, len(primary))
		for _, candidate := range primary {
			selected[candidate.account.ID] = struct{}{}
		}
		overflow := make([]openAIAccountCandidateScore, 0, len(pool)-len(primary))
		for _, candidate := range pool {
			if _, ok := selected[candidate.account.ID]; !ok {
				overflow = append(overflow, candidate)
			}
		}
		sort.Slice(overflow, func(i, j int) bool {
			return isOpenAIAccountCandidatePrimaryBetter(overflow[i], overflow[j])
		})
		return append(primary, overflow...)
	}
	buildSelectionOrder := func(pool []openAIAccountCandidateScore) []openAIAccountCandidateScore {
		var healthy, slow, stickyTTFTFallback []openAIAccountCandidateScore
		var recovery []openAIAccountCandidateScore
		for _, candidate := range pool {
			if candidate.healthRecoveryProbe {
				candidate.excluded = false
				recovery = append(recovery, candidate)
			}
		}
		for _, candidate := range selectableCandidates(pool) {
			if candidate.stickyTTFTFallback {
				stickyTTFTFallback = append(stickyTTFTFallback, candidate)
			} else if candidate.slowDeprioritized {
				slow = append(slow, candidate)
			} else {
				healthy = append(healthy, candidate)
			}
		}
		// Each health tier runs its own TopK. A low-cost slow account cannot
		// displace a healthy account before the latter gets a chance to acquire.
		order := rankSelectionPool(healthy)
		fallback := rankSelectionPool(slow)
		if len(order) > 0 {
			for _, candidate := range fallback {
				if candidate.slowProbeDue {
					candidate.slowRecoveryProbe = true
					order = append([]openAIAccountCandidateScore{candidate}, order...)
					break
				}
			}
		}
		order = append(order, fallback...)
		// Admit one due recovery trial ahead of ordinary placement. Claim its
		// interval only after the normal availability and concurrency checks.
		if recovery = rankSelectionPool(recovery); len(recovery) > 0 {
			order = append([]openAIAccountCandidateScore{recovery[0]}, order...)
		}
		// A slow sticky account remains usable when alternatives cannot acquire
		// a slot. Keep it after all alternatives, including those outside TopK,
		// and run it through the normal eligibility, DB and concurrency checks.
		return append(order, rankSelectionPool(stickyTTFTFallback)...)
	}

	if req.RequireCompact {
		supported := make([]openAIAccountCandidateScore, 0, len(plan.candidates))
		unknown := make([]openAIAccountCandidateScore, 0, len(plan.candidates))
		for _, candidate := range plan.candidates {
			switch openAICompactSupportTier(candidate.account) {
			case 2:
				supported = append(supported, candidate)
			case 1:
				unknown = append(unknown, candidate)
			}
		}
		selectionOrder := make([]openAIAccountCandidateScore, 0, len(plan.allCandidates))
		selectionOrder = append(selectionOrder, buildSelectionOrder(supported)...)
		selectionOrder = append(selectionOrder, buildSelectionOrder(unknown)...)
		if len(plan.staleSnapshotCompactRetry) > 0 && s.service.schedulerSnapshot != nil {
			selectionOrder = append(selectionOrder, sortOpenAICompactRetryCandidates(selectableCandidates(plan.staleSnapshotCompactRetry))...)
		}
		return selectionOrder
	}

	return buildSelectionOrder(plan.candidates)
}

func sortOpenAICompactRetryCandidates(pool []openAIAccountCandidateScore) []openAIAccountCandidateScore {
	if len(pool) == 0 {
		return nil
	}
	ordered := append([]openAIAccountCandidateScore(nil), pool...)
	sort.SliceStable(ordered, func(i, j int) bool {
		a, b := ordered[i], ordered[j]
		if a.account.Priority != b.account.Priority {
			return a.account.Priority < b.account.Priority
		}
		if a.loadInfo.LoadRate != b.loadInfo.LoadRate {
			return a.loadInfo.LoadRate < b.loadInfo.LoadRate
		}
		if a.loadInfo.WaitingCount != b.loadInfo.WaitingCount {
			return a.loadInfo.WaitingCount < b.loadInfo.WaitingCount
		}
		switch {
		case a.account.LastUsedAt == nil && b.account.LastUsedAt != nil:
			return true
		case a.account.LastUsedAt != nil && b.account.LastUsedAt == nil:
			return false
		case a.account.LastUsedAt == nil && b.account.LastUsedAt == nil:
			return false
		default:
			return a.account.LastUsedAt.Before(*b.account.LastUsedAt)
		}
	})
	return ordered
}

func (s *defaultOpenAIAccountScheduler) tryAcquireOpenAISelectionOrder(
	ctx context.Context,
	req OpenAIAccountScheduleRequest,
	selectionOrder []openAIAccountCandidateScore,
) (*AccountSelectionResult, bool, error) {
	budget := newOpenAISelectionProbeBudget()
	budget.enableLimit()
	return s.tryAcquireOpenAISelectionOrderWithBudget(ctx, req, selectionOrder, budget)
}

func (s *defaultOpenAIAccountScheduler) tryAcquireOpenAISelectionOrderWithBudget(
	ctx context.Context,
	req OpenAIAccountScheduleRequest,
	selectionOrder []openAIAccountCandidateScore,
	budget *openAISelectionProbeBudget,
) (*AccountSelectionResult, bool, error) {
	compactBlocked := false
	release := func(result *AcquireResult) {
		if result != nil && result.ReleaseFunc != nil {
			result.ReleaseFunc()
		}
	}
	for i := 0; i < len(selectionOrder); i++ {
		candidate := selectionOrder[i]
		if candidate.account == nil {
			continue
		}
		if candidate.loadKnown && candidate.account.Concurrency > 0 &&
			candidate.loadInfo.CurrentConcurrency >= candidate.account.Concurrency {
			continue
		}

		result, attempted, acquireErr := s.tryAcquireOpenAIAccountSlot(ctx, candidate.account.ID, candidate.account.Concurrency, budget)
		if !attempted {
			break
		}
		if acquireErr != nil {
			return nil, compactBlocked, acquireErr
		}
		if result == nil || !result.Acquired {
			continue
		}

		fresh := s.service.resolveFreshSchedulableOpenAIAccount(ctx, candidate.account, req.Platform, req.RequestedModel, false, req.RequiredCapability)
		if fresh == nil || !s.isAccountTransportCompatible(fresh, req.RequiredTransport) || !s.isAccountRequestCompatible(ctx, fresh, req) {
			release(result)
			continue
		}
		if !s.consumeOpenAISelectionDBRecheck(budget) {
			release(result)
			break
		}
		fresh = s.service.recheckSelectedOpenAIAccountFromDB(ctx, fresh, req.GroupID, req.Platform, req.RequestedModel, false, req.RequiredCapability)
		if fresh == nil || !s.isAccountTransportCompatible(fresh, req.RequiredTransport) || !s.isAccountRequestCompatible(ctx, fresh, req) {
			release(result)
			continue
		}
		if req.RequireCompact && openAICompactSupportTier(fresh) == 0 {
			compactBlocked = true
			release(result)
			continue
		}

		if fresh.Concurrency != candidate.account.Concurrency {
			release(result)
			result, attempted, acquireErr = s.tryAcquireOpenAIAccountSlot(ctx, fresh.ID, fresh.Concurrency, budget)
			if !attempted {
				continue
			}
			if acquireErr != nil {
				return nil, compactBlocked, acquireErr
			}
			if result == nil || !result.Acquired {
				continue
			}
		}
		if candidate.healthRecoveryProbe {
			stat := s.stats.modelStat(fresh.ID, openAIAccountHealthModel(fresh, req))
			if stat == nil || !stat.claimHealthRecovery(time.Now()) {
				release(result)
				continue
			}
			if req.observation != nil {
				for i := range req.observation.candidates {
					if req.observation.candidates[i].AccountID == fresh.ID {
						req.observation.candidates[i].Reason = "health_recovery_probe"
					}
				}
			}
		}
		if candidate.slowRecoveryProbe {
			health := s.slowAccountHealth(fresh, req)
			if health != nil && !health.claimProbe(s.service.openAISlowAccountThreshold(), time.Now()) {
				release(result)
				continue
			}
			if req.observation != nil {
				for i := range req.observation.candidates {
					if req.observation.candidates[i].AccountID == fresh.ID {
						req.observation.candidates[i].Reason = "slow_first_output_recovery_probe"
					}
				}
			}
		}
		if req.SessionHash != "" && !req.PreserveStickyBinding {
			_ = s.service.bindOpenAIStickySessionDuringSelection(ctx, req.GroupID, req.SessionHash, fresh.ID)
		}
		return attachSelectionProfitGate(ctx, &AccountSelectionResult{
			Account:     fresh,
			Acquired:    true,
			ReleaseFunc: result.ReleaseFunc,
		}), compactBlocked, nil
	}
	return nil, compactBlocked, nil
}

func (s *defaultOpenAIAccountScheduler) tryAcquireOpenAIAccountSlot(
	ctx context.Context,
	accountID int64,
	maxConcurrency int,
	budget *openAISelectionProbeBudget,
) (*AcquireResult, bool, error) {
	if s.service.concurrencyService != nil && maxConcurrency > 0 && !budget.recordAcquire(accountID) {
		return nil, false, nil
	}
	result, err := s.service.tryAcquireAccountSlot(ctx, accountID, maxConcurrency)
	return result, true, err
}

func (s *defaultOpenAIAccountScheduler) consumeOpenAISelectionDBRecheck(budget *openAISelectionProbeBudget) bool {
	if s.service.schedulerSnapshot == nil || s.service.accountRepo == nil {
		return true
	}
	return budget.recordRecheck()
}

func (s *defaultOpenAIAccountScheduler) tryFallbackToWeightedSticky(
	ctx context.Context,
	req OpenAIAccountScheduleRequest,
) (*AccountSelectionResult, error) {
	if !req.StickyWeighted {
		return nil, nil
	}
	escapeCfg := s.service.openAIStickyEscapeConfig()
	for _, accountID := range []int64{req.StickyPreviousAccountID, req.StickyAccountID} {
		if accountID <= 0 {
			continue
		}
		if req.ExcludedIDs != nil {
			if _, excluded := req.ExcludedIDs[accountID]; excluded {
				continue
			}
		}
		account, err := s.service.getSchedulableAccount(ctx, accountID)
		if err != nil || account == nil {
			continue
		}
		// composite pool denied 平台：weighted sticky 回落同样不得回到被暂时
		// 排除的平台（不 delete，仅跳过）。
		if compositePoolPlatformDenied(ctx, account.Platform) {
			continue
		}
		if slow, _ := s.slowAccountStatus(account, req); slow {
			continue
		}
		if !s.isAccountRequestCompatible(ctx, account, req) || !s.isAccountTransportCompatible(account, req.RequiredTransport) {
			continue
		}
		account = s.service.recheckSelectedOpenAIAccountFromDB(ctx, account, req.GroupID, req.Platform, req.RequestedModel, req.RequireCompact, req.RequiredCapability)
		if account == nil {
			if accountID == req.StickyAccountID && strings.TrimSpace(req.SessionHash) != "" {
				_ = s.service.deleteStickySessionAccountID(ctx, req.GroupID, req.SessionHash)
			}
			continue
		}
		if !s.service.openAIAccountMatchesSchedulingGroup(account, req.GroupID) {
			if accountID == req.StickyAccountID && strings.TrimSpace(req.SessionHash) != "" {
				_ = s.service.deleteStickySessionAccountID(ctx, req.GroupID, req.SessionHash)
			}
			continue
		}
		if !s.isAccountRequestCompatible(ctx, account, req) || !s.isAccountTransportCompatible(account, req.RequiredTransport) {
			continue
		}
		if req.RequireCompact && openAICompactSupportTier(account) == 0 {
			continue
		}
		if reason, errorRate, ttft, shouldEscape := s.shouldEscapeStickyAccount(accountID, openAIAccountHealthModel(account, req), escapeCfg); shouldEscape {
			slog.Info("sticky_escape_triggered",
				"account_id", accountID,
				"model", openAIAccountHealthModel(account, req),
				"reason", reason,
				"error_rate", errorRate,
				"ttft", ttft,
				"weighted", true,
				"fallback", true,
			)
			continue
		}
		// Keep weighted sticky fallback subject to the same free-tier gate as the
		// normal and sticky selection paths. Otherwise an over-quota free account
		// could be reintroduced after the primary candidate pass.
		if len(s.filterGrokFreeQuotaAccounts(ctx, []Account{*account})) == 0 {
			continue
		}
		upstreamModel := canonicalOpenAIAccountSchedulingModel(account, req.RequestedModel)
		now := time.Now()
		if isGrokTeamModelRateLimited(account, upstreamModel, now) ||
			isGrokModelQuotaBlocked(account.ID, upstreamModel, now) {
			continue
		}
		result, acquireErr := s.service.tryAcquireAccountSlot(ctx, account.ID, account.Concurrency)
		if acquireErr != nil {
			return nil, acquireErr
		}
		if result != nil && result.Acquired {
			if req.SessionHash != "" && !req.PreserveStickyBinding {
				_ = s.service.bindOpenAIStickySessionDuringSelection(ctx, req.GroupID, req.SessionHash, account.ID)
			}
			return attachSelectionProfitGate(ctx, &AccountSelectionResult{
				Account:     account,
				Acquired:    true,
				ReleaseFunc: result.ReleaseFunc,
			}), nil
		}
		if s.service.concurrencyService != nil {
			if escapeCfg.enabled && result != nil && !result.Acquired {
				errorRate, ttft, _ := s.stats.snapshotForRequest(accountID, openAIAccountHealthModel(account, req))
				slog.Info("sticky_escape_triggered",
					"account_id", accountID,
					"reason", "concurrency_full",
					"error_rate", errorRate,
					"ttft", ttft,
					"weighted", true,
					"fallback", true,
				)
				continue
			}
			cfg := s.service.schedulingConfig()
			return attachSelectionProfitGate(ctx, &AccountSelectionResult{
				Account: account,
				WaitPlan: &AccountWaitPlan{
					AccountID:      account.ID,
					MaxConcurrency: account.Concurrency,
					Timeout:        cfg.StickySessionWaitTimeout,
					MaxWaiting:     cfg.StickySessionMaxWaiting,
				},
			}), nil
		}
	}
	return nil, nil
}

// openAISelectionFilterStats counts why candidates were dropped by the
// selectByLoadBalance initial filter. Historically these exclusions were
// silent (debug logs at best), so a "no available accounts" failure with
// excluded_account_count=0 was undiagnosable from the error alone (#4599).
// The reasons map is lazily allocated: on the happy path (nothing filtered
// out, or an account is eventually selected) no extra allocation happens.
type openAISelectionFilterStats struct {
	pool    int
	reasons map[string]int
	// modelRateLimitReasons breaks the aggregated model_rate_limited count down
	// by the persisted model-cooldown reason. It is diagnostics-only.
	modelRateLimitReasons map[string]int
}

func (s *openAISelectionFilterStats) exclude(reason string) {
	if s.reasons == nil {
		s.reasons = make(map[string]int, 4)
	}
	s.reasons[reason]++
}

// excludeModelRateLimited attributes an account excluded as model_rate_limited
// to the reason persisted with its (account, model) cooldown. nil accounts and
// unknown/legacy reasons fall back to "other" so keys stay bounded.
func (s *openAISelectionFilterStats) excludeModelRateLimited(ctx context.Context, account *Account, requestedModel string) {
	reason := modelRateLimitDiagnosticOtherReason
	if account != nil {
		if diagnostic, ok := account.activeModelRateLimitDiagnostic(ctx, requestedModel); ok {
			reason = diagnostic.Reason
		}
	}
	if s.modelRateLimitReasons == nil {
		s.modelRateLimitReasons = make(map[string]int, 4)
	}
	s.modelRateLimitReasons[reason]++
}

// summary renders deterministic exclusion statistics for scheduling error
// messages, e.g. "pool=3, filtered: model_not_supported=2 quota_auto_pause_7d=1".
// Reasons are sorted lexicographically so the output is stable for tests and
// log aggregation. extra, when non-empty, is appended as a trailing marker.
func (s openAISelectionFilterStats) summary(extra string) string {
	var b strings.Builder
	_, _ = b.WriteString("pool=")
	_, _ = b.WriteString(strconv.Itoa(s.pool))
	if len(s.reasons) > 0 {
		reasons := make([]string, 0, len(s.reasons))
		for reason := range s.reasons {
			reasons = append(reasons, reason)
		}
		sort.Strings(reasons)
		_, _ = b.WriteString(", filtered:")
		for _, reason := range reasons {
			_, _ = b.WriteString(" ")
			_, _ = b.WriteString(reason)
			_, _ = b.WriteString("=")
			_, _ = b.WriteString(strconv.Itoa(s.reasons[reason]))
		}
	}
	// Keep the aggregate model_rate_limited=<n> token intact for the handler
	// regex; the breakdown only adds attributed detail.
	if reasons := formatSelectionFailureReasonCounts(s.modelRateLimitReasons); reasons != "" {
		_, _ = b.WriteString(", model_rate_limited_reasons=")
		_, _ = b.WriteString(reasons)
	}
	if extra != "" {
		_, _ = b.WriteString(", ")
		_, _ = b.WriteString(extra)
	}
	return b.String()
}

func (s *defaultOpenAIAccountScheduler) selectByLoadBalance(
	ctx context.Context,
	req OpenAIAccountScheduleRequest,
) (*AccountSelectionResult, int, int, float64, error) {
	budget := newOpenAISelectionProbeBudget()
	accounts, err := s.service.listSchedulableAccounts(ctx, req.GroupID, req.Platform)
	if err != nil {
		return nil, 0, 0, 0, err
	}
	if len(accounts) == 0 {
		return nil, 0, 0, 0, noAvailableOpenAISelectionError(req.RequestedModel, false, openAISelectionFilterStats{}, "")
	}
	// Local free-tier soft gate on the Grok scheduling path only (not admin probe).
	accounts = s.filterGrokFreeQuotaAccounts(ctx, accounts)
	if len(accounts) == 0 {
		return nil, 0, 0, 0, noAvailableOpenAISelectionError(req.RequestedModel, false, openAISelectionFilterStats{}, "grok_free_quota_soft_gate")
	}
	// Team+model rate-limit cool: siblings of a 429'd team skip the hot model.
	if req.Platform == PlatformGrok {
		now := time.Now()
		filtered := filterGrokTeamModelRateLimitedAccounts(accounts, req.RequestedModel, now)
		if len(filtered) == 0 && len(accounts) > 0 {
			return nil, 0, 0, 0, noAvailableOpenAISelectionError(req.RequestedModel, false, openAISelectionFilterStats{}, "grok_team_model_rate_limit")
		}
		if filtered != nil {
			accounts = filtered
		}
		// Per-account model free-usage soft-block (other models stay eligible).
		modelFiltered := filterGrokModelQuotaBlockedAccounts(accounts, req.RequestedModel, now)
		if len(modelFiltered) == 0 && len(accounts) > 0 {
			return nil, 0, 0, 0, noAvailableOpenAISelectionError(req.RequestedModel, false, openAISelectionFilterStats{}, "grok_model_quota_block")
		}
		accounts = modelFiltered
	}

	filterStats := openAISelectionFilterStats{pool: len(accounts)}
	filtered := make([]*Account, 0, len(accounts))
	loadReq := make([]AccountWithConcurrency, 0, len(accounts))
	for i := range accounts {
		account := &accounts[i]
		if req.ExcludedIDs != nil {
			if _, excluded := req.ExcludedIDs[account.ID]; excluded {
				filterStats.exclude("excluded")
				continue
			}
		}
		if !account.IsSchedulable() {
			filterStats.exclude("not_schedulable")
			continue
		}
		if !openAISchedulingPlatformMatchesAccount(ctx, account, req.Platform) || !account.IsOpenAICompatible() {
			filterStats.exclude("platform_mismatch")
			continue
		}
		if s.service.isOpenAIAccountRequestRuntimeBlocked(account, req.RequestedModel, req.RequireCompact) {
			filterStats.exclude("runtime_blocked")
			continue
		}
		// require_privacy_set is a group-scoped eligibility gate. Do not mutate the
		// shared account: another group may intentionally allow accounts whose
		// upstream privacy setting has not been confirmed.
		// Select already resolved the group requirement into req.
		if req.RequirePrivacySet && !account.IsPrivacySet() {
			filterStats.exclude("privacy_not_set")
			continue
		}
		if compatible, reason := s.isAccountRequestCompatibleReason(ctx, account, req); !compatible {
			filterStats.exclude(reason)
			continue
		}
		if !s.isAccountTransportCompatible(account, req.RequiredTransport) {
			filterStats.exclude("transport_incompatible")
			continue
		}
		filtered = append(filtered, account)
		loadReq = append(loadReq, AccountWithConcurrency{
			ID:             account.ID,
			MaxConcurrency: account.EffectiveLoadFactor(),
		})
	}
	if len(filtered) == 0 {
		return nil, 0, 0, 0, noAvailableOpenAISelectionError(req.RequestedModel, false, filterStats, "")
	}

	loadMap := map[int64]*AccountLoadInfo{}
	if s.service.concurrencyService != nil {
		if batchLoad, loadErr := s.service.concurrencyService.GetAccountsLoadBatch(ctx, loadReq); loadErr == nil {
			loadMap = batchLoad
		}
	}

	if req.SubscriptionPriority {
		subscriptionAccounts, regularAccounts := partitionOpenAIChatGPTSubscriptionAccounts(filtered)
		if len(subscriptionAccounts) > 0 {
			attempt := s.trySelectByLoadBalancePool(ctx, req, subscriptionAccounts, loadMap, budget)
			if attempt.err != nil && (!attempt.noCompactCandidates || len(regularAccounts) <= 0) {
				return nil, attempt.candidateCount, attempt.topK, attempt.loadSkew, attempt.err
			}
			if attempt.result != nil {
				return attempt.result, attempt.candidateCount, attempt.topK, attempt.loadSkew, nil
			}
			if len(regularAccounts) > 0 {
				regularAttempt := s.trySelectByLoadBalancePool(ctx, req, regularAccounts, loadMap, budget)
				if regularAttempt.err != nil && !regularAttempt.noCompactCandidates {
					return nil, regularAttempt.candidateCount, regularAttempt.topK, regularAttempt.loadSkew, regularAttempt.err
				}
				if regularAttempt.result != nil {
					return regularAttempt.result, regularAttempt.candidateCount, regularAttempt.topK, regularAttempt.loadSkew, nil
				}
				var result *AccountSelectionResult
				candidateCount, topK, loadSkew := regularAttempt.candidateCount, regularAttempt.topK, regularAttempt.loadSkew
				fallbackErr := regularAttempt.err
				if regularAttempt.err == nil {
					result, candidateCount, topK, loadSkew, fallbackErr = s.finishLoadBalanceSelectionFallback(ctx, req, regularAttempt, budget, filterStats)
					if fallbackErr == nil && result != nil {
						return result, candidateCount, topK, loadSkew, nil
					}
				}
				// 常规池既无法获取也无法排队（含仅剩不支持 compact 的候选）时，
				// 回退到订阅池的等待计划：busy-but-waitable 的订阅账号不应因常规池存在
				// 而被丢弃，否则开启订阅优先反而让本可排队成功的请求硬失败。
				subResult, subCandidateCount, subTopK, subLoadSkew, subErr := s.finishLoadBalanceSelectionFallback(ctx, req, attempt, budget, filterStats)
				if subErr == nil && subResult != nil {
					return subResult, subCandidateCount, subTopK, subLoadSkew, nil
				}
				return result, candidateCount, topK, loadSkew, fallbackErr
			}
			return s.finishLoadBalanceSelectionFallback(ctx, req, attempt, budget, filterStats)
		}
	}

	attempt := s.trySelectByLoadBalancePool(ctx, req, filtered, loadMap, budget)
	if attempt.err != nil {
		return nil, attempt.candidateCount, attempt.topK, attempt.loadSkew, attempt.err
	}
	if attempt.result != nil {
		return attempt.result, attempt.candidateCount, attempt.topK, attempt.loadSkew, nil
	}
	return s.finishLoadBalanceSelectionFallback(ctx, req, attempt, budget, filterStats)
}

func partitionOpenAIChatGPTSubscriptionAccounts(accounts []*Account) ([]*Account, []*Account) {
	subscriptionAccounts := make([]*Account, 0, len(accounts))
	regularAccounts := make([]*Account, 0, len(accounts))
	for _, account := range accounts {
		if account != nil && account.IsOpenAIChatGPTSubscription() {
			subscriptionAccounts = append(subscriptionAccounts, account)
			continue
		}
		regularAccounts = append(regularAccounts, account)
	}
	return subscriptionAccounts, regularAccounts
}

func (s *defaultOpenAIAccountScheduler) trySelectByLoadBalancePool(
	ctx context.Context,
	req OpenAIAccountScheduleRequest,
	filtered []*Account,
	loadMap map[int64]*AccountLoadInfo,
	budget *openAISelectionProbeBudget,
) openAIAccountLoadSelectionAttempt {
	plan := s.buildOpenAIAccountLoadPlan(ctx, req, filtered, loadMap)
	if openAICostOverflowExpanded(req, plan) {
		budget.enableLimit()
	}
	attempt := openAIAccountLoadSelectionAttempt{
		selectionOrder: plan.selectionOrder,
		candidateCount: plan.candidateCount,
		topK:           plan.topK,
		loadSkew:       plan.loadSkew,
	}
	if req.RequireCompact && len(plan.candidates) == 0 && len(plan.staleSnapshotCompactRetry) == 0 {
		attempt.noCompactCandidates = true
		attempt.err = ErrNoAvailableCompactAccounts
		return attempt
	}
	if req.RequireCompact && len(attempt.selectionOrder) == 0 && s.service.schedulerSnapshot == nil {
		attempt.noCompactCandidates = true
		attempt.err = ErrNoAvailableCompactAccounts
		return attempt
	}
	if len(attempt.selectionOrder) == 0 {
		attempt.compactBlocked = req.RequireCompact && len(plan.allCandidates) > 0
		return attempt
	}

	result, compactBlocked, acquireErr := s.tryAcquireOpenAISelectionOrderWithBudget(ctx, req, attempt.selectionOrder, budget)
	attempt.compactBlocked = compactBlocked
	if acquireErr != nil {
		attempt.err = acquireErr
		return attempt
	}
	if result != nil {
		attempt.result = result
		return attempt
	}

	if s.service.concurrencyService != nil && !budget.acquireExhausted() {
		loadReq := buildOpenAIAccountLoadRequest(filtered)
		if freshLoadMap, loadErr := s.service.concurrencyService.GetAccountsLoadBatchFresh(ctx, loadReq); loadErr == nil {
			freshPlan := s.buildOpenAIAccountLoadPlan(ctx, req, filtered, freshLoadMap)
			if openAICostOverflowExpanded(req, freshPlan) {
				budget.enableLimit()
			}
			if len(freshPlan.selectionOrder) > 0 {
				freshResult, freshCompactBlocked, freshAcquireErr := s.tryAcquireOpenAISelectionOrderWithBudget(ctx, req, freshPlan.selectionOrder, budget)
				if freshAcquireErr != nil {
					attempt.err = freshAcquireErr
					return attempt
				}
				if freshResult != nil {
					attempt.result = freshResult
					attempt.selectionOrder = freshPlan.selectionOrder
					attempt.candidateCount = freshPlan.candidateCount
					attempt.topK = freshPlan.topK
					attempt.loadSkew = freshPlan.loadSkew
					return attempt
				}
				attempt.compactBlocked = attempt.compactBlocked || freshCompactBlocked
				attempt.selectionOrder = freshPlan.selectionOrder
				attempt.candidateCount = freshPlan.candidateCount
				attempt.topK = freshPlan.topK
				attempt.loadSkew = freshPlan.loadSkew
			}
		}
	}

	return attempt
}

func openAICostOverflowExpanded(req OpenAIAccountScheduleRequest, plan openAIAccountLoadPlan) bool {
	if !plan.includeOverflowFallback || plan.topK <= 0 {
		return false
	}
	if !req.RequireCompact {
		return len(plan.candidates) > plan.topK
	}
	supported, unknown := 0, 0
	for _, candidate := range plan.candidates {
		switch openAICompactSupportTier(candidate.account) {
		case 2:
			supported++
		case 1:
			unknown++
		}
	}
	return supported > plan.topK || unknown > plan.topK
}

func buildOpenAIAccountLoadRequest(accounts []*Account) []AccountWithConcurrency {
	loadReq := make([]AccountWithConcurrency, 0, len(accounts))
	for _, account := range accounts {
		if account == nil {
			continue
		}
		loadReq = append(loadReq, AccountWithConcurrency{
			ID:             account.ID,
			MaxConcurrency: account.EffectiveLoadFactor(),
		})
	}
	return loadReq
}

func (s *defaultOpenAIAccountScheduler) finishLoadBalanceSelectionFallback(
	ctx context.Context,
	req OpenAIAccountScheduleRequest,
	attempt openAIAccountLoadSelectionAttempt,
	budget *openAISelectionProbeBudget,
	filterStats openAISelectionFilterStats,
) (*AccountSelectionResult, int, int, float64, error) {
	candidateCount := attempt.candidateCount
	topK := attempt.topK
	loadSkew := attempt.loadSkew

	if len(attempt.selectionOrder) == 0 {
		return nil, candidateCount, topK, loadSkew, noAvailableOpenAISelectionError(req.RequestedModel, attempt.compactBlocked, filterStats, "selection_order_empty")
	}

	if stickyFallback, stickyErr := s.tryFallbackToWeightedSticky(ctx, req); stickyErr != nil {
		return nil, candidateCount, topK, loadSkew, stickyErr
	} else if stickyFallback != nil {
		return stickyFallback, candidateCount, topK, loadSkew, nil
	}

	cfg := s.service.schedulingConfig()
	compactBlocked := attempt.compactBlocked
	// WaitPlan.MaxConcurrency 使用 Concurrency（非 EffectiveLoadFactor），因为 WaitPlan 控制的是 Redis 实际并发槽位等待。
	passes := 1
	if budget != nil && budget.limited {
		passes = 4
	}
	for pass := 0; pass < passes; pass++ {
		wantAttempted := pass == 1 || pass == 3
		wantKnownFull := pass >= 2
		for _, candidate := range attempt.selectionOrder {
			if candidate.account == nil {
				continue
			}
			// Recovery probes are opportunistic; do not queue ahead of healthy
			// accounts when the probe cannot immediately acquire capacity.
			if candidate.slowRecoveryProbe {
				continue
			}
			if budget != nil && budget.limited {
				knownFull := candidate.loadKnown && candidate.account.Concurrency > 0 &&
					candidate.loadInfo.CurrentConcurrency >= candidate.account.Concurrency
				if budget.wasAttempted(candidate.account.ID) != wantAttempted || knownFull != wantKnownFull {
					continue
				}
			}
			fresh := s.service.resolveFreshSchedulableOpenAIAccount(ctx, candidate.account, req.Platform, req.RequestedModel, false, req.RequiredCapability)
			if fresh == nil || !s.isAccountTransportCompatible(fresh, req.RequiredTransport) || !s.isAccountRequestCompatible(ctx, fresh, req) {
				continue
			}
			if !s.consumeOpenAISelectionDBRecheck(budget) {
				return nil, candidateCount, topK, loadSkew, noAvailableOpenAISelectionError(req.RequestedModel, compactBlocked, filterStats, "selection_order_exhausted")
			}
			fresh = s.service.recheckSelectedOpenAIAccountFromDB(ctx, fresh, req.GroupID, req.Platform, req.RequestedModel, false, req.RequiredCapability)
			if fresh == nil || !s.isAccountTransportCompatible(fresh, req.RequiredTransport) || !s.isAccountRequestCompatible(ctx, fresh, req) {
				continue
			}
			if req.RequireCompact && openAICompactSupportTier(fresh) == 0 {
				compactBlocked = true
				continue
			}
			return attachSelectionProfitGate(ctx, &AccountSelectionResult{
				Account: fresh,
				WaitPlan: &AccountWaitPlan{
					AccountID:      fresh.ID,
					MaxConcurrency: fresh.Concurrency,
					Timeout:        cfg.FallbackWaitTimeout,
					MaxWaiting:     cfg.FallbackMaxWaiting,
				},
			}), candidateCount, topK, loadSkew, nil
		}
	}

	return nil, candidateCount, topK, loadSkew, noAvailableOpenAISelectionError(req.RequestedModel, compactBlocked, filterStats, "selection_order_exhausted")
}

func (s *defaultOpenAIAccountScheduler) isAccountTransportCompatible(account *Account, requiredTransport OpenAIUpstreamTransport) bool {
	if requiredTransport == OpenAIUpstreamTransportAny || requiredTransport == OpenAIUpstreamTransportHTTPSSE {
		return true
	}
	if s == nil || s.service == nil {
		return false
	}
	return s.service.isOpenAIAccountTransportCompatible(account, requiredTransport)
}

func (s *defaultOpenAIAccountScheduler) lookupShadowParentAccount(ctx context.Context, id int64) *Account {
	if s == nil || s.service == nil {
		return nil
	}
	if s.service.schedulerSnapshot != nil {
		if account, err := s.service.schedulerSnapshot.GetAccount(ctx, id); err == nil && account != nil {
			return account
		}
	}
	if s.service.accountRepo == nil {
		return nil
	}
	account, _ := s.service.accountRepo.GetByID(ctx, id)
	return account
}

func (s *defaultOpenAIAccountScheduler) isAccountRequestCompatible(ctx context.Context, account *Account, req OpenAIAccountScheduleRequest) bool {
	compatible, _ := s.isAccountRequestCompatibleReason(ctx, account, req)
	return compatible
}

// isAccountRequestCompatibleReason reports whether the account can serve the
// request, and when it cannot, names the veto point. The reason feeds
// openAISelectionFilterStats so that "no available accounts" errors state why
// each candidate was dropped instead of failing silently (#4599).
func (s *defaultOpenAIAccountScheduler) isAccountRequestCompatibleReason(ctx context.Context, account *Account, req OpenAIAccountScheduleRequest) (bool, string) {
	if account == nil {
		return false, "account_nil"
	}
	if !accountAllowedByGroupOAuthOnlyFilter(ctx, account) {
		return false, "oauth_only"
	}
	if source, ok := CompositeRouteSourceFromContext(ctx); ok && source == CompositeRouteSourceAccount {
		if publicModel, modelOK := RequestedPublicModelFromContext(ctx); modelOK && !CompositeAccountMeetsClaimTier(ctx, account, publicModel) {
			return false, "account_model_not_owned"
		}
	}
	if req.RequirePrivacySet && !account.IsPrivacySet() {
		return false, "privacy_not_set"
	}
	// composite account_pool：候选池 immutable，粘性/previous_response_id/抢槽后
	// 复检都必须重新校验池成员资格，防止池外账号经复检路径混入（池塌缩）。
	if openAICompositePoolActive(ctx) && !openAICompositePoolAllowsAccount(ctx, account) {
		return false, "platform_mismatch"
	}
	modelCtx := withAccountSchedulingModel(ctx, account, openAIAccountHealthModel(account, req))
	if account.isModelRateLimitedWithContext(modelCtx, req.RequestedModel) {
		return false, "model_rate_limited"
	}
	if s != nil && s.service != nil && s.service.isOpenAIAccountRequestRuntimeBlocked(account, req.RequestedModel, req.RequireCompact) {
		return false, "runtime_blocked"
	}
	if s != nil && s.service != nil && s.service.isOpenAIProxyStreamQuarantined(ctx, account) {
		return false, "proxy_stream_quarantined"
	}
	// Quota auto-pause must be evaluated during the initial filter too. Without it the
	// TopK candidate pool can be filled with paused accounts and the later fresh/DB
	// rechecks won't reach healthy accounts that fell outside TopK — manifesting as
	// "no available accounts" even though healthy ones exist.
	if paused, decision := shouldAutoPauseOpenAIAccountByQuota(ctx, account); paused {
		if decision.reason != "" {
			return false, decision.reason
		}
		reason := "quota_auto_pause"
		if decision.window != "" {
			reason += "_" + decision.window
		}
		return false, reason
	}
	// 母账号健康联动：影子账号的凭据来自母账号，母账号不可调度时影子也不应被选中。
	// Parent-health gate: shadow borrows the parent's credentials; an unschedulable
	// parent must block the shadow across all scheduler paths.
	if !parentHealthyForShadow(account, func(id int64) *Account {
		return s.lookupShadowParentAccount(ctx, id)
	}) {
		return false, "shadow_parent_unhealthy"
	}
	if req.RequestedModel != "" && !openAISchedulingModelSupported(ctx, account, req.RequestedModel, req.RequireCompact) {
		return false, "model_not_supported"
	}
	if req.GroupID != nil && s != nil && s.service != nil &&
		s.service.needsUpstreamChannelRestrictionCheck(ctx, req.GroupID) &&
		s.service.isUpstreamModelRestrictedByChannel(ctx, *req.GroupID, account, req.RequestedModel, req.RequireCompact) {
		return false, "channel_upstream_restricted"
	}
	if !accountSupportsOpenAICapabilities(account, req.RequiredCapability, req.RequiredImageCapability) {
		return false, "capability_mismatch"
	}
	var schedSvc *OpenAIGatewayService
	var schedChannelSvc *ChannelService
	if s != nil && s.service != nil {
		schedSvc = s.service
		schedChannelSvc = s.service.channelService
	}
	if req.RequiredCapability == OpenAIEndpointCapabilityCodexVideoRead {
		if reason := openAIVideoReadAccountBridgeVetoReason(ctx, schedSvc, req.GroupID, account); reason != "" {
			return false, reason
		}
		if isOpenAIVideoReadModelUnsupportedForAccount(ctx, schedChannelSvc, req.GroupID, account, req.RequestedModel) {
			return false, "video_read_spark_unsupported"
		}
	}
	if vetoed, reason := openAIImageSizeVetoReason(ctx, account); vetoed {
		return false, reason
	}
	// 分组利润控制：不合格账号在候选过滤与抢槽后终检阶段即被排除，
	// 排序/评分/粘性/熔断只在合格账号之间工作；named reason 进入 filter stats。
	if vetoed, reason := openAIProfitControlVetoReason(ctx, account); vetoed {
		return false, reason
	}
	return true, ""
}

func (s *defaultOpenAIAccountScheduler) ReportResult(accountID int64, model string, success bool, firstTokenMs *int) {
	if s == nil || s.stats == nil {
		return
	}
	s.stats.reportTraffic(accountID, model, success, firstTokenMs)
}

func (s *defaultOpenAIAccountScheduler) ReportSwitch() {
	if s == nil {
		return
	}
	s.metrics.recordSwitch()
}

func (s *defaultOpenAIAccountScheduler) SnapshotMetrics() OpenAIAccountSchedulerMetricsSnapshot {
	if s == nil {
		return OpenAIAccountSchedulerMetricsSnapshot{}
	}

	selectTotal := s.metrics.selectTotal.Load()
	prevHit := s.metrics.stickyPreviousHitTotal.Load()
	sessionHit := s.metrics.stickySessionHitTotal.Load()
	stickyHit := s.metrics.stickyHitTotal.Load()
	switchTotal := s.metrics.accountSwitchTotal.Load()
	latencyTotal := s.metrics.latencyMsTotal.Load()
	loadSkewTotal := s.metrics.loadSkewMilliTotal.Load()

	snapshot := OpenAIAccountSchedulerMetricsSnapshot{
		SelectTotal:              selectTotal,
		StickyPreviousHitTotal:   prevHit,
		StickySessionHitTotal:    sessionHit,
		LoadBalanceSelectTotal:   s.metrics.loadBalanceSelectTotal.Load(),
		AccountSwitchTotal:       switchTotal,
		SchedulerLatencyMsTotal:  latencyTotal,
		RuntimeStatsAccountCount: s.stats.size(),
	}
	if selectTotal > 0 {
		snapshot.SchedulerLatencyMsAvg = float64(latencyTotal) / float64(selectTotal)
		snapshot.StickyHitRatio = float64(stickyHit) / float64(selectTotal)
		snapshot.AccountSwitchRate = float64(switchTotal) / float64(selectTotal)
		snapshot.LoadSkewAvg = float64(loadSkewTotal) / 1000 / float64(selectTotal)
	}
	return snapshot
}

func (s *OpenAIGatewayService) openAIAdvancedSchedulerSettingRepo() SettingRepository {
	if s == nil || s.rateLimitService == nil || s.rateLimitService.settingService == nil {
		return nil
	}
	return s.rateLimitService.settingService.settingRepo
}

func (s *OpenAIGatewayService) openAIAdvancedSchedulerRuntimeSettings(ctx context.Context) openAIAdvancedSchedulerRuntimeSettings {
	if cached, ok := openAIAdvancedSchedulerSettingCache.Load().(*cachedOpenAIAdvancedSchedulerSetting); ok && cached != nil {
		if time.Now().UnixNano() < cached.expiresAt {
			return openAIAdvancedSchedulerRuntimeSettings{
				lowUpstreamRatePriorityEnabled:      cached.lowUpstreamRatePriorityEnabled,
				oauthSchedulingRateMultiplier:       cached.oauthSchedulingRateMultiplier,
				enabled:                             cached.enabled,
				stickyWeightedEnabled:               cached.stickyWeightedEnabled,
				subscriptionPriorityEnabled:         cached.subscriptionPriorityEnabled,
				schedulerObservabilityEnabled:       cached.schedulerObservabilityEnabled,
				schedulerObservabilityMaxTraces:     cached.schedulerObservabilityMaxTraces,
				schedulerObservabilityRetentionDays: cached.schedulerObservabilityRetentionDays,
				lbTopKOverride:                      cached.lbTopKOverride,
				weightOverrides:                     cloneOpenAIAdvancedSchedulerWeightOverrides(cached.weightOverrides),
				schedulerTemplates:                  cached.schedulerTemplates,
			}
		}
	}

	result, _, _ := openAIAdvancedSchedulerSettingSF.Do(openAIAdvancedSchedulerSettingKey, func() (any, error) {
		if cached, ok := openAIAdvancedSchedulerSettingCache.Load().(*cachedOpenAIAdvancedSchedulerSetting); ok && cached != nil {
			if time.Now().UnixNano() < cached.expiresAt {
				return openAIAdvancedSchedulerRuntimeSettings{
					lowUpstreamRatePriorityEnabled:      cached.lowUpstreamRatePriorityEnabled,
					oauthSchedulingRateMultiplier:       cached.oauthSchedulingRateMultiplier,
					enabled:                             cached.enabled,
					stickyWeightedEnabled:               cached.stickyWeightedEnabled,
					subscriptionPriorityEnabled:         cached.subscriptionPriorityEnabled,
					schedulerObservabilityEnabled:       cached.schedulerObservabilityEnabled,
					schedulerObservabilityMaxTraces:     cached.schedulerObservabilityMaxTraces,
					schedulerObservabilityRetentionDays: cached.schedulerObservabilityRetentionDays,
					lbTopKOverride:                      cached.lbTopKOverride,
					weightOverrides:                     cloneOpenAIAdvancedSchedulerWeightOverrides(cached.weightOverrides),
					schedulerTemplates:                  cached.schedulerTemplates,
				}, nil
			}
		}

		lowUpstreamRatePriorityEnabled := false
		oauthSchedulingRateMultiplier := parseOpenAIOAuthSchedulingRateMultiplier(nil)
		enabled := false
		stickyWeightedEnabled := false
		subscriptionPriorityEnabled := false
		schedulerObservabilityEnabled := true
		schedulerObservabilityMaxTraces := DefaultOpenAISchedulerObservabilityMaxTraces
		schedulerObservabilityRetentionDays := DefaultOpenAISchedulerObservabilityRetentionDays
		lbTopKOverride := 0
		weightOverrides := map[string]float64{}
		schedulerTemplates := DefaultOpenAISchedulerTemplates()
		if repo := s.openAIAdvancedSchedulerSettingRepo(); repo != nil {
			dbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), openAIAdvancedSchedulerSettingDBTimeout)
			defer cancel()

			if values, err := repo.GetMultiple(dbCtx, openAIAdvancedSchedulerRuntimeSettingKeys()); err == nil {
				lowUpstreamRatePriorityEnabled = strings.EqualFold(strings.TrimSpace(values[SettingKeyOpenAILowUpstreamRatePriorityEnabled]), "true")
				oauthSchedulingRateMultiplier = parseOpenAIOAuthSchedulingRateMultiplier(values)
				enabled = strings.EqualFold(strings.TrimSpace(values[openAIAdvancedSchedulerSettingKey]), "true")
				stickyWeightedEnabled = strings.EqualFold(strings.TrimSpace(values[SettingKeyOpenAIAdvancedSchedulerStickyWeightedEnabled]), "true")
				subscriptionPriorityEnabled = strings.EqualFold(strings.TrimSpace(values[SettingKeyOpenAIAdvancedSchedulerSubscriptionPriorityEnabled]), "true")
				schedulerObservabilityEnabled = !isFalseSettingValue(values[SettingKeyOpenAISchedulerObservabilityEnabled])
				schedulerObservabilityMaxTraces = parseOpenAISchedulerObservabilityMaxTraces(values[SettingKeyOpenAISchedulerObservabilityMaxTraces])
				schedulerObservabilityRetentionDays = parseOpenAISchedulerObservabilityRetentionDays(values[SettingKeyOpenAISchedulerObservabilityRetentionDays])
				lbTopKOverride = parsePositiveIntOverride(values[SettingKeyOpenAIAdvancedSchedulerLBTopK])
				weightOverrides = parseOpenAIAdvancedSchedulerWeightOverrides(values)
				schedulerTemplates = ParseOpenAISchedulerTemplates(values[SettingKeyOpenAISchedulerTemplates])
			} else {
				// 批量读取失败时逐键降级，覆盖全部键（含 TopK/权重），避免只加载布尔开关
				// 而静默丢弃管理员配置的覆盖值；降级状态会被缓存一个 TTL，必须留痕。
				slog.Warn("openai_advanced_scheduler_settings_batch_load_failed", "error", err)
				fallbackValues := make(map[string]string)
				for _, key := range openAIAdvancedSchedulerRuntimeSettingKeys() {
					if value, valueErr := repo.GetValue(dbCtx, key); valueErr == nil {
						fallbackValues[key] = value
					}
				}
				lowUpstreamRatePriorityEnabled = strings.EqualFold(strings.TrimSpace(fallbackValues[SettingKeyOpenAILowUpstreamRatePriorityEnabled]), "true")
				oauthSchedulingRateMultiplier = parseOpenAIOAuthSchedulingRateMultiplier(fallbackValues)
				enabled = strings.EqualFold(strings.TrimSpace(fallbackValues[openAIAdvancedSchedulerSettingKey]), "true")
				stickyWeightedEnabled = strings.EqualFold(strings.TrimSpace(fallbackValues[SettingKeyOpenAIAdvancedSchedulerStickyWeightedEnabled]), "true")
				subscriptionPriorityEnabled = strings.EqualFold(strings.TrimSpace(fallbackValues[SettingKeyOpenAIAdvancedSchedulerSubscriptionPriorityEnabled]), "true")
				schedulerObservabilityEnabled = !isFalseSettingValue(fallbackValues[SettingKeyOpenAISchedulerObservabilityEnabled])
				schedulerObservabilityMaxTraces = parseOpenAISchedulerObservabilityMaxTraces(fallbackValues[SettingKeyOpenAISchedulerObservabilityMaxTraces])
				schedulerObservabilityRetentionDays = parseOpenAISchedulerObservabilityRetentionDays(fallbackValues[SettingKeyOpenAISchedulerObservabilityRetentionDays])
				lbTopKOverride = parsePositiveIntOverride(fallbackValues[SettingKeyOpenAIAdvancedSchedulerLBTopK])
				weightOverrides = parseOpenAIAdvancedSchedulerWeightOverrides(fallbackValues)
				schedulerTemplates = ParseOpenAISchedulerTemplates(fallbackValues[SettingKeyOpenAISchedulerTemplates])
			}
		}

		openAIAdvancedSchedulerSettingCache.Store(&cachedOpenAIAdvancedSchedulerSetting{
			lowUpstreamRatePriorityEnabled:      lowUpstreamRatePriorityEnabled,
			oauthSchedulingRateMultiplier:       oauthSchedulingRateMultiplier,
			enabled:                             enabled,
			stickyWeightedEnabled:               stickyWeightedEnabled,
			subscriptionPriorityEnabled:         subscriptionPriorityEnabled,
			schedulerObservabilityEnabled:       schedulerObservabilityEnabled,
			schedulerObservabilityMaxTraces:     schedulerObservabilityMaxTraces,
			schedulerObservabilityRetentionDays: schedulerObservabilityRetentionDays,
			lbTopKOverride:                      lbTopKOverride,
			weightOverrides:                     cloneOpenAIAdvancedSchedulerWeightOverrides(weightOverrides),
			schedulerTemplates:                  schedulerTemplates,
			expiresAt:                           time.Now().Add(openAIAdvancedSchedulerSettingCacheTTL).UnixNano(),
		})
		return openAIAdvancedSchedulerRuntimeSettings{
			lowUpstreamRatePriorityEnabled:      lowUpstreamRatePriorityEnabled,
			oauthSchedulingRateMultiplier:       oauthSchedulingRateMultiplier,
			enabled:                             enabled,
			stickyWeightedEnabled:               stickyWeightedEnabled,
			subscriptionPriorityEnabled:         subscriptionPriorityEnabled,
			schedulerObservabilityEnabled:       schedulerObservabilityEnabled,
			schedulerObservabilityMaxTraces:     schedulerObservabilityMaxTraces,
			schedulerObservabilityRetentionDays: schedulerObservabilityRetentionDays,
			lbTopKOverride:                      lbTopKOverride,
			weightOverrides:                     weightOverrides,
			schedulerTemplates:                  schedulerTemplates,
		}, nil
	})

	settings, _ := result.(openAIAdvancedSchedulerRuntimeSettings)
	return settings
}

func (s *OpenAIGatewayService) isOpenAIAdvancedSchedulerEnabled(ctx context.Context) bool {
	return s.openAIAdvancedSchedulerRuntimeSettings(ctx).enabled
}

func (s *OpenAIGatewayService) isOpenAILowUpstreamRatePriorityEnabled(ctx context.Context) bool {
	settings := s.openAIAdvancedSchedulerRuntimeSettings(ctx)
	return !settings.enabled && settings.lowUpstreamRatePriorityEnabled
}

func (s *OpenAIGatewayService) openAIOAuthSchedulingRateMultiplier(ctx context.Context) *float64 {
	return s.openAIAdvancedSchedulerRuntimeSettings(ctx).oauthSchedulingRateMultiplier
}

func (s *OpenAIGatewayService) isOpenAIAdvancedSchedulerStickyWeightedEnabled(ctx context.Context) bool {
	if policy, ok := openAIGroupSchedulerPolicyFromContext(ctx); ok {
		return policy.config.StickyWeightedEnabled
	}
	settings := s.openAIAdvancedSchedulerRuntimeSettings(ctx)
	return settings.enabled && settings.stickyWeightedEnabled
}

func (s *OpenAIGatewayService) isOpenAIAdvancedSchedulerSubscriptionPriorityEnabled(ctx context.Context) bool {
	if policy, ok := openAIGroupSchedulerPolicyFromContext(ctx); ok {
		return policy.config.SubscriptionPriorityEnabled
	}
	settings := s.openAIAdvancedSchedulerRuntimeSettings(ctx)
	return settings.enabled && settings.subscriptionPriorityEnabled
}

func hasOpenAIGroupSchedulerPolicy(ctx context.Context) bool {
	_, ok := openAIGroupSchedulerPolicyFromContext(ctx)
	return ok
}

func openAIGroupSchedulerPolicyFromContext(ctx context.Context) (openAIGroupSchedulerPolicy, bool) {
	if ctx == nil {
		return openAIGroupSchedulerPolicy{}, false
	}
	policy, ok := ctx.Value(openAIGroupSchedulerPolicyContextKey{}).(openAIGroupSchedulerPolicy)
	return policy, ok && policy.profile != GroupOpenAISchedulerProfileInherit && policy.config.TopK > 0
}

func (s *OpenAIGatewayService) withOpenAIGroupSchedulerPolicyContext(ctx context.Context, groupID *int64) context.Context {
	if groupID == nil || *groupID <= 0 {
		return ctx
	}
	if _, ok := openAIGroupSchedulerPolicyFromContext(ctx); ok {
		return ctx
	}

	ctx, group := s.withOpenAIGroupSchedulingContext(ctx, groupID)
	if group == nil {
		return ctx
	}
	policy, ok := s.resolveOpenAIGroupSchedulerPolicy(ctx, group)
	if !ok {
		return ctx
	}
	return context.WithValue(ctx, openAIGroupSchedulerPolicyContextKey{}, policy)
}

func (s *OpenAIGatewayService) resolveOpenAIGroupSchedulerPolicy(
	ctx context.Context,
	group *Group,
) (openAIGroupSchedulerPolicy, bool) {
	if group == nil {
		return openAIGroupSchedulerPolicy{}, false
	}
	profile := NormalizeGroupOpenAISchedulerProfile(group.OpenAISchedulerProfile)
	runtimeSettings := s.openAIAdvancedSchedulerRuntimeSettings(ctx)
	if preset, ok := resolveGroupOpenAISchedulerPresetFromTemplates(profile, runtimeSettings.schedulerTemplates); ok {
		return openAIGroupSchedulerPolicy{profile: profile, config: preset}, true
	}
	if profile != GroupOpenAISchedulerProfileCustom {
		return openAIGroupSchedulerPolicy{}, false
	}

	weights := s.openAIWSSchedulerWeightsForRequest(ctx)
	base := resolvedGroupOpenAISchedulerConfig{
		TopK:                        s.openAIWSLBTopKForRequest(ctx),
		Priority:                    weights.Priority,
		Load:                        weights.Load,
		Queue:                       weights.Queue,
		ErrorRate:                   weights.ErrorRate,
		TTFT:                        weights.TTFT,
		Reset:                       weights.Reset,
		QuotaHeadroom:               weights.QuotaHeadroom,
		UpstreamCost:                weights.UpstreamCost,
		CacheHitRate:                weights.CacheHitRate,
		PreviousResponse:            weights.Previous,
		SessionSticky:               weights.SessionSticky,
		StickyWeightedEnabled:       s.isOpenAIAdvancedSchedulerStickyWeightedEnabled(ctx),
		SubscriptionPriorityEnabled: s.isOpenAIAdvancedSchedulerSubscriptionPriorityEnabled(ctx),
	}
	resolved, ok := applyCustomGroupOpenAISchedulerConfig(base, group.OpenAISchedulerConfig)
	if !ok {
		return openAIGroupSchedulerPolicy{}, false
	}
	return openAIGroupSchedulerPolicy{profile: profile, config: resolved}, true
}

func (s *OpenAIGatewayService) withOpenAIGroupSchedulingContext(ctx context.Context, groupID *int64) (context.Context, *Group) {
	if groupID == nil || *groupID <= 0 {
		return ctx, nil
	}
	if cached, ok := ctx.Value(openAIGroupSchedulingContextKey{}).(openAIGroupSchedulingContext); ok && cached.groupID == *groupID {
		return ctx, cached.group
	}
	// 直连请求的被调度分组即认证分组，直接复用请求上下文里的 auth 快照，
	// 避免每次调度都回源分组表（与 group_oauth_only_filter 同一约定）。
	if ctxGroup, ok := ctx.Value(ctxkey.Group).(*Group); ok && IsGroupContextValid(ctxGroup) && ctxGroup.ID == *groupID {
		return context.WithValue(ctx, openAIGroupSchedulingContextKey{}, openAIGroupSchedulingContext{
			groupID: *groupID,
			group:   ctxGroup,
		}), ctxGroup
	}

	var group *Group
	if s != nil && s.channelService != nil && s.channelService.groupRepo != nil {
		group, _ = s.channelService.groupRepo.GetByIDLite(ctx, *groupID)
	}
	if group == nil && s != nil && s.schedulerSnapshot != nil {
		group, _ = s.schedulerSnapshot.GetGroupByID(ctx, *groupID)
	}
	return context.WithValue(ctx, openAIGroupSchedulingContextKey{}, openAIGroupSchedulingContext{
		groupID: *groupID,
		group:   group,
	}), group
}

func openAIAdvancedSchedulerRuntimeSettingKeys() []string {
	keys := []string{
		SettingKeyOpenAILowUpstreamRatePriorityEnabled,
		SettingKeyOpenAIOAuthSchedulingRateMultiplier,
		openAIAdvancedSchedulerSettingKey,
		SettingKeyOpenAIAdvancedSchedulerStickyWeightedEnabled,
		SettingKeyOpenAIAdvancedSchedulerSubscriptionPriorityEnabled,
		SettingKeyOpenAISchedulerObservabilityEnabled,
		SettingKeyOpenAISchedulerObservabilityMaxTraces,
		SettingKeyOpenAISchedulerObservabilityRetentionDays,
		SettingKeyOpenAIAdvancedSchedulerLBTopK,
		SettingKeyOpenAISchedulerTemplates,
	}
	for _, spec := range openAIAdvancedSchedulerWeightOverrideSpecs() {
		keys = append(keys, spec.key)
	}
	return keys
}

type openAIAdvancedSchedulerWeightOverrideSpec struct {
	key  string
	name string
}

func openAIAdvancedSchedulerWeightOverrideSpecs() []openAIAdvancedSchedulerWeightOverrideSpec {
	return []openAIAdvancedSchedulerWeightOverrideSpec{
		{key: SettingKeyOpenAIAdvancedSchedulerWeightPriority, name: "priority"},
		{key: SettingKeyOpenAIAdvancedSchedulerWeightLoad, name: "load"},
		{key: SettingKeyOpenAIAdvancedSchedulerWeightQueue, name: "queue"},
		{key: SettingKeyOpenAIAdvancedSchedulerWeightErrorRate, name: "error_rate"},
		{key: SettingKeyOpenAIAdvancedSchedulerWeightTTFT, name: "ttft"},
		{key: SettingKeyOpenAIAdvancedSchedulerWeightReset, name: "reset"},
		{key: SettingKeyOpenAIAdvancedSchedulerWeightQuotaHeadroom, name: "quota_headroom"},
		{key: SettingKeyOpenAIAdvancedSchedulerWeightUpstreamCost, name: "upstream_cost"},
		{key: SettingKeyOpenAIAdvancedSchedulerWeightCacheHitRate, name: "cache_hit_rate"},
		{key: SettingKeyOpenAIAdvancedSchedulerWeightPreviousResponse, name: "previous_response"},
		{key: SettingKeyOpenAIAdvancedSchedulerWeightSessionSticky, name: "session_sticky"},
	}
}

func parsePositiveIntOverride(raw string) int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value <= 0 {
		return 0
	}
	return value
}

func parseOpenAIAdvancedSchedulerWeightOverrides(values map[string]string) map[string]float64 {
	overrides := map[string]float64{}
	for _, spec := range openAIAdvancedSchedulerWeightOverrideSpecs() {
		raw := strings.TrimSpace(values[spec.key])
		if raw == "" {
			continue
		}
		value, err := strconv.ParseFloat(raw, 64)
		if err != nil || value < 0 || math.IsNaN(value) || math.IsInf(value, 0) {
			continue
		}
		overrides[spec.name] = value
	}
	return overrides
}

func cloneOpenAIAdvancedSchedulerWeightOverrides(in map[string]float64) map[string]float64 {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]float64, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

func (s *OpenAIGatewayService) getOpenAIAccountScheduler(ctx context.Context) OpenAIAccountScheduler {
	if s == nil {
		return nil
	}
	if !hasOpenAIGroupSchedulerPolicy(ctx) && !s.isOpenAIAdvancedSchedulerEnabled(ctx) {
		return nil
	}
	return s.ensureOpenAIAccountScheduler()
}

// Real-traffic feedback must not depend on the global switch: a group can
// enable its own scheduler, and feedback runs outside the group's context.
func (s *OpenAIGatewayService) ensureOpenAIAccountScheduler() OpenAIAccountScheduler {
	s.openaiSchedulerOnce.Do(func() {
		if s.openaiAccountStats == nil {
			s.openaiAccountStats = s.sharedSchedulerHealthStats()
		}
		if s.openaiScheduler == nil {
			s.openaiScheduler = newDefaultOpenAIAccountScheduler(s, s.openaiAccountStats)
		}
	})
	return s.openaiScheduler
}

func (s *OpenAIGatewayService) sharedSchedulerHealthStats() *openAIAccountRuntimeStats {
	if s != nil && s.schedulerSnapshot != nil {
		if stats := s.schedulerSnapshot.schedulerHealthStats(); stats != nil {
			return stats
		}
	}
	return newOpenAIAccountRuntimeStats()
}

// ReportChannelMonitorProbe adds an active account/model signal. Its streaming
// TTFT is useful for cold channels while real traffic and recent persisted
// history receive more weight once available.
func (s *OpenAIGatewayService) ReportChannelMonitorProbe(accountID int64, model string, success bool, firstTokenMs *int) {
	if s == nil || accountID <= 0 {
		return
	}
	s.openaiSchedulerOnce.Do(func() {
		if s.openaiAccountStats == nil {
			s.openaiAccountStats = s.sharedSchedulerHealthStats()
		}
		if s.openaiScheduler == nil {
			s.openaiScheduler = newDefaultOpenAIAccountScheduler(s, s.openaiAccountStats)
		}
	})
	s.openaiAccountStats.reportProbe(accountID, model, success, firstTokenMs)
	if success && firstTokenMs != nil {
		if stat := s.openaiAccountStats.loadOrCreateModel(accountID, model); stat != nil {
			stat.slowFirstOutput.recover(*firstTokenMs, s.openAISlowAccountThreshold(), time.Now())
		}
	}
	modelState := s.getOpenAIAccountModelTransientState()
	if success {
		modelState.recordSuccess(accountID, model)
	} else {
		modelState.recordFailure(accountID, model, time.Now())
	}
}

type channelMonitorRecentTrafficRepository interface {
	GetLatestSuccessfulRealTrafficAt(ctx context.Context, accountID int64) (*time.Time, error)
}

// LatestSuccessfulRealTrafficAt lets the probe scheduler avoid synthetic
// traffic when a real user request has already proved the account healthy.
// The narrow type assertion keeps UsageLogRepository backward compatible for
// tests and alternate storage implementations.
func (s *OpenAIGatewayService) LatestSuccessfulRealTrafficAt(ctx context.Context, accountID int64) (*time.Time, error) {
	if s == nil || s.usageLogRepo == nil || accountID <= 0 {
		return nil, nil
	}
	repo, ok := s.usageLogRepo.(channelMonitorRecentTrafficRepository)
	if !ok {
		return nil, nil
	}
	return repo.GetLatestSuccessfulRealTrafficAt(ctx, accountID)
}

func (s *OpenAIGatewayService) RefreshOpenAISchedulerHealth(ctx context.Context) {
	if s == nil || s.usageLogRepo == nil {
		return
	}
	healthRepo, ok := s.usageLogRepo.(openAISchedulerHealthSnapshotRepository)
	if !ok {
		return
	}
	now := time.Now()
	lastNanos := s.openaiSchedulerHealthHydratedAt.Load()
	if lastNanos > 0 && now.Sub(time.Unix(0, lastNanos)) < openAISchedulerHealthRefreshInterval {
		return
	}
	// Reserve the refresh slot before querying so concurrent reconciliation and
	// request-start hydration cannot stampede the usage/error tables.
	if !s.openaiSchedulerHealthHydratedAt.CompareAndSwap(lastNanos, now.UnixNano()) {
		return
	}
	snapshots, err := healthRepo.GetOpenAISchedulerHealthSnapshots(ctx, now.Add(-openAISchedulerHealthHistoryWindow))
	if err != nil {
		s.openaiSchedulerHealthHydratedAt.Store(lastNanos)
		slog.Warn("openai_scheduler_health_refresh_failed", "error", err)
		return
	}
	s.openaiSchedulerOnce.Do(func() {
		if s.openaiAccountStats == nil {
			s.openaiAccountStats = s.sharedSchedulerHealthStats()
		}
		if s.openaiScheduler == nil {
			s.openaiScheduler = newDefaultOpenAIAccountScheduler(s, s.openaiAccountStats)
		}
	})
	s.openaiAccountStats.replaceHistory(snapshots)
	if repo, ok := s.usageLogRepo.(openAISchedulerTrafficEventsRepository); ok {
		events, err := repo.GetSchedulerFirstOutputEvents(ctx, now.Add(-openAISchedulerHealthHistoryWindow))
		if err != nil {
			s.openaiSchedulerHealthHydratedAt.Store(0)
			slog.Warn("openai_scheduler_first_output_history_refresh_failed", "error", err)
		} else {
			s.openaiAccountStats.restoreSlowFirstOutputHistory(events)
		}
	}
}

func resetOpenAIAdvancedSchedulerSettingCacheForTest() {
	openAIAdvancedSchedulerSettingCache = atomic.Value{}
	openAIAdvancedSchedulerSettingSF = singleflight.Group{}
}

func (s *OpenAIGatewayService) SelectAccountWithScheduler(
	ctx context.Context,
	groupID *int64,
	previousResponseID string,
	sessionHash string,
	requestedModel string,
	excludedIDs map[int64]struct{},
	requiredTransport OpenAIUpstreamTransport,
	requireCompact bool,
) (*AccountSelectionResult, OpenAIAccountScheduleDecision, error) {
	return s.selectAccountWithScheduler(ctx, groupID, previousResponseID, sessionHash, requestedModel, excludedIDs, requiredTransport, "", "", requireCompact, PlatformOpenAI, false, true)
}

// SelectAccountWithSchedulerForCapability 按能力要求调度账号。
// previousResponseCanMove 表示首包 input 可自行重建工具续链，previous_response_id 允许跨账号迁移
// （粘性加权模式下改为加权偏好而非硬粘连）。
func (s *OpenAIGatewayService) SelectAccountWithSchedulerForCapability(
	ctx context.Context,
	groupID *int64,
	previousResponseID string,
	sessionHash string,
	requestedModel string,
	excludedIDs map[int64]struct{},
	requiredTransport OpenAIUpstreamTransport,
	requiredCapability OpenAIEndpointCapability,
	requireCompact bool,
	previousResponseCanMove bool,
	useUpstreamTokenCost bool,
	platformOverride ...string,
) (*AccountSelectionResult, OpenAIAccountScheduleDecision, error) {
	platform := PlatformOpenAI
	if len(platformOverride) > 0 {
		platform = platformOverride[0]
	}
	return s.selectAccountWithScheduler(ctx, groupID, previousResponseID, sessionHash, requestedModel, excludedIDs, requiredTransport, requiredCapability, "", requireCompact, platform, previousResponseCanMove, useUpstreamTokenCost)
}

// WithOpenAIPinnedRetryAccount restricts the next selection to the current account.
func WithOpenAIPinnedRetryAccount(ctx context.Context, accountID int64) context.Context {
	return context.WithValue(ctx, openAIPinnedRetryAccountContextKey{}, accountID)
}

// SelectPinnedAccountWithSchedulerForCapability revalidates and reacquires the
// exact account requested by a pool-mode same-account retry. It deliberately
// bypasses weighted competition; falling back to another account is the outer
// failover loop's responsibility after the retry budget is exhausted.
func (s *OpenAIGatewayService) SelectPinnedAccountWithSchedulerForCapability(
	ctx context.Context,
	accountID int64,
	groupID *int64,
	previousResponseID string,
	sessionHash string,
	requestedModel string,
	excludedIDs map[int64]struct{},
	requiredTransport OpenAIUpstreamTransport,
	requiredCapability OpenAIEndpointCapability,
	requireCompact bool,
	previousResponseCanMove bool,
	useUpstreamTokenCost bool,
	platformOverride ...string,
) (*AccountSelectionResult, OpenAIAccountScheduleDecision, error) {
	ctx = WithOpenAIPinnedRetryAccount(ctx, accountID)
	return s.SelectAccountWithSchedulerForCapability(ctx, groupID, previousResponseID, sessionHash, requestedModel, excludedIDs,
		requiredTransport, requiredCapability, requireCompact, previousResponseCanMove, useUpstreamTokenCost, platformOverride...)
}

func (s *OpenAIGatewayService) SelectAccountWithSchedulerForImages(
	ctx context.Context,
	groupID *int64,
	sessionHash string,
	requestedModel string,
	excludedIDs map[int64]struct{},
	requiredCapability OpenAIImagesCapability,
) (*AccountSelectionResult, OpenAIAccountScheduleDecision, error) {
	selection, decision, err := s.selectAccountWithScheduler(ctx, groupID, "", sessionHash, requestedModel, excludedIDs, OpenAIUpstreamTransportHTTPSSE, "", requiredCapability, false, PlatformOpenAI, false, false)
	if err == nil && selection != nil && selection.Account != nil {
		return selection, decision, nil
	}
	// 如果要求 native 能力（如指定了模型）但没有可用的 APIKey 账号，回退到 basic（OAuth 账号）
	if requiredCapability == OpenAIImagesCapabilityNative {
		return s.selectAccountWithScheduler(ctx, groupID, "", sessionHash, requestedModel, excludedIDs, OpenAIUpstreamTransportHTTPSSE, "", OpenAIImagesCapabilityBasic, false, PlatformOpenAI, false, false)
	}
	return selection, decision, err
}

// selectAccountWithScheduler wraps selectAccountWithSchedulerBySize with a
// fail-open second pass for the proxy stream circuit (#5056): when the only
// reason no account is available is that every candidate sits behind a
// quarantined proxy, the quarantine must degrade to a preference instead of
// zeroing out capacity. The retry re-runs the exact same selection with the
// quarantine checks bypassed, so healthy proxies always win the first pass
// and quarantined ones only serve when nothing else can.
func (s *OpenAIGatewayService) selectAccountWithScheduler(
	ctx context.Context,
	groupID *int64,
	previousResponseID string,
	sessionHash string,
	requestedModel string,
	excludedIDs map[int64]struct{},
	requiredTransport OpenAIUpstreamTransport,
	requiredCapability OpenAIEndpointCapability,
	requiredImageCapability OpenAIImagesCapability,
	requireCompact bool,
	platform string,
	previousResponseCanMove bool,
	useUpstreamTokenCost bool,
) (*AccountSelectionResult, OpenAIAccountScheduleDecision, error) {
	ctx = s.withGroupOAuthOnlyFilter(ctx, groupID)
	selection, decision, err := s.selectAccountWithSchedulerBySize(ctx, groupID, previousResponseID, sessionHash, requestedModel, excludedIDs, requiredTransport, requiredCapability, requiredImageCapability, requireCompact, platform, previousResponseCanMove, useUpstreamTokenCost)
	if err == nil || openAIProxyStreamQuarantineBypassed(ctx) {
		return selection, decision, err
	}
	if !errors.Is(err, ErrNoAvailableAccounts) && !errors.Is(err, ErrNoAvailableCompactAccounts) {
		return selection, decision, err
	}
	// The circuit only ever quarantines PlatformOpenAI accounts.
	if NormalizeOpenAICompatiblePlatform(platform) != PlatformOpenAI {
		return selection, decision, err
	}
	blocked := s.getOpenAIProxyStreamCircuit().activeBlockCount(time.Now())
	if blocked == 0 {
		return selection, decision, err
	}
	s.logOpenAIProxyStreamQuarantineFailOpen(requestedModel, blocked)
	return s.selectAccountWithSchedulerBySize(withOpenAIProxyStreamQuarantineBypass(ctx), groupID, previousResponseID, sessionHash, requestedModel, excludedIDs, requiredTransport, requiredCapability, requiredImageCapability, requireCompact, platform, previousResponseCanMove, useUpstreamTokenCost)
}

// selectAccountWithSchedulerBySize runs selectAccountWithSchedulerOnce once per
// image size pass recorded by WithOpenAIImageSizeRouting, or once when the
// request carries no image size. A spillover pass that acquires a slot hands
// the session binding to bindOpenAIImageSizeSpilloverAccount together with the
// binding read before the first pass.
func (s *OpenAIGatewayService) selectAccountWithSchedulerBySize(
	ctx context.Context,
	groupID *int64,
	previousResponseID string,
	sessionHash string,
	requestedModel string,
	excludedIDs map[int64]struct{},
	requiredTransport OpenAIUpstreamTransport,
	requiredCapability OpenAIEndpointCapability,
	requiredImageCapability OpenAIImagesCapability,
	requireCompact bool,
	platform string,
	previousResponseCanMove bool,
	useUpstreamTokenCost bool,
) (*AccountSelectionResult, OpenAIAccountScheduleDecision, error) {
	var initialStickyAccountID int64
	if strings.TrimSpace(sessionHash) != "" && openAIImageSizeRoutingUsesPreference(ctx) {
		if accountID, err := s.getStickySessionAccountID(ctx, groupID, sessionHash); err == nil {
			initialStickyAccountID = accountID
		}
	}
	return selectOpenAIAccountByImageSizePasses(ctx, func(passCtx context.Context) (*AccountSelectionResult, OpenAIAccountScheduleDecision, error) {
		selection, decision, err := s.selectAccountWithSchedulerOnce(passCtx, groupID, previousResponseID, sessionHash, requestedModel, excludedIDs, requiredTransport, requiredCapability, requiredImageCapability, requireCompact, platform, previousResponseCanMove, useUpstreamTokenCost)
		if err == nil && selection != nil && selection.Acquired && openAIImageSizeSpilloverPass(passCtx) {
			s.bindOpenAIImageSizeSpilloverAccount(passCtx, groupID, sessionHash, initialStickyAccountID, selection)
		}
		return selection, decision, err
	})
}

type openAIGroupPrivacyRequirementContextKey struct{}

type openAIGroupPrivacyRequirement struct {
	groupID  int64
	required bool
}

func (s *OpenAIGatewayService) withOpenAIGroupPrivacyRequirement(ctx context.Context, groupID *int64) context.Context {
	return context.WithValue(ctx, openAIGroupPrivacyRequirementContextKey{}, openAIGroupPrivacyRequirement{
		groupID:  derefGroupID(groupID),
		required: s.loadOpenAIGroupRequiresPrivacySet(ctx, groupID),
	})
}

func (s *OpenAIGatewayService) openAIGroupRequiresPrivacySet(ctx context.Context, groupID *int64) bool {
	if cached, ok := ctx.Value(openAIGroupPrivacyRequirementContextKey{}).(openAIGroupPrivacyRequirement); ok && cached.groupID == derefGroupID(groupID) {
		return cached.required
	}
	return s.loadOpenAIGroupRequiresPrivacySet(ctx, groupID)
}

func (s *OpenAIGatewayService) loadOpenAIGroupRequiresPrivacySet(ctx context.Context, groupID *int64) bool {
	if s == nil || groupID == nil {
		return false
	}
	// 直连请求的被调度分组即认证分组，复用 auth 快照；composite 等 ID 不一致时回源。
	if ctxGroup, ok := ctx.Value(ctxkey.Group).(*Group); ok && IsGroupContextValid(ctxGroup) && ctxGroup.ID == *groupID {
		return ctxGroup.RequirePrivacySet
	}
	if s.schedulerSnapshot == nil {
		return false
	}
	// GetByID 会聚合账号计数；隐私开关只在分组行上。
	group, err := s.schedulerSnapshot.GetGroupByIDLite(ctx, *groupID)
	if err != nil {
		return true
	}
	return group != nil && group.RequirePrivacySet
}

// applyLegacySelectionDecision 把非高级调度路径的选号结果回填到决策：记录选中账号，
// 命中会话粘性时标记 session_hash 层，否则保持 load_balance。
func applyLegacySelectionDecision(decision *OpenAIAccountScheduleDecision, selection *AccountSelectionResult) {
	if decision == nil || selection == nil || selection.Account == nil {
		return
	}
	decision.SelectedAccountID = selection.Account.ID
	decision.SelectedAccountType = selection.Account.Type
	if selection.stickySessionHit {
		decision.Layer = openAIAccountScheduleLayerSessionSticky
		decision.StickySessionHit = true
	}
}

// selectLegacyAccountByPreviousResponse 在非高级调度路径按 previous_response_id 命中持有该响应的账号，
// 先按请求模型做渠道限制检查，再复用高级调度器 previous_response 层的账号兼容校验
// （分组、隐私、运行期封禁、代理隔离、上游模型渠道限制、传输与能力）；未命中返回 (nil, false, nil)。
func (s *OpenAIGatewayService) selectLegacyAccountByPreviousResponse(
	ctx context.Context,
	groupID *int64,
	previousResponseID string,
	sessionHash string,
	requestedModel string,
	excludedIDs map[int64]struct{},
	requiredTransport OpenAIUpstreamTransport,
	requiredCapability OpenAIEndpointCapability,
	requiredImageCapability OpenAIImagesCapability,
	requireCompact bool,
	platform string,
) (*AccountSelectionResult, bool, error) {
	if strings.TrimSpace(previousResponseID) == "" || platform != PlatformOpenAI {
		return nil, false, nil
	}
	if s.checkChannelPricingRestriction(ctx, groupID, requestedModel) {
		return nil, false, fmt.Errorf("%w supporting model: %s (channel pricing restriction)", ErrNoAvailableAccounts, requestedModel)
	}
	selection, err := s.selectAccountByPreviousResponseIDForCapability(ctx, groupID, previousResponseID, requestedModel, excludedIDs, requiredCapability, requireCompact)
	if err != nil {
		return nil, false, err
	}
	if selection == nil || selection.Account == nil {
		return nil, false, nil
	}
	account := selection.Account
	scheduler := &defaultOpenAIAccountScheduler{service: s, stats: newOpenAIAccountRuntimeStats()}
	compatible, _ := scheduler.isAccountRequestCompatibleReason(withOpenAIImageSizeStickyAccount(ctx, account.ID), account, OpenAIAccountScheduleRequest{
		GroupID:                 groupID,
		Platform:                platform,
		RequestedModel:          requestedModel,
		RequiredTransport:       requiredTransport,
		RequiredCapability:      requiredCapability,
		RequiredImageCapability: requiredImageCapability,
		RequireCompact:          requireCompact,
		ExcludedIDs:             excludedIDs,
		RequirePrivacySet:       s.openAIGroupRequiresPrivacySet(ctx, groupID),
	})
	if !s.openAIAccountMatchesSchedulingGroup(account, groupID) || !compatible || !scheduler.isAccountTransportCompatible(account, requiredTransport) {
		if selection.ReleaseFunc != nil {
			selection.ReleaseFunc()
		}
		return nil, false, nil
	}
	if sessionHash != "" {
		_ = s.bindOpenAIStickySessionDuringSelection(ctx, groupID, sessionHash, account.ID)
	}
	return selection, true, nil
}

func (s *OpenAIGatewayService) selectAccountWithSchedulerOnce(
	ctx context.Context,
	groupID *int64,
	previousResponseID string,
	sessionHash string,
	requestedModel string,
	excludedIDs map[int64]struct{},
	requiredTransport OpenAIUpstreamTransport,
	requiredCapability OpenAIEndpointCapability,
	requiredImageCapability OpenAIImagesCapability,
	requireCompact bool,
	platform string,
	previousResponseCanMove bool,
	useUpstreamTokenCost bool,
) (selectionResult *AccountSelectionResult, decision OpenAIAccountScheduleDecision, selectionErr error) {
	ctx = s.withOpenAIQuotaAutoPauseContext(ctx)
	ctx = s.withOpenAIGroupSchedulerPolicyContext(ctx, groupID)
	if policy, ok := openAIGroupSchedulerPolicyFromContext(ctx); ok && policy.config.UpstreamCost > 0 {
		useUpstreamTokenCost = true
	}
	ctx = s.withOpenAIGroupPrivacyRequirement(ctx, groupID)
	ctx = s.withOpenAIVideoSchedulingChannelContext(ctx, groupID)
	// 分组利润控制：唯一文本调度入口的防御性装门。handler 文本
	// 入口已在请求开始经 WithOpenAIRequestPricingContext 装门并固定 pricingAt，
	// 此处对同分组门直接复用（failover 重入阈值稳定），仅为不经 handler 装配的
	// 内部调用兜底。图片/视频调度不在利润门范围：requiredImageCapability 非空的
	// Images 调度不装门；其他使用 Responses 能力的文本请求（包括原生远程压缩）
	// 仍须装门。其余媒体路径通过 WithOpenAIProfitControlSuppressed 显式跳过。
	if requiredImageCapability == "" {
		ctx = s.withOpenAIProfitControlGate(ctx, groupID)
	}
	platform = NormalizeOpenAICompatiblePlatform(platform)
	preserveStickyBinding := preserveOpenAIGuardianParentBinding(ctx, sessionHash) || openAIImageSizeSpilloverPass(ctx)
	guardianParentAccountID := int64(0)
	if strings.TrimSpace(previousResponseID) == "" {
		guardianParentAccountID = s.resolveOpenAIGuardianParentAccountID(ctx, groupID)
	}
	scheduler := s.getOpenAIAccountScheduler(ctx)
	// A response ID is authoritative. Never fall through to a new account
	// (which would also overwrite the session binding) on an encrypted replay.
	encryptedAgent := requiredCapability == OpenAIEndpointCapabilityEncryptedAgent
	strictPrevious := encryptedAgent && strings.TrimSpace(previousResponseID) != ""
	if scheduler == nil || strictPrevious {
		decision.Layer = openAIAccountScheduleLayerLoadBalance
		if selection, hit, err := s.selectLegacyAccountByPreviousResponse(ctx, groupID, previousResponseID, sessionHash, requestedModel, excludedIDs, requiredTransport, requiredCapability, requiredImageCapability, requireCompact, platform); err != nil {
			return nil, decision, err
		} else if hit {
			decision.Layer = openAIAccountScheduleLayerPreviousResponse
			decision.StickyPreviousHit = true
			decision.SelectedAccountID = selection.Account.ID
			decision.SelectedAccountType = selection.Account.Type
			return selection, decision, nil
		}
		if strictPrevious {
			return nil, decision, ErrNoAvailableAccounts
		}
	}
	if encryptedAgent {
		// The legacy load balancer ignores retry pins. Use the same strict
		// selection path in both modes for a known compatible binding.
		pin, _ := ctx.Value(openAIPinnedRetryAccountContextKey{}).(int64)
		if pin == 0 && sessionHash != "" {
			id, err := s.getStickySessionAccountID(ctx, groupID, sessionHash)
			if err != nil && !errors.Is(err, ErrStickySessionNotFound) {
				return nil, decision, err
			}
			if id > 0 {
				account, err := s.getSchedulableAccount(ctx, id)
				if err != nil || account == nil {
					return nil, decision, ErrNoAvailableAccounts
				}
				// SIWC and Chat-only bindings cannot own native agent history.
				if account.SupportsOpenAIEndpointCapability(requiredCapability) {
					pin = id
				}
			}
		}
		if pin > 0 {
			ctx = WithOpenAIPinnedRetryAccount(ctx, pin)
			scheduler = s.ensureOpenAIAccountScheduler()
		}
	}
	if scheduler == nil {
		if guardianParentAccountID > 0 {
			if s.checkChannelPricingRestriction(ctx, groupID, requestedModel) {
				return nil, decision, fmt.Errorf("%w supporting model: %s (channel pricing restriction)", ErrNoAvailableAccounts, requestedModel)
			}
			fallbackScheduler := &defaultOpenAIAccountScheduler{service: s, stats: newOpenAIAccountRuntimeStats()}
			selection, _, err := fallbackScheduler.selectBySessionHash(ctx, OpenAIAccountScheduleRequest{
				GroupID:                 groupID,
				Platform:                platform,
				SessionHash:             sessionHash,
				StickyAccountID:         guardianParentAccountID,
				PreserveStickyBinding:   true,
				RequestedModel:          requestedModel,
				RequiredTransport:       requiredTransport,
				RequiredCapability:      requiredCapability,
				RequiredImageCapability: requiredImageCapability,
				RequireCompact:          requireCompact,
				ExcludedIDs:             excludedIDs,
				RequirePrivacySet:       s.openAIGroupRequiresPrivacySet(ctx, groupID),
			})
			if err != nil {
				return nil, decision, err
			}
			if selection != nil && selection.Account != nil {
				decision.Layer = openAIAccountScheduleLayerGuardianParent
				decision.StickySessionHit = true
				decision.SelectedAccountID = selection.Account.ID
				decision.SelectedAccountType = selection.Account.Type
				return selection, decision, nil
			}
		}
		// composite account_pool：legacy 调度的 previous_response_id 归属层。
		// 高级调度器关闭时 legacy 分支原本完全忽略 prevID；仅对「active pool +
		// 非空 prevID」复用与高级调度器相同的 pin 选择与兼容/transport/group/
		// model/profit 复检，命中或 owner WaitPlan 均置 StickyPreviousHit。
		// 非池请求（含普通 legacy OpenAI）不进入本层，行为不变。
		if strings.TrimSpace(previousResponseID) != "" && openAICompositePoolActive(ctx) {
			legacyScheduler := &defaultOpenAIAccountScheduler{service: s, stats: newOpenAIAccountRuntimeStats()}
			pinSelection, attempted, pinErr := legacyScheduler.attemptPreviousResponseLayer(ctx, OpenAIAccountScheduleRequest{
				GroupID:                 groupID,
				Platform:                platform,
				SessionHash:             sessionHash,
				RequestedModel:          requestedModel,
				RequiredTransport:       requiredTransport,
				RequiredCapability:      requiredCapability,
				RequiredImageCapability: requiredImageCapability,
				RequireCompact:          requireCompact,
				ExcludedIDs:             excludedIDs,
				RequirePrivacySet:       s.openAIGroupRequiresPrivacySet(ctx, groupID),
				PreviousResponseID:      previousResponseID,
			}, &decision)
			if pinErr != nil {
				return nil, decision, pinErr
			}
			if attempted && pinSelection != nil && pinSelection.Account != nil {
				return pinSelection, decision, nil
			}
		}
		legacySessionHash := sessionHash
		if preserveStickyBinding {
			legacySessionHash = ""
		}
		preferredObservation := &openAIAccountScheduleObservation{}
		if preferredAccountForRequest(ctx, groupID, excludedIDs) > 0 && !s.checkChannelPricingRestriction(ctx, groupID, requestedModel) {
			s.ensureOpenAIAccountScheduler()
			fallbackScheduler := &defaultOpenAIAccountScheduler{service: s, stats: s.openaiAccountStats}
			preferredReq := OpenAIAccountScheduleRequest{
				GroupID: groupID, Platform: platform, SessionHash: legacySessionHash,
				RequestedModel: requestedModel, RequiredTransport: requiredTransport,
				RequiredCapability: requiredCapability, RequiredImageCapability: requiredImageCapability,
				RequireCompact: requireCompact, ExcludedIDs: excludedIDs,
				RequirePrivacySet: s.openAIGroupRequiresPrivacySet(ctx, groupID),
				observation:       preferredObservation,
			}
			defer fallbackScheduler.finishUserPreferredLatencyFallback(ctx, preferredReq, &selectionResult, &decision, &selectionErr)
			preferred := fallbackScheduler.selectUserPreferredAccount(ctx, preferredReq)
			if preferred != nil {
				decision.Layer = userPreferredAccountLayer
				decision.SelectedAccountID = preferred.Account.ID
				decision.SelectedAccountType = preferred.Account.Type
				return preferred, decision, nil
			}
		}

		excludedIDs = excludeUserPreferredAccount(ctx, groupID, excludedIDs)

		effectiveExcludedIDs := cloneExcludedAccountIDs(excludedIDs)
		var waitingSelection *AccountSelectionResult
		for {
			selection, err := s.selectAccountWithLoadAwareness(ctx, groupID, platform, legacySessionHash, requestedModel, effectiveExcludedIDs, requireCompact, requiredCapability, useUpstreamTokenCost, requiredTransport)
			if err != nil {
				if waitingSelection != nil && (errors.Is(err, ErrNoAvailableAccounts) || errors.Is(err, ErrNoAvailableCompactAccounts)) {
					applyLegacySelectionDecision(&decision, waitingSelection)
					return waitingSelection, decision, nil
				}
				return nil, decision, err
			}
			if selection == nil || selection.Account == nil {
				if waitingSelection != nil {
					applyLegacySelectionDecision(&decision, waitingSelection)
					return waitingSelection, decision, nil
				}
				return selection, decision, nil
			}
			transportCompatible := requiredTransport == OpenAIUpstreamTransportAny || requiredTransport == OpenAIUpstreamTransportHTTPSSE ||
				s.isOpenAIAccountTransportCompatible(selection.Account, requiredTransport)
			if transportCompatible && accountSupportsOpenAICapabilities(selection.Account, requiredCapability, requiredImageCapability) {
				if selection.Acquired || preferredObservation.preferredLatencyFallbackID == 0 {
					applyLegacySelectionDecision(&decision, selection)
					return selection, decision, nil
				}
				// A queued alternative is not yet usable. Try the rest of the
				// group before the latency fallback, retaining a wait plan if
				// the preference also cannot acquire a slot.
				if waitingSelection == nil {
					waitingSelection = selection
				}
			}
			if selection.ReleaseFunc != nil {
				selection.ReleaseFunc()
			}
			if effectiveExcludedIDs == nil {
				effectiveExcludedIDs = make(map[int64]struct{})
			}
			if _, exists := effectiveExcludedIDs[selection.Account.ID]; exists {
				return nil, decision, ErrNoAvailableAccounts
			}
			effectiveExcludedIDs[selection.Account.ID] = struct{}{}
		}
	}

	if s.checkChannelPricingRestriction(ctx, groupID, requestedModel) {
		slog.Warn("channel pricing restriction blocked request",
			"group_id", derefGroupID(groupID),
			"model", requestedModel)
		return nil, decision, fmt.Errorf("%w supporting model: %s (channel pricing restriction)", ErrNoAvailableAccounts, requestedModel)
	}

	var stickyAccountID int64
	if sessionHash != "" && s.cache != nil {
		if accountID, err := s.getStickySessionAccountID(ctx, groupID, sessionHash); err == nil && accountID > 0 {
			stickyAccountID = accountID
		}
	}
	stickyWeighted := s.isOpenAIAdvancedSchedulerStickyWeightedEnabled(ctx)
	pinnedAccountID, _ := ctx.Value(openAIPinnedRetryAccountContextKey{}).(int64)
	subscriptionPriority := s.isOpenAIAdvancedSchedulerSubscriptionPriorityEnabled(ctx)
	stickyPreviousAccountID := int64(0)
	if stickyWeighted && previousResponseCanMove && strings.TrimSpace(previousResponseID) != "" && platform == PlatformOpenAI {
		stickyPreviousAccountID = s.ResolveAccountIDByPreviousResponseIDForScheduler(ctx, groupID, previousResponseID, requestedModel, excludedIDs, requiredCapability, requireCompact)
	}

	return scheduler.Select(ctx, OpenAIAccountScheduleRequest{
		GroupID:                 groupID,
		Platform:                platform,
		SessionHash:             sessionHash,
		StickyAccountID:         stickyAccountID,
		GuardianParentAccountID: guardianParentAccountID,
		StickyPreviousAccountID: stickyPreviousAccountID,
		PinnedAccountID:         pinnedAccountID,
		StickyWeighted:          stickyWeighted,
		SubscriptionPriority:    subscriptionPriority,
		PreserveStickyBinding:   preserveStickyBinding,
		RequirePrivacySet:       s.openAIGroupRequiresPrivacySet(ctx, groupID),
		PreviousResponseID:      previousResponseID,
		PreviousResponseCanMove: previousResponseCanMove,
		UseUpstreamTokenCost:    useUpstreamTokenCost,
		RequestedModel:          requestedModel,
		RequiredTransport:       requiredTransport,
		RequiredCapability:      requiredCapability,
		RequiredImageCapability: requiredImageCapability,
		RequireCompact:          requireCompact,
		ExcludedIDs:             excludedIDs,
	})
}

func accountSupportsOpenAICapabilities(account *Account, requiredCapability OpenAIEndpointCapability, requiredImageCapability OpenAIImagesCapability) bool {
	if account == nil {
		return false
	}
	return account.SupportsOpenAIEndpointCapability(requiredCapability) &&
		account.SupportsOpenAIImageCapability(requiredImageCapability)
}

func cloneExcludedAccountIDs(excludedIDs map[int64]struct{}) map[int64]struct{} {
	if len(excludedIDs) == 0 {
		return nil
	}
	cloned := make(map[int64]struct{}, len(excludedIDs))
	for id := range excludedIDs {
		cloned[id] = struct{}{}
	}
	return cloned
}

func (s *OpenAIGatewayService) isOpenAIAccountTransportCompatible(account *Account, requiredTransport OpenAIUpstreamTransport) bool {
	if requiredTransport == OpenAIUpstreamTransportAny || requiredTransport == OpenAIUpstreamTransportHTTPSSE {
		return true
	}
	if s == nil || account == nil {
		return false
	}
	if requiredTransport == OpenAIUpstreamTransportResponsesWebsocketV2Ingress {
		if account.Platform == PlatformGrok {
			return true
		}
		if s.cfg == nil || !s.cfg.Gateway.OpenAIWS.ModeRouterV2Enabled {
			return s.getOpenAIWSProtocolResolver().Resolve(account).Transport == OpenAIUpstreamTransportResponsesWebsocketV2
		}
		mode := account.ResolveOpenAIResponsesWebSocketV2Mode(s.cfg.Gateway.OpenAIWS.IngressModeDefault)
		switch mode {
		case OpenAIWSIngressModeCtxPool, OpenAIWSIngressModePassthrough, OpenAIWSIngressModeHTTPBridge, OpenAIWSIngressModeShared, OpenAIWSIngressModeDedicated:
			return true
		default:
			return false
		}
	}
	return s.getOpenAIWSProtocolResolver().Resolve(account).Transport == requiredTransport
}

func (s *OpenAIGatewayService) ReportOpenAIAccountScheduleResult(account *Account, model string, success bool, firstTokenMs *int, observedErr ...error) bool {
	if account == nil {
		return false
	}
	if !success && account.Platform == PlatformOpenAI && len(observedErr) > 0 {
		var failoverErr *UpstreamFailoverError
		if errors.As(observedErr[0], &failoverErr) && s.preserveOpenAIAccountOn429(account, failoverErr.StatusCode) {
			return false
		}
	}
	accountID := account.ID
	healthTripped := false
	if s != nil && s.rateLimitService != nil {
		if success {
			s.rateLimitService.ObserveOpenAIAPIKeyHealthSuccess(context.Background(), account)
		} else if len(observedErr) > 0 && observedErr[0] != nil {
			healthTripped = s.rateLimitService.ObserveOpenAIAPIKeyHealthFailure(context.Background(), account, model, observedErr[0])
		}
	}
	if success {
		s.openaiOAuth429RetryStartedAt.Delete(openAI429RetryKey(accountID, model))
		s.clearOpenAIAccountModelTransientState(accountID, normalizeOpenAIAccountModelTransientModel(model))
	}
	scheduler := s.ensureOpenAIAccountScheduler()
	scheduler.ReportResult(accountID, model, success, firstTokenMs)
	return healthTripped
}

// ObserveOpenAIAccountHealthFailure records failures that cannot reach the
// scheduler-result path, for example after semantic response bytes were sent.
func (s *OpenAIGatewayService) ObserveOpenAIAccountHealthFailure(ctx context.Context, account *Account, model string, observedErr error) bool {
	if s == nil || s.rateLimitService == nil || account == nil || observedErr == nil {
		return false
	}
	return s.rateLimitService.ObserveOpenAIAPIKeyHealthFailure(ctx, account, model, observedErr)
}

func (s *OpenAIGatewayService) RecordOpenAIAccountSwitch() {
	scheduler := s.getOpenAIAccountScheduler(context.Background())
	if scheduler == nil {
		return
	}
	scheduler.ReportSwitch()
}

func (s *OpenAIGatewayService) SnapshotOpenAIAccountSchedulerMetrics() OpenAIAccountSchedulerMetricsSnapshot {
	scheduler := s.getOpenAIAccountScheduler(context.Background())
	if scheduler == nil {
		return OpenAIAccountSchedulerMetricsSnapshot{}
	}
	return scheduler.SnapshotMetrics()
}

func (s *OpenAIGatewayService) openAIWSSessionStickyTTL() time.Duration {
	if s != nil && s.cfg != nil && s.cfg.Gateway.OpenAIWS.StickySessionTTLSeconds > 0 {
		return time.Duration(s.cfg.Gateway.OpenAIWS.StickySessionTTLSeconds) * time.Second
	}
	return openaiStickySessionTTL
}

func (s *OpenAIGatewayService) openAIWSLBTopK() int {
	if s != nil && s.cfg != nil && s.cfg.Gateway.OpenAIWS.LBTopK > 0 {
		return s.cfg.Gateway.OpenAIWS.LBTopK
	}
	return 4
}

func (s *OpenAIGatewayService) openAIWSLBTopKForRequest(ctx context.Context) int {
	if policy, ok := openAIGroupSchedulerPolicyFromContext(ctx); ok {
		return policy.config.TopK
	}
	base := s.openAIWSLBTopK()
	settings := s.openAIAdvancedSchedulerRuntimeSettings(ctx)
	// DB 覆盖值与 stickyWeighted/subscriptionPriority 一样受总开关门控：
	// 关闭高级调度器后所有调用方（含管理页分数快照）都应回到配置/默认行为。
	if !settings.enabled {
		return base
	}
	if settings.lbTopKOverride > 0 {
		return settings.lbTopKOverride
	}
	return base
}

func (s *OpenAIGatewayService) openAIStickyEscapeConfig() openAIStickyEscapeConfig {
	if s != nil && s.cfg != nil {
		cfg := s.cfg.Gateway.OpenAIScheduler
		enabled := cfg.StickyEscapeEnabled
		if !enabled && cfg.StickyEscapeTTFTMs == 0 && cfg.StickyEscapeErrorRate == 0 {
			enabled = true
		}
		ttftMs := float64(cfg.StickyEscapeTTFTMs)
		if ttftMs <= 0 {
			ttftMs = 15000
		}
		errorRate := cfg.StickyEscapeErrorRate
		if errorRate < 0 || errorRate > 1 {
			errorRate = 0.5
		}
		if errorRate == 0 && cfg.StickyEscapeTTFTMs == 0 && cfg.StickyEscapeErrorRate == 0 {
			errorRate = 0.5
		}
		return openAIStickyEscapeConfig{
			enabled:   enabled,
			ttftMs:    ttftMs,
			errorRate: errorRate,
		}
	}
	return openAIStickyEscapeConfig{
		enabled:   true,
		ttftMs:    15000,
		errorRate: 0.5,
	}
}

func (s *OpenAIGatewayService) openAIWSSchedulerWeights() GatewayOpenAIWSSchedulerScoreWeightsView {
	if s != nil && s.cfg != nil {
		return GatewayOpenAIWSSchedulerScoreWeightsView{
			Priority:      s.cfg.Gateway.OpenAIWS.SchedulerScoreWeights.Priority,
			Load:          s.cfg.Gateway.OpenAIWS.SchedulerScoreWeights.Load,
			Queue:         s.cfg.Gateway.OpenAIWS.SchedulerScoreWeights.Queue,
			ErrorRate:     s.cfg.Gateway.OpenAIWS.SchedulerScoreWeights.ErrorRate,
			TTFT:          s.cfg.Gateway.OpenAIWS.SchedulerScoreWeights.TTFT,
			Reset:         s.cfg.Gateway.OpenAIWS.SchedulerScoreWeights.Reset,
			QuotaHeadroom: s.cfg.Gateway.OpenAIWS.SchedulerScoreWeights.QuotaHeadroom,
			UpstreamCost:  s.cfg.Gateway.OpenAIWS.SchedulerScoreWeights.UpstreamCost,
			CacheHitRate:  s.cfg.Gateway.OpenAIWS.SchedulerScoreWeights.CacheHitRate,
			Previous:      s.cfg.Gateway.OpenAIWS.SchedulerScoreWeights.PreviousResponse,
			SessionSticky: s.cfg.Gateway.OpenAIWS.SchedulerScoreWeights.SessionSticky,
		}
	}
	return GatewayOpenAIWSSchedulerScoreWeightsView{
		Priority:      0.5,
		Load:          1.5,
		Queue:         1.5,
		ErrorRate:     4.0,
		TTFT:          2.5,
		Reset:         0.2,
		QuotaHeadroom: 0.8,
		UpstreamCost:  1.5,
		CacheHitRate:  1.0,
		Previous:      0.3,
		SessionSticky: 0.1,
	}
}

func (s *OpenAIGatewayService) openAIWSSchedulerWeightsForRequest(ctx context.Context) GatewayOpenAIWSSchedulerScoreWeightsView {
	if policy, ok := openAIGroupSchedulerPolicyFromContext(ctx); ok {
		return groupOpenAISchedulerWeights(policy.config)
	}
	weights := s.openAIWSSchedulerWeights()
	settings := s.openAIAdvancedSchedulerRuntimeSettings(ctx)
	// 同 openAIWSLBTopKForRequest：总开关关闭时不应用 DB 覆盖值。
	if !settings.enabled {
		return weights
	}
	overridden := applyOpenAIAdvancedSchedulerWeightOverrides(weights, settings.weightOverrides)
	if !overridden.configWeights().IsValid() {
		return weights
	}
	return overridden
}

func applyOpenAIAdvancedSchedulerWeightOverrides(
	weights GatewayOpenAIWSSchedulerScoreWeightsView,
	overrides map[string]float64,
) GatewayOpenAIWSSchedulerScoreWeightsView {
	for key, value := range overrides {
		switch key {
		case "priority":
			weights.Priority = value
		case "load":
			weights.Load = value
		case "queue":
			weights.Queue = value
		case "error_rate":
			weights.ErrorRate = value
		case "ttft":
			weights.TTFT = value
		case "reset":
			weights.Reset = value
		case "quota_headroom":
			weights.QuotaHeadroom = value
		case "upstream_cost":
			weights.UpstreamCost = value
		case "cache_hit_rate":
			weights.CacheHitRate = value
		case "previous_response":
			weights.Previous = value
		case "session_sticky":
			weights.SessionSticky = value
		}
	}
	return weights
}

type GatewayOpenAIWSSchedulerScoreWeightsView struct {
	Priority  float64
	Load      float64
	Queue     float64
	ErrorRate float64
	TTFT      float64
	// Reset 倾向「会话窗口最早重置」的账号；0 表示关闭（默认）。
	Reset         float64
	QuotaHeadroom float64
	UpstreamCost  float64
	CacheHitRate  float64
	Previous      float64
	SessionSticky float64
}

func groupOpenAISchedulerWeights(config resolvedGroupOpenAISchedulerConfig) GatewayOpenAIWSSchedulerScoreWeightsView {
	return GatewayOpenAIWSSchedulerScoreWeightsView{
		Priority:      config.Priority,
		Load:          config.Load,
		Queue:         config.Queue,
		ErrorRate:     config.ErrorRate,
		TTFT:          config.TTFT,
		Reset:         config.Reset,
		QuotaHeadroom: config.QuotaHeadroom,
		UpstreamCost:  config.UpstreamCost,
		CacheHitRate:  config.CacheHitRate,
		Previous:      config.PreviousResponse,
		SessionSticky: config.SessionSticky,
	}
}

func (w GatewayOpenAIWSSchedulerScoreWeightsView) configWeights() config.GatewayOpenAIWSSchedulerScoreWeights {
	return config.GatewayOpenAIWSSchedulerScoreWeights{
		Priority:         w.Priority,
		Load:             w.Load,
		Queue:            w.Queue,
		ErrorRate:        w.ErrorRate,
		TTFT:             w.TTFT,
		Reset:            w.Reset,
		QuotaHeadroom:    w.QuotaHeadroom,
		UpstreamCost:     w.UpstreamCost,
		CacheHitRate:     w.CacheHitRate,
		PreviousResponse: w.Previous,
		SessionSticky:    w.SessionSticky,
	}
}

type OpenAIAccountSchedulerScoreSnapshot struct {
	BaseScore             float64
	StickyScore           float64
	StickyScoreInfinity   bool
	StickyWeightedEnabled bool
}

func (s *RateLimitService) BuildOpenAIAccountSchedulerScoreSnapshot(
	ctx context.Context,
	accounts []*Account,
	loadMap map[int64]*AccountLoadInfo,
	groupID *int64,
) map[int64]OpenAIAccountSchedulerScoreSnapshot {
	return s.BuildOpenAIAccountSchedulerScoreSnapshotForGroup(ctx, accounts, loadMap, groupID, nil)
}

func (s *RateLimitService) BuildOpenAIAccountSchedulerScoreSnapshotForGroup(
	ctx context.Context,
	accounts []*Account,
	loadMap map[int64]*AccountLoadInfo,
	groupID *int64,
	schedulerGroup *Group,
) map[int64]OpenAIAccountSchedulerScoreSnapshot {
	gateway := &OpenAIGatewayService{cfg: nil, rateLimitService: s}
	if s != nil {
		gateway.cfg = s.cfg
	}
	if schedulerGroup != nil {
		// The admin score preview must use the same account-type admission rule as
		// request routing. Otherwise an API-key account can appear to be eligible
		// for an OAuth-only group merely because a diagnostic score was calculated.
		ctx = withGroupOAuthOnlyFilter(ctx, schedulerGroup)
		if groupRequiresOAuthOnlyFilter(schedulerGroup) {
			eligible := make([]*Account, 0, len(accounts))
			for _, account := range accounts {
				if accountAllowedByGroupOAuthOnlyFilter(ctx, account) {
					eligible = append(eligible, account)
				}
			}
			accounts = eligible
		}
		if policy, ok := gateway.resolveOpenAIGroupSchedulerPolicy(ctx, schedulerGroup); ok {
			ctx = context.WithValue(ctx, openAIGroupSchedulerPolicyContextKey{}, policy)
		}
		downstream := schedulerGroup.RateMultiplier * schedulerGroup.PeakMultiplierAt(time.Now())
		allowUnknown := usesDefaultGroupCostCeiling(schedulerGroup, schedulerGroup, false)
		if threshold, active := resolveGroupAccountCostThreshold(schedulerGroup, schedulerGroup, downstream, false); active {
			eligible := make([]*Account, 0, len(accounts))
			for _, account := range accounts {
				rate, valid := profitControlAccountRate(account)
				if (!valid && allowUnknown) || (valid && !profitControlOverThreshold(rate, threshold)) {
					eligible = append(eligible, account)
				}
			}
			accounts = eligible
		}
	}
	oauthSchedulingRateMultiplier := gateway.openAIOAuthSchedulingRateMultiplier(ctx)
	return buildOpenAIAccountSchedulerScoreSnapshot(
		accounts,
		loadMap,
		gateway.openAIWSSchedulerWeightsForRequest(ctx),
		gateway.isOpenAIAdvancedSchedulerStickyWeightedEnabled(ctx),
		oauthSchedulingRateMultiplier,
		groupID,
	)
}

func BuildOpenAIAccountSchedulerScoreSnapshot(
	accounts []*Account,
	loadMap map[int64]*AccountLoadInfo,
	groupID *int64,
) map[int64]OpenAIAccountSchedulerScoreSnapshot {
	gateway := &OpenAIGatewayService{}
	return buildOpenAIAccountSchedulerScoreSnapshot(accounts, loadMap, gateway.openAIWSSchedulerWeights(), false, parseOpenAIOAuthSchedulingRateMultiplier(nil), groupID)
}

func buildOpenAIAccountSchedulerScoreSnapshot(
	accounts []*Account,
	loadMap map[int64]*AccountLoadInfo,
	weights GatewayOpenAIWSSchedulerScoreWeightsView,
	stickyWeightedEnabled bool,
	oauthSchedulingRateMultiplier *float64,
	groupID *int64,
) map[int64]OpenAIAccountSchedulerScoreSnapshot {
	if len(accounts) == 0 {
		return nil
	}
	candidates := make([]openAIAccountCandidateScore, 0, len(accounts))
	for _, account := range accounts {
		if account == nil {
			continue
		}
		loadInfo := loadMap[account.ID]
		if loadInfo == nil {
			loadInfo = &AccountLoadInfo{AccountID: account.ID}
		}
		candidates = append(candidates, openAIAccountCandidateScore{
			account:   account,
			loadInfo:  loadInfo,
			errorRate: 0,
			ttft:      0,
			hasTTFT:   false,
		})
	}
	if len(candidates) == 0 {
		return nil
	}

	minPriority, maxPriority := openAIAccountSchedulingPriority(candidates[0].account, groupID), openAIAccountSchedulingPriority(candidates[0].account, groupID)
	maxWaiting := 1
	for i := range candidates {
		candidate := &candidates[i]
		candidate.priority = openAIAccountSchedulingPriority(candidate.account, groupID)
		if candidate.priority < minPriority {
			minPriority = candidate.priority
		}
		if candidate.priority > maxPriority {
			maxPriority = candidate.priority
		}
		if candidate.loadInfo.WaitingCount > maxWaiting {
			maxWaiting = candidate.loadInfo.WaitingCount
		}
	}

	minResetRemaining, maxResetRemaining := 0.0, 0.0
	hasResetSample := false
	now := time.Now()
	upstreamCostFactors := map[int64]float64(nil)
	if weights.UpstreamCost > 0 {
		accounts := make([]*Account, 0, len(candidates))
		for _, candidate := range candidates {
			accounts = append(accounts, candidate.account)
		}
		upstreamCostFactors = openAIUpstreamCostFactors(accounts, now, oauthSchedulingRateMultiplier)
	}
	if weights.Reset > 0 {
		for _, candidate := range candidates {
			end, ok := openAISchedulingResetWindowEnd(candidate.account, now)
			if !ok {
				continue
			}
			remaining := end.Sub(now).Seconds()
			if !hasResetSample {
				minResetRemaining, maxResetRemaining = remaining, remaining
				hasResetSample = true
				continue
			}
			if remaining < minResetRemaining {
				minResetRemaining = remaining
			}
			if remaining > maxResetRemaining {
				maxResetRemaining = remaining
			}
		}
	}

	bestBaseScore := -math.MaxFloat64
	for i := range candidates {
		candidate := &candidates[i]
		priorityFactor := 1.0
		if maxPriority > minPriority {
			priorityFactor = 1 - float64(candidate.priority-minPriority)/float64(maxPriority-minPriority)
		}
		loadFactor := 1 - clamp01(float64(candidate.loadInfo.LoadRate)/100.0)
		queueFactor := 1 - clamp01(float64(candidate.loadInfo.WaitingCount)/float64(maxWaiting))
		errorFactor := 1.0
		ttftFactor := 0.5
		resetFactor := 0.0
		if weights.Reset > 0 && hasResetSample {
			if end, ok := openAISchedulingResetWindowEnd(candidate.account, now); ok {
				if maxResetRemaining > minResetRemaining {
					resetFactor = 1 - clamp01((end.Sub(now).Seconds()-minResetRemaining)/(maxResetRemaining-minResetRemaining))
				} else {
					resetFactor = 1
				}
			}
		}
		quotaHeadroomFactor := 0.0
		if weights.QuotaHeadroom > 0 {
			quotaHeadroomFactor = openAIQuotaHeadroomFactor(candidate.account, now)
		}
		upstreamCostFactor := openAIUpstreamCostNeutralFactor
		if factor, ok := upstreamCostFactors[candidate.account.ID]; ok {
			upstreamCostFactor = factor
		}
		candidate.baseScore = weights.Priority*priorityFactor +
			weights.Load*loadFactor +
			weights.Queue*queueFactor +
			weights.ErrorRate*errorFactor +
			weights.TTFT*ttftFactor +
			weights.Reset*resetFactor +
			weights.QuotaHeadroom*quotaHeadroomFactor +
			weights.UpstreamCost*(upstreamCostFactor-openAIUpstreamCostNeutralFactor)
		if candidate.baseScore > bestBaseScore {
			bestBaseScore = candidate.baseScore
		}
	}

	result := make(map[int64]OpenAIAccountSchedulerScoreSnapshot, len(candidates))
	for _, candidate := range candidates {
		score := OpenAIAccountSchedulerScoreSnapshot{
			BaseScore:             candidate.baseScore,
			StickyWeightedEnabled: stickyWeightedEnabled,
			StickyScoreInfinity:   !stickyWeightedEnabled,
		}
		if stickyWeightedEnabled {
			score.StickyScore = candidate.baseScore
			if openAIWeightedStickyWithinScoreGap(candidate.baseScore, bestBaseScore) {
				score.StickyScore += weights.Previous + weights.SessionSticky
			}
		}
		result[candidate.account.ID] = score
	}
	return result
}

func openAIUpstreamCostFactors(accounts []*Account, now time.Time, oauthSchedulingRateMultiplier *float64) map[int64]float64 {
	type rateSample struct {
		accountID int64
		rate      float64
	}

	factors := make(map[int64]float64, len(accounts))
	samples := make([]rateSample, 0, len(accounts))
	eligibleCount := 0
	for _, account := range accounts {
		if account == nil {
			continue
		}
		factors[account.ID] = openAIUpstreamCostNeutralFactor
		if !account.IsOpenAIApiKey() && !account.IsOpenAIOAuthLike() {
			continue
		}
		eligibleCount++
		if rate, ok := openAISchedulingRate(account, now, oauthSchedulingRateMultiplier); ok {
			samples = append(samples, rateSample{accountID: account.ID, rate: rate})
		}
	}
	if len(samples) < 2 || eligibleCount == 0 {
		return factors
	}

	allEqual := true
	positiveLogs := make([]float64, 0, len(samples))
	for i, sample := range samples {
		if i > 0 && sample.rate != samples[0].rate {
			allEqual = false
		}
		if sample.rate > 0 {
			positiveLogs = append(positiveLogs, math.Log(sample.rate))
		}
	}
	if allEqual || len(positiveLogs) == 0 {
		return factors
	}

	sort.Float64s(positiveLogs)
	middle := len(positiveLogs) / 2
	medianLog := positiveLogs[middle]
	if len(positiveLogs)%2 == 0 {
		medianLog = (positiveLogs[middle-1] + positiveLogs[middle]) / 2
	}
	center := math.Exp(medianLog)
	if center <= 0 || math.IsNaN(center) || math.IsInf(center, 0) {
		return factors
	}

	coverage := float64(len(samples)) / float64(eligibleCount)
	for _, sample := range samples {
		rawFactor := 1.0
		if sample.rate > 0 {
			rawFactor = 1 / (1 + sample.rate/center)
		}
		factors[sample.accountID] = clamp01(openAIUpstreamCostNeutralFactor + coverage*(rawFactor-openAIUpstreamCostNeutralFactor))
	}
	return factors
}

type openAILegacyUpstreamRateOrder struct {
	enabled bool
	rates   map[int64]float64
}

func newOpenAILegacyUpstreamRateOrder(accounts []*Account, now time.Time, oauthSchedulingRateMultiplier *float64) openAILegacyUpstreamRateOrder {
	rates := make(map[int64]float64, len(accounts))
	var first float64
	distinct := false
	for _, account := range accounts {
		if account == nil {
			continue
		}
		// 与 openAIUpstreamCostFactors 使用同一道平台门控：只有 OpenAI 平台账号
		// 的倍率参与 legacy 低倍率优先排序。上游自报倍率来自中转方，不能让它对
		// 其他平台的调度产生影响——否则自报低价即可吸走流量，而实际结算走本地倍率。
		if !account.IsOpenAIApiKey() && !account.IsOpenAIOAuthLike() {
			continue
		}
		rate, ok := openAISchedulingRate(account, now, oauthSchedulingRateMultiplier)
		if !ok {
			continue
		}
		if len(rates) == 0 {
			first = rate
		} else if rate != first {
			distinct = true
		}
		rates[account.ID] = rate
	}
	return openAILegacyUpstreamRateOrder{enabled: len(rates) >= 2 && distinct, rates: rates}
}

func openAISchedulingRate(account *Account, now time.Time, oauthSchedulingRateMultiplier *float64) (float64, bool) {
	if account == nil || (!account.IsOpenAIApiKey() && !account.IsOpenAIOAuthLike()) {
		return 0, false
	}
	if account.IsOpenAIOAuthLike() {
		if rate := oauthSchedulingRateMultiplier; rate != nil && *rate >= 0 && !math.IsNaN(*rate) && !math.IsInf(*rate, 0) {
			return *rate, true
		}
	}
	if rate, ok := openAICalibratedFreshUpstreamBillingRate(account, now); ok {
		return rate, true
	}
	rate := account.BillingRateMultiplier()
	return rate, rate >= 0 && !math.IsNaN(rate) && !math.IsInf(rate, 0)
}

func openAICalibratedFreshUpstreamBillingRate(account *Account, now time.Time) (float64, bool) {
	rate, ok := openAIFreshUpstreamBillingRate(account, now)
	if !ok {
		return 0, false
	}
	rate *= upstreamBillingProbeRateCalibration(account)
	return rate, rate >= 0 && !math.IsNaN(rate) && !math.IsInf(rate, 0)
}

// compare returns -1 when a should be selected before b, 1 when b should be
// selected first, and 0 when the rate signal does not distinguish them.
func (o openAILegacyUpstreamRateOrder) compare(a, b *Account) int {
	if !o.enabled || a == nil || b == nil {
		return 0
	}
	aRate, aKnown := o.rates[a.ID]
	bRate, bKnown := o.rates[b.ID]
	if aKnown != bKnown {
		if aKnown {
			return -1
		}
		return 1
	}
	if !aKnown || aRate == bRate {
		return 0
	}
	if aRate < bRate {
		return -1
	}
	return 1
}

func openAIFreshUpstreamBillingRate(account *Account, now time.Time) (float64, bool) {
	if !isUpstreamBillingProbeAccount(account) {
		return 0, false
	}
	snapshot := decodeUpstreamBillingProbeSnapshot(account.Extra)
	if snapshot == nil || (snapshot.Status != UpstreamBillingProbeStatusOK && snapshot.Status != UpstreamBillingProbeStatusFailed) ||
		snapshot.ReceivedAt == nil || snapshot.ReceivedAt.IsZero() {
		return 0, false
	}
	receivedAt := *snapshot.ReceivedAt
	freshUntil := snapshot.FreshUntil
	if freshUntil == nil && snapshot.Status == UpstreamBillingProbeStatusOK {
		interval := snapshot.NextProbeAt.Sub(receivedAt)
		if interval > 0 {
			freshUntil = probeTimePtr(receivedAt.Add(2 * interval))
		}
	}
	if freshUntil == nil || !freshUntil.After(receivedAt) || now.Before(receivedAt) || now.After(*freshUntil) {
		return 0, false
	}
	return upstreamBillingRateAt(snapshot.Data, now)
}

func openAIQuotaHeadroomFactor(account *Account, now time.Time) float64 {
	if account == nil || len(account.Extra) == 0 || openAIQuotaHeadroomSnapshotStale(account.Extra, now) {
		return openAIQuotaHeadroomNeutralFactor
	}
	window5h, window7d := openAICanonicalQuotaWindows(account.Extra, now)
	if !window7d.hasUsed || window7d.reset {
		return openAIQuotaHeadroomNeutralFactor
	}

	factor := 1 - clamp01(window7d.usedPercent/100)
	if window5h.hasUsed && !window5h.reset {
		remaining := 1 - clamp01(window5h.usedPercent/100)
		if remaining < openAIQuotaHeadroomSecondaryLowRemain {
			factor *= openAIQuotaHeadroomNeutralFactor
		}
	}
	return factor
}

type openAICanonicalQuotaWindow struct {
	usedPercent float64
	hasUsed     bool
	reset       bool
}

// 规范字段优先；历史原始字段复用写入端 Normalize 的窗口分类，不能固定把 primary 当作 7d。
func openAICanonicalQuotaWindows(extra map[string]any, now time.Time) (window5h, window7d openAICanonicalQuotaWindow) {
	if used, ok := resolveAccountExtraNumber(extra, "codex_5h_used_percent"); ok {
		window5h = openAICanonicalQuotaWindow{usedPercent: used, hasUsed: true, reset: openAIQuotaWindowReset(extra, "5h", now)}
	}
	if used, ok := resolveAccountExtraNumber(extra, "codex_7d_used_percent"); ok {
		window7d = openAICanonicalQuotaWindow{usedPercent: used, hasUsed: true, reset: openAIQuotaWindowReset(extra, "7d", now)}
	}
	if window5h.hasUsed && window7d.hasUsed {
		return window5h, window7d
	}

	snapshot := &OpenAICodexUsageSnapshot{}
	if used, ok := resolveAccountExtraNumber(extra, "codex_primary_used_percent"); ok {
		snapshot.PrimaryUsedPercent = &used
	}
	if used, ok := resolveAccountExtraNumber(extra, "codex_secondary_used_percent"); ok {
		snapshot.SecondaryUsedPercent = &used
	}
	if minutes := parseExtraInt(extra["codex_primary_window_minutes"]); minutes > 0 {
		snapshot.PrimaryWindowMinutes = &minutes
	}
	if minutes := parseExtraInt(extra["codex_secondary_window_minutes"]); minutes > 0 {
		snapshot.SecondaryWindowMinutes = &minutes
	}
	normalized := snapshot.Normalize()
	if normalized == nil {
		return window5h, window7d
	}
	fromRaw := func(used *float64) openAICanonicalQuotaWindow {
		if used == nil {
			return openAICanonicalQuotaWindow{}
		}
		// Normalize 保留原始字段指针，据此配对同一个窗口的用量和重置时间。
		window := "secondary"
		if used == snapshot.PrimaryUsedPercent {
			window = "primary"
		}
		return openAICanonicalQuotaWindow{usedPercent: *used, hasUsed: true, reset: openAIQuotaWindowReset(extra, window, now)}
	}
	if !window5h.hasUsed {
		window5h = fromRaw(normalized.Used5hPercent)
	}
	if !window7d.hasUsed {
		window7d = fromRaw(normalized.Used7dPercent)
	}
	return window5h, window7d
}

func openAISchedulingResetWindowEnd(account *Account, now time.Time) (time.Time, bool) {
	if account == nil {
		return time.Time{}, false
	}
	if end, ok := openAICodexWindowResetAt(account.Extra, "5h"); ok && now.Before(end) {
		return end, true
	}
	if end := account.SessionWindowEnd; end != nil && now.Before(*end) {
		return *end, true
	}
	return time.Time{}, false
}

func openAIQuotaHeadroomSnapshotStale(extra map[string]any, now time.Time) bool {
	updatedRaw, ok := extra["codex_usage_updated_at"]
	if !ok {
		return true
	}
	updatedAt, err := parseTime(fmt.Sprint(updatedRaw))
	if err != nil {
		return true
	}
	return now.Sub(updatedAt) >= openAIQuotaHeadroomSnapshotStaleAfter
}

func clamp01(value float64) float64 {
	switch {
	case value < 0:
		return 0
	case value > 1:
		return 1
	default:
		return value
	}
}

func calcLoadSkewByMoments(sum float64, sumSquares float64, count int) float64 {
	if count <= 1 {
		return 0
	}
	mean := sum / float64(count)
	variance := sumSquares/float64(count) - mean*mean
	if variance < 0 {
		variance = 0
	}
	return math.Sqrt(variance)
}
