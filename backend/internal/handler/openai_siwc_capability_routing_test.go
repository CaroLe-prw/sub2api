//go:build unit

package handler

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const siwcClientVideoReadRequest = `{"model":"public-alias","input":[{"role":"user","content":[{"type":"input_video_reference","execution":"client","video_id":"clip"},{"type":"input_text","text":"look"}]}],"tools":[{"type":"video_read","execution":"client"}],"store":false,"stream":false}`

const siwcAudioRequest = `{"model":"public-alias","input":[{"role":"user","content":[{"type":"input_audio","audio_url":"data:audio/wav;base64,AAAA"},{"type":"input_text","text":"Transcribe the audio."}]}],"store":false,"stream":false}`

func siwcRoutingAccounts(withCompatible bool) []service.Account {
	accounts := solToolsTestAccounts(true, true)
	accounts[0].Type = service.AccountTypeOAuth
	accounts[0].Extra[service.OpenAISIWCEnabledKey] = true
	accounts[0].Priority = 0
	accounts[1].Priority = 50
	if !withCompatible {
		return accounts[:1]
	}
	return accounts
}

type siwcRoutingRepo struct {
	*grokCredentialHandlerRepo
}

func (r siwcRoutingRepo) ListModelAvailabilityCandidates(_ context.Context, _ *int64, _ []string, _ bool) ([]service.Account, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]service.Account(nil), r.accounts...), nil
}

func newSIWCRoutingHandler(t *testing.T, accounts []service.Account, upstream service.HTTPUpstream) *OpenAIGatewayHandler {
	t.Helper()
	cfg := &config.Config{RunMode: config.RunModeSimple}
	repo := siwcRoutingRepo{&grokCredentialHandlerRepo{accounts: accounts}}
	gateway := service.NewOpenAIGatewayService(
		repo, nil, nil, nil, nil, nil, nil, cfg,
		nil, nil, nil, nil, nil, upstream, nil, nil, nil, nil, nil, nil, nil, nil,
	)
	billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billing.Stop)
	h := NewOpenAIGatewayHandler(
		gateway, service.NewConcurrencyService(nil), billing,
		service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg),
		nil, nil, nil, nil, cfg,
	)
	h.maxAccountSwitches = 10
	return h
}

func siwcRoutingOK() *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}},
		Body: io.NopCloser(strings.NewReader(solToolsTestResponse)),
	}
}

func TestSIWCHostedToolReroutesToCompatibleAccount(t *testing.T) {
	accounts := siwcRoutingAccounts(true)
	require.True(t, accounts[0].IsSIWCEnabled())
	upstream := newAstraProCapturedUpstream(siwcRoutingOK())
	h := newSIWCRoutingHandler(t, accounts, upstream)
	c, rec := newAstraProFailoverContext(t, siwcClientVideoReadRequest)
	h.Responses(c)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	_, ids, _ := upstream.snapshot()
	require.Equal(t, []int64{2}, ids)
}

func TestSIWCHostedToolWithoutCompatibleAccountKeepsRejection(t *testing.T) {
	upstream := newAstraProCapturedUpstream()
	h := newSIWCRoutingHandler(t, siwcRoutingAccounts(false), upstream)
	c, rec := newAstraProFailoverContext(t, siwcClientVideoReadRequest)
	h.Responses(c)
	_, ids, _ := upstream.snapshot()
	require.Empty(t, ids)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Equal(t, "OPENAI_SIWC_UNSUPPORTED_TOOL", gjson.GetBytes(rec.Body.Bytes(), "error.code").String())
}

func TestAudioInputSkipsSIWCAccount(t *testing.T) {
	upstream := newAstraProCapturedUpstream(siwcRoutingOK())
	h := newSIWCRoutingHandler(t, siwcRoutingAccounts(true), upstream)
	c, rec := newAstraProFailoverContext(t, siwcAudioRequest)
	h.Responses(c)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	_, ids, _ := upstream.snapshot()
	require.Equal(t, []int64{2}, ids)
}

func TestAudioInputWithOnlySIWCAccountsRejectsLocally(t *testing.T) {
	upstream := newAstraProCapturedUpstream()
	h := newSIWCRoutingHandler(t, siwcRoutingAccounts(false), upstream)
	c, rec := newAstraProFailoverContext(t, siwcAudioRequest)
	h.Responses(c)
	_, ids, _ := upstream.snapshot()
	require.Empty(t, ids)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Equal(t, audioInputUnsupportedCode, gjson.GetBytes(rec.Body.Bytes(), "error.code").String())
}
