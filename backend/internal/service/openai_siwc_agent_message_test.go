package service

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestSIWCNormalizeConvertsTextAgentMessageToDeveloperMessage(t *testing.T) {
	body := []byte(`{"input":[
		{"type":"message","role":"user","content":"hi"},
		{"type":"agent_message","id":"amsg_1","author":"/root/child","recipient":"/root","content":[{"type":"input_text","text":"Message Type: FINAL_ANSWER\nPayload:\ndone"}]}
	]}`)
	normalized, err := normalizeSIWCBody(body)
	require.NoError(t, err)
	item := gjson.GetBytes(normalized, "input.1")
	require.Equal(t, "message", item.Get("type").String())
	require.Equal(t, "developer", item.Get("role").String())
	require.False(t, item.Get("id").Exists())
	require.False(t, item.Get("author").Exists())
	require.Equal(t, "input_text", item.Get("content.0.type").String())
	require.Equal(t, "Message Type: FINAL_ANSWER\nPayload:\ndone", item.Get("content.0.text").String())
	require.NotContains(t, string(normalized), "agent_message")
}

func TestSIWCNormalizeRejectsEncryptedAgentMessageWithClearError(t *testing.T) {
	body := []byte(`{"input":[{"type":"agent_message","author":"/root","recipient":"/root/child","content":[
		{"type":"input_text","text":"Message Type: NEW_TASK\nPayload:\n"},
		{"type":"encrypted_content","encrypted_content":"gAAAAAB-opaque"}
	]}]}`)
	_, err := normalizeSIWCBody(body)
	require.Error(t, err)
	require.Contains(t, err.Error(), "OPENAI_SIWC_UNSUPPORTED_INPUT")
	require.Contains(t, err.Error(), "original task")
	require.NotContains(t, err.Error(), "xhigh")
}

func TestOAuthPassthroughNonStreamingConvertsSSEBodyWithJSONContentType(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
	sse := "event: response.created\n" +
		`data: {"type":"response.created","response":{"id":"resp_1","status":"in_progress","output":[]}}` + "\n\n" +
		"event: response.output_text.delta\n" +
		`data: {"type":"response.output_text.delta","delta":"OK"}` + "\n\n" +
		"event: response.completed\n" +
		`data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"OK"}]}],"usage":{"input_tokens":8,"output_tokens":2,"input_tokens_details":{"cached_tokens":0}}}}` + "\n\n"
	resp := &http.Response{
		StatusCode: http.StatusOK,
		// SIWC upstream streams but does not label the body text/event-stream.
		Header: http.Header{"Content-Type": []string{"application/json"}},
		Body:   io.NopCloser(strings.NewReader(sse)),
	}

	result, err := (&OpenAIGatewayService{cfg: &config.Config{}}).handleNonStreamingResponsePassthrough(
		context.Background(), resp, c, &Account{ID: 171, Platform: PlatformOpenAI, Type: AccountTypeOAuth}, "gpt-6-astra", "",
	)
	require.NoError(t, err)
	require.NotNil(t, result)
	out := rec.Body.Bytes()
	require.True(t, gjson.ValidBytes(out), "response must be JSON, got %q", string(out))
	require.Equal(t, "resp_1", gjson.GetBytes(out, "id").String())
	require.Equal(t, "OK", gjson.GetBytes(out, "output.0.content.0.text").String())
	require.Contains(t, rec.Header().Get("Content-Type"), "application/json")
	require.Equal(t, 8, result.usage.InputTokens)
	require.Equal(t, 2, result.usage.OutputTokens)
}

func TestAPIKeyPassthroughNonStreamingKeepsJSONBodyThatMentionsSSEFields(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
	body := "{\"id\":\"resp_2\",\"output\":[],\n\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}\ndata: not-really-sse"
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
	_, err := (&OpenAIGatewayService{cfg: &config.Config{}}).handleNonStreamingResponsePassthrough(
		context.Background(), resp, c, &Account{ID: 5, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}, "gpt-5.5", "",
	)
	require.NoError(t, err)
	require.Equal(t, body, rec.Body.String())
}

func TestSIWCSessionIDFallsBackToIsolatedPromptCacheKey(t *testing.T) {
	gin.SetMode(gin.TestMode)
	sessionOf := func(headers map[string]string, cacheKey string) string {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		for k, v := range headers {
			c.Request.Header.Set(k, v)
		}
		req := httptest.NewRequest(http.MethodPost, "https://api.openai.com/v1/responses", nil)
		req.Header.Set("Authorization", "Bearer t")
		req = withSIWCRequestIdentity(req, c, &Account{ID: 7}, cacheKey)
		applySIWCRequestHeaders(req)
		return req.Header.Get("session_id")
	}
	// No downstream header (e.g. dropped by nginx): derive a stable session from the cache key.
	first := sessionOf(nil, "isolated-key-1")
	require.NotEmpty(t, first)
	require.Equal(t, first, sessionOf(nil, "isolated-key-1"))
	require.NotEqual(t, first, sessionOf(nil, "isolated-key-2"))
	// An explicit header still wins over the body key.
	require.NotEqual(t, first, sessionOf(map[string]string{"Session-Id": "client-session"}, "isolated-key-1"))
	// Conflicting headers still yield no session, without falling back.
	require.Empty(t, sessionOf(map[string]string{"Session-Id": "a", "session_id": "b"}, "isolated-key-1"))
	// Nothing to derive from.
	require.Empty(t, sessionOf(nil, ""))
}
