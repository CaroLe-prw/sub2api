package repository

import (
	"context"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
)

// GetSchedulerFirstOutputEvents restores the last three measured real requests
// per account/model. This deliberately excludes synthetic probes and unmeasured
// calls: neither is evidence of three slow user requests.
func (r *usageLogRepository) GetSchedulerFirstOutputEvents(ctx context.Context, since time.Time) ([]service.ChannelMonitorUserTrafficEvent, error) {
	rows, err := r.sql.QueryContext(ctx, `
		WITH measured AS (
			SELECT id, account_id,
			       lower(COALESCE(NULLIF(TRIM(upstream_model), ''), NULLIF(TRIM(requested_model), ''), NULLIF(TRIM(model), ''), '')) AS model,
			       first_token_ms, created_at
			FROM usage_logs
			WHERE created_at >= $1 AND account_id > 0 AND user_id > 0
			  AND request_type NOT IN (4, 6) AND first_token_ms > 0
		), ranked AS (
			SELECT *, ROW_NUMBER() OVER (PARTITION BY account_id, model ORDER BY created_at DESC, id DESC) AS rn
			FROM measured
		)
		SELECT account_id, model, first_token_ms, created_at
		FROM ranked WHERE rn <= 3
		ORDER BY account_id, model, created_at ASC, id ASC
	`, since.UTC())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var events []service.ChannelMonitorUserTrafficEvent
	for rows.Next() {
		event := service.ChannelMonitorUserTrafficEvent{Status: "success"}
		if err := rows.Scan(&event.AccountID, &event.Model, &event.TTFTMs, &event.CreatedAt); err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	return events, rows.Err()
}

// GetOpenAISchedulerHealthSnapshots returns a small account/model aggregate for
// scheduler startup and periodic hydration. Error rows are deliberately scoped
// to provider-owned upstream failures; request validation, auth, policy and
// client-cancelled rows are not channel-health evidence.
func (r *usageLogRepository) GetOpenAISchedulerHealthSnapshots(
	ctx context.Context,
	since time.Time,
) ([]service.OpenAISchedulerHealthSnapshot, error) {
	return r.GetSchedulerUserTrafficSnapshots(ctx, since, nil)
}

// GetSchedulerUserTrafficSnapshots returns account/model health evidence from
// real user requests, optionally restricted to the accounts visible on the
// current admin page. Persisted input_tokens excludes cache reads and writes;
// summing all three reconstructs the prompt-token denominator for cache rates.
// Scheduler TTFT evidence decays each measured request from its original time;
// refreshing this snapshot must not make old measurements appear fresh.
func (r *usageLogRepository) GetSchedulerUserTrafficSnapshots(
	ctx context.Context,
	since time.Time,
	accountIDs []int64,
) ([]service.OpenAISchedulerHealthSnapshot, error) {
	now := time.Now().UTC()
	rows, err := r.sql.QueryContext(ctx, `
		WITH successes AS (
			SELECT account_id,
			       lower(COALESCE(NULLIF(TRIM(upstream_model), ''), NULLIF(TRIM(requested_model), ''), NULLIF(TRIM(model), ''), '')) AS model,
			       COUNT(*)::bigint AS success_count,
			       AVG(first_token_ms) FILTER (WHERE first_token_ms > 0)::float8 AS avg_ttft_ms,
			       MAX(created_at) AS last_success_at,
			       SUM(GREATEST(cache_read_tokens, 0)::bigint)::bigint AS cache_read_tokens,
			       SUM(GREATEST(input_tokens, 0)::bigint + GREATEST(cache_creation_tokens, 0)::bigint + GREATEST(cache_read_tokens, 0)::bigint)::bigint AS cache_eligible_tokens,
			       COUNT(*) FILTER (WHERE input_tokens > 0 OR cache_creation_tokens > 0 OR cache_read_tokens > 0)::bigint AS cache_sample_count,
			       MAX(created_at) FILTER (WHERE input_tokens > 0 OR cache_creation_tokens > 0 OR cache_read_tokens > 0) AS last_cache_sample_at,
			       COUNT(*) FILTER (WHERE first_token_ms > 0 AND created_at <= $3)::bigint AS ttft_sample_count,
			       MAX(created_at) FILTER (WHERE first_token_ms > 0 AND created_at <= $3) AS last_ttft_sample_at,
			       SUM(first_token_ms::float8 * ttft_weight) / NULLIF(SUM(ttft_weight), 0) AS weighted_ttft_ms,
			       SUM(ttft_weight) AS ttft_effective_samples
			FROM usage_logs
			CROSS JOIN LATERAL (
				SELECT CASE WHEN first_token_ms > 0 AND created_at <= $3
				       THEN EXP(-LN(2.0) * EXTRACT(EPOCH FROM ($3::timestamptz - created_at))::float8 / $4::float8)
				       ELSE 0::float8 END AS ttft_weight
			) ttft
			WHERE created_at >= $1 AND account_id > 0
			  AND user_id > 0 AND request_type NOT IN (4, 6)
			  AND (COALESCE(cardinality($2::bigint[]), 0) = 0 OR account_id = ANY($2::bigint[]))
			GROUP BY 1, 2
		), failures AS (
			SELECT account_id,
			       lower(COALESCE(NULLIF(TRIM(upstream_model), ''), NULLIF(TRIM(requested_model), ''), NULLIF(TRIM(model), ''), '')) AS model,
			       COUNT(DISTINCT COALESCE(NULLIF(request_id, ''), 'error:' || id::text))::bigint AS failure_count,
			       MAX(created_at) AS last_failure_at
			FROM ops_error_logs
			WHERE created_at >= $1
			  AND account_id IS NOT NULL AND account_id > 0
			  AND user_id IS NOT NULL AND user_id > 0
			  AND COALESCE(request_type, 0) NOT IN (4, 6)
			  AND (COALESCE(cardinality($2::bigint[]), 0) = 0 OR account_id = ANY($2::bigint[]))
			  AND error_phase = 'upstream'
			  AND error_owner = 'provider'
			  AND NOT (COALESCE(platform, '') = 'openai' AND COALESCE(upstream_status_code, status_code, 0) = 429)
			  AND COALESCE(upstream_status_code, status_code, 0) NOT IN (400, 401, 403, 404, 409, 422, 499)
			  AND lower(COALESCE(error_type, '')) NOT IN ('cyber_policy', 'client_cancelled', 'invalid_request')
			GROUP BY 1, 2
		)
		SELECT COALESCE(s.account_id, f.account_id), COALESCE(s.model, f.model),
		       COALESCE(s.success_count, 0), COALESCE(f.failure_count, 0), s.avg_ttft_ms,
		       s.last_success_at, f.last_failure_at,
		       COALESCE(s.cache_read_tokens, 0), COALESCE(s.cache_eligible_tokens, 0),
		       COALESCE(s.cache_sample_count, 0), s.last_cache_sample_at,
		       COALESCE(s.ttft_sample_count, 0), s.last_ttft_sample_at,
		       s.weighted_ttft_ms, COALESCE(s.ttft_effective_samples, 0)
		FROM successes s
		FULL OUTER JOIN failures f ON f.account_id = s.account_id AND f.model = s.model
		ORDER BY 1, 2
	`, since.UTC(), pq.Array(accountIDs), now, service.SchedulerTTFTHalfLife.Seconds())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	result := make([]service.OpenAISchedulerHealthSnapshot, 0)
	for rows.Next() {
		var item service.OpenAISchedulerHealthSnapshot
		if err := rows.Scan(
			&item.AccountID, &item.Model, &item.SuccessCount, &item.FailureCount, &item.AvgTTFTMs,
			&item.LastSuccessAt, &item.LastFailureAt,
			&item.CacheReadTokens, &item.CacheEligibleTokens, &item.CacheSampleCount, &item.LastCacheSampleAt,
			&item.TTFTSampleCount, &item.LastTTFTSampleAt, &item.WeightedTTFTMs, &item.TTFTEffectiveSamples,
		); err != nil {
			return nil, err
		}
		item.TTFTObservedAt = now
		result = append(result, item)
	}
	return result, rows.Err()
}

// GetSchedulerUserTrafficEvents returns the most recent real user requests per
// account/model. Successes and provider-owned upstream failures use the same
// health-evidence filters as GetSchedulerUserTrafficSnapshots.
func (r *usageLogRepository) GetSchedulerUserTrafficEvents(
	ctx context.Context,
	since time.Time,
	accountIDs []int64,
	limitPerModel int,
) ([]service.ChannelMonitorUserTrafficEvent, error) {
	if limitPerModel <= 0 {
		limitPerModel = 60
	}
	rows, err := r.sql.QueryContext(ctx, `
		WITH success_events AS (
			SELECT 'usage:' || u.id::text AS event_id,
			       u.account_id,
			       lower(COALESCE(NULLIF(TRIM(u.upstream_model), ''), NULLIF(TRIM(u.requested_model), ''), NULLIF(TRIM(u.model), ''), '')) AS model,
			       'success'::text AS status,
			       u.first_token_ms::bigint AS ttft_ms,
			       u.duration_ms::bigint AS latency_ms,
			       u.created_at
			FROM usage_logs u
			WHERE u.created_at >= $1 AND u.account_id > 0
			  AND u.user_id > 0 AND u.request_type NOT IN (4, 6)
			  AND (COALESCE(cardinality($2::bigint[]), 0) = 0 OR u.account_id = ANY($2::bigint[]))
		), failure_events AS (
			SELECT DISTINCT ON (
				e.account_id,
				lower(COALESCE(NULLIF(TRIM(e.upstream_model), ''), NULLIF(TRIM(e.requested_model), ''), NULLIF(TRIM(e.model), ''), '')),
				COALESCE(NULLIF(e.request_id, ''), 'error:' || e.id::text)
			)
			       'error:' || e.id::text AS event_id,
			       e.account_id,
			       lower(COALESCE(NULLIF(TRIM(e.upstream_model), ''), NULLIF(TRIM(e.requested_model), ''), NULLIF(TRIM(e.model), ''), '')) AS model,
			       'failed'::text AS status,
			       e.time_to_first_token_ms AS ttft_ms,
			       e.duration_ms::bigint AS latency_ms,
			       e.created_at
			FROM ops_error_logs e
			WHERE e.created_at >= $1
			  AND e.account_id IS NOT NULL AND e.account_id > 0
			  AND e.user_id IS NOT NULL AND e.user_id > 0
			  AND COALESCE(e.request_type, 0) NOT IN (4, 6)
			  AND (COALESCE(cardinality($2::bigint[]), 0) = 0 OR e.account_id = ANY($2::bigint[]))
			  AND e.error_phase = 'upstream'
			  AND e.error_owner = 'provider'
			  AND NOT (COALESCE(e.platform, '') = 'openai' AND COALESCE(e.upstream_status_code, e.status_code, 0) = 429)
			  AND COALESCE(e.upstream_status_code, e.status_code, 0) NOT IN (400, 401, 403, 404, 409, 422, 499)
			  AND lower(COALESCE(e.error_type, '')) NOT IN ('cyber_policy', 'client_cancelled', 'invalid_request')
			ORDER BY e.account_id,
			         lower(COALESCE(NULLIF(TRIM(e.upstream_model), ''), NULLIF(TRIM(e.requested_model), ''), NULLIF(TRIM(e.model), ''), '')),
			         COALESCE(NULLIF(e.request_id, ''), 'error:' || e.id::text),
			         e.created_at DESC,
			         e.id DESC
		), ranked AS (
			SELECT combined.*,
			       ROW_NUMBER() OVER (
				   PARTITION BY combined.account_id, combined.model
				   ORDER BY combined.created_at DESC, combined.event_id DESC
			       ) AS row_number
			FROM (
				SELECT * FROM success_events
				UNION ALL
				SELECT * FROM failure_events
			) combined
		)
		SELECT event_id, account_id, model, status, ttft_ms, latency_ms, created_at
		FROM ranked
		WHERE row_number <= $3
		ORDER BY account_id, model, created_at ASC, event_id ASC
	`, since.UTC(), pq.Array(accountIDs), limitPerModel)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	result := make([]service.ChannelMonitorUserTrafficEvent, 0)
	for rows.Next() {
		var item service.ChannelMonitorUserTrafficEvent
		if err := rows.Scan(
			&item.ID,
			&item.AccountID,
			&item.Model,
			&item.Status,
			&item.TTFTMs,
			&item.LatencyMs,
			&item.CreatedAt,
		); err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, rows.Err()
}
