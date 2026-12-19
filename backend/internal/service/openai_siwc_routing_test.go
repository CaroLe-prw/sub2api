package service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRequestRequiresNonSIWC(t *testing.T) {
	cases := map[string]struct {
		body string
		want bool
	}{
		"audio content part": {`{"input":[{"role":"user","content":[{"type":"input_audio","audio_url":"data:audio/wav;base64,AA"},{"type":"input_text","text":"hi"}]}]}`, true},
		"audio item":         {`{"input":[{"type":"input_audio","audio_url":"x"}]}`, true},
		"text only":          {`{"input":[{"role":"user","content":[{"type":"input_text","text":"input_audio mentioned"}]}]}`, false},
		"string input":       {`{"input":"input_audio"}`, false},
		"image":              {`{"input":[{"role":"user","content":[{"type":"input_image","image_url":"x"}]}]}`, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.want, RequestRequiresNonSIWC([]byte(tc.body)))
		})
	}
}

func TestOpenAIEndpointCapabilityWithoutSIWC(t *testing.T) {
	require.Equal(t, OpenAIEndpointCapabilityNonSIWC, OpenAIEndpointCapabilityWithoutSIWC(""))
	require.Equal(t, OpenAIEndpointCapabilityNonSIWC, OpenAIEndpointCapabilityWithoutSIWC(OpenAIEndpointCapabilityChatCompletions))
	require.Equal(t, OpenAIEndpointCapabilityNonSIWCResponses, OpenAIEndpointCapabilityWithoutSIWC(OpenAIEndpointCapabilityResponses))
	require.Equal(t, OpenAIEndpointCapabilityEncryptedAgent, OpenAIEndpointCapabilityWithoutSIWC(OpenAIEndpointCapabilityEncryptedAgent))
	require.Equal(t, OpenAIEndpointCapabilityCodexVideoRead, OpenAIEndpointCapabilityWithoutSIWC(OpenAIEndpointCapabilityCodexVideoRead))
}

func TestNonSIWCCapabilities(t *testing.T) {
	siwc := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
		Credentials: map[string]any{"chatgpt_account_id": "acct"},
		Extra:       map[string]any{OpenAISIWCEnabledKey: true}}
	codex := &Account{ID: 2, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
		Credentials: map[string]any{"chatgpt_account_id": "acct"},
		Extra:       map[string]any{}}
	apiKey := &Account{ID: 3, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Credentials: map[string]any{"api_key": "k"},
		Extra:       map[string]any{"openai_responses_supported": false}}
	require.True(t, siwc.IsSIWCEnabled())

	for _, capability := range []OpenAIEndpointCapability{
		OpenAIEndpointCapabilityNonSIWC,
		OpenAIEndpointCapabilityNonSIWCResponses,
		OpenAIEndpointCapabilityEncryptedAgent,
		OpenAIEndpointCapabilityCodexVideoRead,
	} {
		require.False(t, siwc.SupportsOpenAIEndpointCapability(capability), capability)
		require.True(t, codex.SupportsOpenAIEndpointCapability(capability), capability)
	}
	require.True(t, siwc.SupportsOpenAIEndpointCapability(OpenAIEndpointCapabilityChatCompletions))
	require.True(t, siwc.SupportsOpenAIEndpointCapability(OpenAIEndpointCapabilityResponses))
	require.True(t, apiKey.SupportsOpenAIEndpointCapability(OpenAIEndpointCapabilityNonSIWC))
	require.False(t, apiKey.SupportsOpenAIEndpointCapability(OpenAIEndpointCapabilityNonSIWCResponses))
	require.False(t, apiKey.SupportsOpenAIEndpointCapability(OpenAIEndpointCapabilityResponses))
}
