package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
)

func TestDeepSeekLongInputReachesTailThroughGatewayAndTrial(t *testing.T) {
	for _, trial := range []bool{false, true} {
		t.Run(map[bool]string{false: "gateway", true: "trial"}[trial], func(t *testing.T) {
			marker := "需要审核的尾部请求"
			text := strings.Repeat("普通项目说明。", 4000) + marker
			var calls atomic.Int32
			var segments []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Messages []struct{ Role, Content string }
				}
				require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
				segment := request.Messages[1].Content
				require.LessOrEqual(t, utf8.RuneCountInString(segment), maxModerationInputRunes)
				require.True(t, utf8.ValidString(segment))
				segments = append(segments, segment)
				calls.Add(1)
				scores := map[string]float64{}
				if strings.Contains(segment, marker) {
					scores["cyber_abuse"] = 0.99
				}
				verdict, err := json.Marshal(map[string]any{"scores": scores})
				require.NoError(t, err)
				require.NoError(t, json.NewEncoder(w).Encode(map[string]any{
					"model":   "deepseek-flash",
					"choices": []map[string]any{{"finish_reason": "stop", "message": map[string]string{"content": string(verdict)}}},
				}))
			}))
			defer server.Close()
			repo := &contentModerationTestRepo{}
			s := &ContentModerationService{
				httpClient: server.Client(), repo: repo,
				settingRepo: &contentModerationTestSettingRepo{values: map[string]string{}},
			}
			cfg := defaultContentModerationConfig().effectiveEngine(ContentModerationEngineDeepSeek)
			cfg.BaseURL, cfg.APIKeys, cfg.RetryCount = server.URL, []string{"key"}, 0
			if trial {
				result, err := s.TestAPIKeys(context.Background(), TestContentModerationAPIKeysInput{
					Engine: cfg.Engine, BaseURL: server.URL, APIKeys: cfg.APIKeys, Prompt: text,
				})
				require.NoError(t, err)
				require.NotNil(t, result.AuditResult)
				require.True(t, result.AuditResult.Flagged)
			} else {
				body, err := json.Marshal(map[string]string{"input": text})
				require.NoError(t, err)
				content := ExtractContentModerationInput(ContentModerationProtocolOpenAIResponses, body)
				content.Normalize()
				require.Equal(t, text, content.Text)
				legacyInput, ok := content.ModerationInput().(string)
				require.True(t, ok)
				require.Equal(t, maxModerationInputRunes, utf8.RuneCountInString(legacyInput))
				decision := s.checkSync(context.Background(), ContentModerationCheckInput{}, cfg, content, content.Hash(), nil, true)
				require.True(t, decision.Blocked)
				require.Equal(t, "cyber_abuse", decision.HighestCategory)
			}
			require.Greater(t, calls.Load(), int32(1))
			reassembled := segments[0]
			for _, segment := range segments[1:] {
				require.Equal(t, string([]rune(reassembled)[utf8.RuneCountInString(reassembled)-512:]), string([]rune(segment)[:512]))
				reassembled += string([]rune(segment)[512:])
			}
			require.Equal(t, text, reassembled)
		})
	}
}

func TestDeepSeekLongInputFailureDoesNotBecomeClean(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, err := w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"{\"scores\":{}}"}}]}`))
		require.NoError(t, err)
	}))
	defer server.Close()
	s := &ContentModerationService{httpClient: server.Client()}
	cfg := defaultContentModerationConfig().effectiveEngine(ContentModerationEngineDeepSeek)
	cfg.BaseURL = server.URL
	result, err := s.callDeepSeekModeration(context.Background(), cfg, "key", strings.Repeat("测", maxModerationInputRunes+100), nil)
	require.Error(t, err)
	require.Nil(t, result)
	require.Equal(t, int32(2), calls.Load())
}

func TestModerationLongTailAndRulesInvalidateCleanCache(t *testing.T) {
	prefix := strings.Repeat("测", maxModerationInputRunes)
	a := ContentModerationInput{Text: prefix + "甲"}
	b := ContentModerationInput{Text: prefix + "乙"}
	a.Normalize()
	b.Normalize()
	require.NotEqual(t, a.Hash(), b.Hash())
	cfg := defaultContentModerationConfig().effectiveEngine(ContentModerationEngineDeepSeek)
	before := computeModerationEvalDigest(cfg)
	cfg.CustomRules = "追加规则"
	require.NotEqual(t, before, computeModerationEvalDigest(cfg))
}
