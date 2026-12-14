package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type SIWCRefreshFailure struct {
	HTTPStatus int
	Code       string
	Permanent  bool
	RetryAfter time.Duration
}

func (e *SIWCRefreshFailure) Error() string {
	return "SIWC token refresh failed; credentials retained"
}

func NewSIWCRefreshFailure(status int, body []byte, retryHeader string) error {
	raw, code := siwcRefreshEnvelopeSignal(body)
	e := &SIWCRefreshFailure{HTTPStatus: status, Code: code, RetryAfter: 5 * time.Second}
	if status == http.StatusBadRequest || status == http.StatusUnauthorized || status == http.StatusForbidden {
		switch code {
		case "requires_relogin", "account_deactivated", "account_deleted", "account_retired", "authorization_denied", "security_check", "mfa_required", "phone_verification_required":
			e.Permanent = true
		}
		switch raw {
		case "invalid_client", "unauthorized_client", "invalid_scope":
			e.Permanent = true
			e.Code = raw
		}
	}
	if e.Code == "unknown" {
		switch {
		case status == 0:
			e.Code = "transport_error"
		case status == http.StatusTooManyRequests:
			e.Code = "rate_limited"
		case status >= 500:
			e.Code = "service_error"
		}
	}
	if seconds, err := strconv.Atoi(strings.TrimSpace(retryHeader)); err == nil && seconds > 0 {
		e.RetryAfter = time.Duration(min(seconds, 3600)) * time.Second
	} else if at, err := http.ParseTime(retryHeader); err == nil {
		e.RetryAfter = time.Until(at)
	}
	if e.RetryAfter < 5*time.Second {
		e.RetryAfter = 5 * time.Second
	}
	if e.RetryAfter > time.Hour {
		e.RetryAfter = time.Hour
	}
	return e
}

func siwcRefreshCode(code string) string {
	switch code {
	case "phone_verification_required", "phone_number_required":
		return "phone_verification_required"
	case "account_deactivated", "account_banned", "account_disabled":
		return "account_deactivated"
	case "account_deleted":
		return "account_deleted"
	case "account_retired":
		return "account_retired"
	case "auth_failed", "invalid_token", "token_invalid", "requires_relogin", "invalid_grant", "revoked",
		"token_invalidated", "token_revoked", "refresh_token_reused", "refresh_token_invalidated",
		"invalid_refresh_token", "token_expired", "app_session_terminated", "session_unavailable":
		return "requires_relogin"
	case "totp_rejected", "mfa_required", "otp_required", "email_verification_required", "interaction_required":
		return "mfa_required"
	case "security_check", "security_check_required", "challenge_required", "session_blocked_by_cyber_policy", "cyber_policy":
		return "security_check"
	case "access_denied", "authorization_denied", "permission_denied":
		return "authorization_denied"
	case "rate_limit_exceeded", "rate_limit_error", "rate_limited", "too_many_requests":
		return "rate_limited"
	case "timeout", "request_timeout", "idle_timeout":
		return "timeout"
	case "transport_error", "connection_error", "proxy_unavailable":
		return "transport_error"
	case "server_error", "service_unavailable", "service_error":
		return "service_error"
	}
	return "unknown"
}

func siwcRefreshEnvelopeSignal(body []byte) (string, string) {
	fields, ok := siwcRefreshEnvelopeObject(body)
	if !ok {
		return "", "unknown"
	}
	var oauthCode string
	if json.Unmarshal(fields["error"], &oauthCode) == nil {
		return oauthCode, siwcRefreshCode(oauthCode)
	}
	fields, ok = siwcRefreshEnvelopeObject(fields["error"])
	if !ok {
		return "", "unknown"
	}
	value := func(key string) string {
		var text string
		_ = json.Unmarshal(fields[key], &text)
		return text
	}
	if _, exists := fields["code"]; exists {
		code := value("code")
		return code, siwcRefreshCode(code)
	}
	if kind := value("type"); siwcRefreshCode(kind) != "unknown" {
		return kind, siwcRefreshCode(kind)
	}
	return "", "unknown"
}

func siwcRefreshEnvelopeObject(body []byte) (map[string]json.RawMessage, bool) {
	if len(body) == 0 || len(body) > 32768 {
		return nil, false
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return nil, false
	}
	fields := make(map[string]json.RawMessage)
	for decoder.More() {
		token, err := decoder.Token()
		key, ok := token.(string)
		if err != nil || !ok {
			return nil, false
		}
		if _, duplicate := fields[key]; duplicate {
			return nil, false
		}
		var value json.RawMessage
		if decoder.Decode(&value) != nil {
			return nil, false
		}
		fields[key] = value
	}
	if _, err := decoder.Token(); err != nil {
		return nil, false
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, false
	}
	return fields, true
}

func siwcRefreshFailover(reason GatewayFailureReason, scope GatewayFailureScope, action NextAccountAction) error {
	return &UpstreamFailoverError{
		StatusCode:               http.StatusServiceUnavailable,
		Stage:                    GatewayFailureStageAccountAuth,
		Scope:                    scope,
		Reason:                   reason,
		NextAccountAction:        action,
		ClientStatusCode:         http.StatusServiceUnavailable,
		ClientMessage:            "Upstream credentials are temporarily unavailable. Please retry later.",
		SafeToFailoverAfterWrite: true,
	}
}

func siwcRefreshAccountPaused(a *Account) bool {
	return a != nil && a.IsSIWCEnabled() && (a.Status != StatusActive || !a.Schedulable ||
		(a.TempUnschedulableUntil != nil && a.TempUnschedulableUntil.After(time.Now())))
}

func (s *OpenAISIWCService) pauseSIWCRefreshFailure(ctx context.Context, a *Account, expected string, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var failure *SIWCRefreshFailure
	if !errors.As(err, &failure) {
		return err
	}
	until := time.Now().Add(failure.RetryAfter)
	reason := "siwc_refresh_transient code=" + failure.Code
	if failure.Permanent {
		reason = "siwc_refresh_requires_reauth code=" + failure.Code
	}
	persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	changed, persistErr := s.repo.PauseSIWCGrant(persist, a, expected, failure.Permanent, until, reason)
	if persistErr != nil {
		log.Printf("SIWC_REFRESH_GUARD account=%d state_write_failed=true", a.ID)
		return siwcRefreshFailover("siwc_refresh_state_unavailable", GatewayFailureScopeProvider, NextAccountStop)
	}
	if !changed {
		return siwcRefreshFailover("siwc_refresh_account_changed", GatewayFailureScopeAccount, NextAccountRetry)
	}
	log.Printf("SIWC_REFRESH_GUARD account=%d permanent=%t code=%s http_status=%d persisted=true", a.ID, failure.Permanent, failure.Code, failure.HTTPStatus)
	return siwcRefreshFailover(GatewayFailureReason(fmt.Sprintf("siwc_refresh_%s", failure.Code)), GatewayFailureScopeAccount, NextAccountRetry)
}
