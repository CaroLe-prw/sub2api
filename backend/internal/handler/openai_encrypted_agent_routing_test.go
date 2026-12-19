//go:build unit

package handler

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const encryptedAgentRequest = `{"model":"public-alias","input":[{"type":"agent_message","author":"/root/child","recipient":"/root","content":[{"type":"input_text","text":"Message Type: MESSAGE\nPayload:\n"},{"type":"encrypted_content","encrypted_content":"opaque-test-message"}]},{"type":"message","role":"user","content":"continue"}]}`

func TestResponsesEncryptedAgentRouting(t *testing.T) {
	accounts := solToolsTestAccounts(true, false, true)
	accounts[0].Type = service.AccountTypeOAuth
	accounts[0].Extra[service.OpenAISIWCEnabledKey] = true
	require.True(t, accounts[0].IsSIWCEnabled())
	t.Run("preserves history on native Responses account", func(t *testing.T) {
		upstream := newAstraProCapturedUpstream(&http.Response{
			StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}},
			Body: io.NopCloser(strings.NewReader(solToolsTestResponse)),
		})
		h, _ := newSolToolsFailoverHandler(t, accounts, upstream)
		c, rec := newAstraProFailoverContext(t, encryptedAgentRequest)
		h.Responses(c)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		urls, ids, bodies := upstream.snapshot()
		require.Equal(t, []int64{3}, ids)
		require.Equal(t, []string{"https://upstream.example/v1/responses"}, urls)
		require.JSONEq(t, gjson.Get(encryptedAgentRequest, "input.0").Raw, gjson.GetBytes(bodies[0], "input.0").Raw)
	})
	t.Run("incompatible pool sends nothing when fallback disabled", func(t *testing.T) {
		upstream := newAstraProCapturedUpstream()
		h, _ := newSolToolsFailoverHandler(t, accounts[:2], upstream)
		h.cfg.Gateway.DisableOpenAIEncryptedAgentFallback = true
		c, rec := newAstraProFailoverContext(t, encryptedAgentRequest)
		h.Responses(c)
		_, ids, _ := upstream.snapshot()
		require.Empty(t, ids)
		require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
		require.Equal(t, "encrypted_agent_route_unavailable", gjson.GetBytes(rec.Body.Bytes(), "error.code").String())
		require.NotContains(t, rec.Body.String(), "opaque-test-message")
	})
	t.Run("incompatible pool degrades and continues when fallback enabled", func(t *testing.T) {
		upstream := newAstraProCapturedUpstream(&http.Response{
			StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}},
			Body: io.NopCloser(strings.NewReader(solToolsTestResponse)),
		})
		h, _ := newSolToolsFailoverHandler(t, accounts[:2], upstream)
		c, rec := newAstraProFailoverContext(t, encryptedAgentRequest)
		h.Responses(c)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, encryptedAgentDegradedValue, rec.Header().Get(encryptedAgentDegradedHeader))
		_, ids, bodies := upstream.snapshot()
		require.Len(t, ids, 1)
		require.NotContains(t, string(bodies[0]), "opaque-test-message")
		require.NotContains(t, string(bodies[0]), "agent_message")
		require.Contains(t, string(bodies[0]), `"continue"`)
	})
}

func TestEncryptedAgentNoCrossAccountReplayWhenFallbackDisabled(t *testing.T) {
	upstream := newAstraProCapturedUpstream(&http.Response{
		StatusCode: http.StatusBadGateway, Header: http.Header{"Content-Type": []string{"application/json"}},
		Body: io.NopCloser(strings.NewReader(`{"error":{"type":"server_error","message":"upstream unavailable"}}`)),
	})
	h, _ := newSolToolsFailoverHandler(t, solToolsTestAccounts(true, true), upstream)
	h.cfg.Gateway.DisableOpenAIEncryptedAgentFallback = true
	c, rec := newAstraProFailoverContext(t, encryptedAgentRequest)
	h.Responses(c)
	_, ids, _ := upstream.snapshot()
	require.NotEmpty(t, ids)
	for _, id := range ids {
		require.Equal(t, ids[0], id)
	}
	require.GreaterOrEqual(t, rec.Code, 500)
}

func TestEncryptedAgentFailoverDegradesBeforeSwitching(t *testing.T) {
	upstream := newAstraProCapturedUpstream(
		&http.Response{
			StatusCode: http.StatusUnauthorized, Header: http.Header{"Content-Type": []string{"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{"error":{"type":"invalid_request_error","code":"token_revoked","message":"Encountered invalidated oauth token for user, failing request"}}`)),
		},
		&http.Response{
			StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}},
			Body: io.NopCloser(strings.NewReader(solToolsTestResponse)),
		},
	)
	h, _ := newSolToolsFailoverHandler(t, solToolsTestAccounts(true, true), upstream)
	c, rec := newAstraProFailoverContext(t, encryptedAgentRequest)
	h.Responses(c)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, encryptedAgentDegradedValue, rec.Header().Get(encryptedAgentDegradedHeader))
	_, ids, bodies := upstream.snapshot()
	require.GreaterOrEqual(t, len(ids), 2)
	require.Contains(t, string(bodies[0]), "opaque-test-message")
	last := len(ids) - 1
	require.NotEqual(t, ids[0], ids[last])
	require.NotContains(t, string(bodies[last]), "opaque-test-message")
}

func TestEncryptedAgentStreamRejectionRetriesWithoutAgentCipher(t *testing.T) {
	for _, disabled := range []bool{false, true} {
		t.Run(map[bool]string{false: "fallback enabled", true: "fallback disabled"}[disabled], func(t *testing.T) {
			runEncryptedAgentStreamRejection(t, disabled)
		})
	}
}

func runEncryptedAgentStreamRejection(t *testing.T, disabled bool) {
	sse := func(payload string) *http.Response {
		return &http.Response{
			StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}},
			Body: io.NopCloser(strings.NewReader(payload)),
		}
	}
	upstream := newAstraProCapturedUpstream(
		sse("event: response.failed\n"+
			`data: {"type":"response.failed","response":{"status":"failed","error":{"code":"invalid_encrypted_content","message":"Encrypted function output content could not be decrypted or decoded."}}}`+"\n\n"),
		sse("event: response.output_text.delta\n"+
			`data: {"type":"response.output_text.delta","delta":"ok"}`+"\n\n"+
			"event: response.completed\n"+
			`data: {"type":"response.completed","response":{"id":"resp_ok","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`+"\n\n"),
	)
	h, _ := newSolToolsFailoverHandler(t, solToolsTestAccounts(true), upstream)
	h.cfg.Gateway.DisableOpenAIEncryptedAgentFallback = disabled
	streamRequest := strings.Replace(encryptedAgentRequest, `{"model":"public-alias",`, `{"model":"public-alias","stream":true,`, 1)
	c, rec := newAstraProFailoverContext(t, streamRequest)
	h.Responses(c)
	if disabled {
		_, ids, _ := upstream.snapshot()
		require.Len(t, ids, 1)
		require.NotContains(t, rec.Body.String(), "response.completed")
		return
	}
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "response.completed")
	_, ids, bodies := upstream.snapshot()
	require.Len(t, ids, 2)
	require.Equal(t, ids[0], ids[1])
	require.Contains(t, string(bodies[0]), "opaque-test-message")
	require.NotContains(t, string(bodies[1]), "opaque-test-message")
	require.Contains(t, string(bodies[1]), `"continue"`)
}
