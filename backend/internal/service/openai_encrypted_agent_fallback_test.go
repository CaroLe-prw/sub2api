package service

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const encryptedAgentFallbackPayload = `{"model":"gpt-5.1","prompt_cache_key":"fallback-session","input":[` +
	`{"type":"message","role":"user","content":"task"},` +
	`{"type":"reasoning","summary":[{"type":"summary_text","text":"thinking"}],"encrypted_content":"reasoning-cipher"},` +
	`{"type":"agent_message","author":"/root/a","recipient":"/root","content":[{"type":"input_text","text":"Message Type: MESSAGE\nPayload:\n"},{"type":"encrypted_content","encrypted_content":"agent-cipher-1"}]},` +
	`{"type":"agent_message","author":"/root/b","recipient":"/root","content":[{"type":"input_text","text":"Message Type: FINAL_ANSWER\nPayload:\nall done"},{"type":"encrypted_content","encrypted_content":"agent-cipher-2"}]},` +
	`{"type":"agent_message","author":"/root/c","recipient":"/root","content":"[{\"type\":\"input_text\",\"text\":\"Payload:\"},{\"type\":\"encrypted_content\",\"encrypted_content\":\"agent-cipher-3\"}]"},` +
	`{"type":"message","role":"user","content":"continue"}]}`

func newEncryptedAgentFallbackContext() *gin.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	return c
}

func TestCollectEncryptedAgentFallbackDigests(t *testing.T) {
	digests := collectOpenAIEncryptedAgentFallbackDigestsRaw([]byte(encryptedAgentFallbackPayload))
	set := openAIDigestSet(digests)
	for _, cipher := range []string{"reasoning-cipher", "agent-cipher-1", "agent-cipher-2", "agent-cipher-3"} {
		require.Contains(t, set, openAIEncryptedContentDigest(cipher), cipher)
	}
}

func TestStripEncryptedAgentMessages(t *testing.T) {
	invalid := openAIDigestSet(collectOpenAIEncryptedAgentFallbackDigestsRaw([]byte(encryptedAgentFallbackPayload)))
	got, count, err := stripOpenAIInvalidEncryptedContentRaw([]byte(encryptedAgentFallbackPayload), invalid)
	require.NoError(t, err)
	require.Equal(t, 4, count)
	require.NotContains(t, string(got), "cipher")
	input := gjson.GetBytes(got, "input")
	require.Equal(t, int64(4), input.Get("#").Int())
	require.Equal(t, "task", input.Get("0.content").String())
	require.Equal(t, "reasoning", input.Get("1.type").String())
	require.Equal(t, "/root/b", input.Get("2.author").String())
	require.Equal(t, int64(1), input.Get("2.content.#").Int())
	require.Contains(t, input.Get("2.content.0.text").String(), "all done")
	require.Equal(t, "continue", input.Get("3.content").String())
}

func TestStripEncryptedAgentMessagesKeepsUnmatchedCipher(t *testing.T) {
	invalid := openAIDigestSet([]string{openAIEncryptedContentDigest("agent-cipher-1")})
	got, count, err := stripOpenAIInvalidEncryptedContentRaw([]byte(encryptedAgentFallbackPayload), invalid)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	require.NotContains(t, string(got), "agent-cipher-1")
	require.Contains(t, string(got), "agent-cipher-2")
	require.Contains(t, string(got), "agent-cipher-3")
	require.Contains(t, string(got), "reasoning-cipher")
}

func TestDegradeEncryptedAgentPayloadMarksLineage(t *testing.T) {
	svc := &OpenAIGatewayService{cfg: &config.Config{}}
	c := newEncryptedAgentFallbackContext()
	payload := []byte(encryptedAgentFallbackPayload)
	got, count, err := svc.DegradeOpenAIEncryptedAgentPayload(c, payload, 7)
	require.NoError(t, err)
	require.Equal(t, 4, count)
	require.False(t, HasEncryptedAgentMessage(got))
	require.NotContains(t, string(got), "cipher")

	invalid := svc.sessionInvalidEncryptedContentDigests(getOpenAIGroupIDFromContext(c), svc.GenerateSessionHash(c, payload))
	require.Contains(t, invalid, openAIEncryptedContentDigest("agent-cipher-1"))
	require.Contains(t, invalid, openAIEncryptedContentDigest("reasoning-cipher"))

	again, againCount, err := stripOpenAIInvalidEncryptedContentRaw(payload, invalid)
	require.NoError(t, err)
	require.Equal(t, 4, againCount)
	require.JSONEq(t, string(got), string(again))
}

func TestDegradeEncryptedAgentPayloadNoop(t *testing.T) {
	svc := &OpenAIGatewayService{cfg: &config.Config{}}
	payload := []byte(`{"input":[{"type":"message","role":"user","content":"hi"}]}`)
	got, count, err := svc.DegradeOpenAIEncryptedAgentPayload(newEncryptedAgentFallbackContext(), payload, 1)
	require.NoError(t, err)
	require.Zero(t, count)
	require.Equal(t, payload, got)
}

func TestEncryptedAgentFallbackSwitch(t *testing.T) {
	payload := []byte(encryptedAgentFallbackPayload)
	enabled := &OpenAIGatewayService{cfg: &config.Config{}}
	require.True(t, enabled.OpenAIEncryptedAgentFallbackEnabled())
	require.Len(t, enabled.collectOpenAIInvalidEncryptedDigestsRaw(payload), 4)

	disabled := &OpenAIGatewayService{cfg: &config.Config{}}
	disabled.cfg.Gateway.DisableOpenAIEncryptedAgentFallback = true
	require.False(t, disabled.OpenAIEncryptedAgentFallbackEnabled())
	require.Len(t, disabled.collectOpenAIInvalidEncryptedDigestsRaw(payload), 1)
	decoded := map[string]any{}
	require.NoError(t, decodeOpenAIJSONUseNumber(payload, &decoded))
	require.False(t, disabled.stripOpenAIEncryptedAgentMessagesForRetry(decoded, []string{openAIEncryptedContentDigest("agent-cipher-1")}))
}

const encryptedFunctionOutputRejection = `{"type":"response.failed","response":{"status":"failed","error":{"code":"invalid_encrypted_content","message":"Encrypted function output content could not be decrypted or decoded."}}}`

func TestNormalizeRejectedBodyWithAgentFallbackStripsOnlyAgentCipher(t *testing.T) {
	svc := &OpenAIGatewayService{cfg: &config.Config{}}
	c := newEncryptedAgentFallbackContext()
	payload := []byte(encryptedAgentFallbackPayload)
	got, reason, changed, err := svc.normalizeOpenAIRejectedBodyWithAgentFallback(c, 9, payload, []byte(encryptedFunctionOutputRejection))
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, "encrypted agent fallback", reason)
	require.False(t, HasEncryptedAgentMessage(got))
	require.NotContains(t, string(got), "agent-cipher")
	require.Contains(t, string(got), "reasoning-cipher")
	require.Contains(t, string(got), "all done")

	invalid := svc.sessionInvalidEncryptedContentDigests(getOpenAIGroupIDFromContext(c), svc.GenerateSessionHash(c, payload))
	require.Contains(t, invalid, openAIEncryptedContentDigest("agent-cipher-2"))
	require.NotContains(t, invalid, openAIEncryptedContentDigest("reasoning-cipher"))
}

func TestNormalizeRejectedBodyWithAgentFallbackSkips(t *testing.T) {
	payload := []byte(encryptedAgentFallbackPayload)
	disabled := &OpenAIGatewayService{cfg: &config.Config{}}
	disabled.cfg.Gateway.DisableOpenAIEncryptedAgentFallback = true
	_, _, changed, err := disabled.normalizeOpenAIRejectedBodyWithAgentFallback(newEncryptedAgentFallbackContext(), 1, payload, []byte(encryptedFunctionOutputRejection))
	require.NoError(t, err)
	require.False(t, changed)

	enabled := &OpenAIGatewayService{cfg: &config.Config{}}
	_, _, changed, err = enabled.normalizeOpenAIRejectedBodyWithAgentFallback(newEncryptedAgentFallbackContext(), 1,
		[]byte(`{"input":[{"type":"message","role":"user","content":"hi"}]}`), []byte(encryptedFunctionOutputRejection))
	require.NoError(t, err)
	require.False(t, changed)

	_, _, changed, err = enabled.normalizeOpenAIRejectedBodyWithAgentFallback(newEncryptedAgentFallbackContext(), 1, payload,
		[]byte(`{"type":"response.failed","response":{"status":"failed","error":{"code":"server_error","message":"boom"}}}`))
	require.NoError(t, err)
	require.False(t, changed)
}
