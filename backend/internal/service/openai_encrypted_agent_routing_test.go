package service

import (
	"context"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func TestEncryptedAgentAccountAffinity(t *testing.T) {
	for _, advanced := range []string{"false", "true"} {
		for _, tc := range []struct {
			name     string
			binding  int64
			excluded int64
			previous string
			want     int64
		}{
			{name: "incompatible SIWC binding", binding: 1, excluded: 3, want: 2},
			{name: "keep native binding", binding: 3, want: 3},
			{name: "unavailable native binding", binding: 3, excluded: 3},
			{name: "missing response owner", binding: 3, previous: "resp_unknown"},
		} {
			t.Run(advanced+"/"+tc.name, func(t *testing.T) {
				resetOpenAIAdvancedSchedulerSettingCacheForTest()
				t.Cleanup(resetOpenAIAdvancedSchedulerSettingCacheForTest)
				groupID := int64(15)
				var accounts []Account
				for id := int64(1); id <= 3; id++ {
					accounts = append(accounts, Account{
						ID: id, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
						Extra:  map[string]any{OpenAISIWCEnabledKey: id == 1},
						Status: StatusActive, Schedulable: true, Priority: int(id), Concurrency: 1, GroupIDs: []int64{groupID},
					})
				}
				cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{"openai:history": tc.binding}}
				svc := &OpenAIGatewayService{
					accountRepo: schedulerTestOpenAIAccountRepo{accounts: accounts},
					cache:       cache, cfg: &config.Config{},
					rateLimitService:   newOpenAIAdvancedSchedulerRateLimitService(advanced),
					concurrencyService: NewConcurrencyService(schedulerTestConcurrencyCache{}),
				}
				sel, _, err := svc.SelectAccountWithSchedulerForCapability(context.Background(), &groupID, tc.previous, "history", "gpt-5.1",
					map[int64]struct{}{tc.excluded: {}}, OpenAIUpstreamTransportAny, OpenAIEndpointCapabilityEncryptedAgent, false, false, true)
				if tc.want == 0 {
					require.ErrorIs(t, err, ErrNoAvailableAccounts)
					require.Nil(t, sel)
					require.Equal(t, tc.binding, cache.sessionBindings["openai:history"])
					return
				}
				require.NoError(t, err)
				require.NotNil(t, sel)
				if sel.ReleaseFunc != nil {
					defer sel.ReleaseFunc()
				}
				require.Equal(t, tc.want, sel.Account.ID)
			})
		}
	}
}

func TestEncryptedAgentEnvelopeCannotReplacePayload(t *testing.T) {
	body := []byte(`{"input":[{"type":"agent_message","content":[{"type":"input_text","text":"Message Type: MESSAGE\nPayload:\n"},{"type":"encrypted_content","encrypted_content":"agent-cipher"}]}]}`)
	require.Empty(t, collectOpenAIEncryptedContentDigestsRaw(body))
	got, count, err := stripOpenAIEncryptedFunctionOutputRaw(body)
	require.NoError(t, err)
	require.Zero(t, count)
	require.Equal(t, body, got)
	got, count, err = stripOpenAIInvalidEncryptedContentRaw(body, map[string]struct{}{openAIEncryptedContentDigest("agent-cipher"): {}})
	require.NoError(t, err)
	require.Zero(t, count)
	require.Equal(t, body, got)
}
