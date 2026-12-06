package service

import (
	"strings"

	"github.com/tidwall/gjson"
)

// Some upstream auth gateways wrap a concurrency rejection in an authentication
// error. Require the complete wrapper and its JSON cause to avoid treating real
// credential failures or arbitrary mentions of concurrency as overload.
func isOpenAIWrappedConcurrencyError(payload []byte, message string) bool {
	for _, path := range []string{"error.code", "response.error.code", "code"} {
		switch strings.ToLower(strings.TrimSpace(gjson.GetBytes(payload, path).String())) {
		case "invalid_api_key", "api_key_disabled", "unauthorized", "invalid_token",
			"access_token_invalid", "token_revoked", "token_invalidated",
			"invalid_credentials", "credential_invalid":
			return false
		}
	}
	if message == "" {
		message = extractOpenAISSEErrorMessage(payload)
	}
	cause, ok := strings.CutPrefix(strings.ToLower(strings.TrimSpace(message)), "authentication failed (status=503):")
	if !ok || !gjson.Valid(cause) {
		return false
	}
	return strings.TrimSpace(gjson.Get(cause, "error").String()) == "too many concurrent requests"
}
