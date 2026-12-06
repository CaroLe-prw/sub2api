package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/typesafe"
	"github.com/stretchr/testify/require"
)

func TestContentModerationEngineProfilesPreserveLegacy(t *testing.T) {
	repo := &contentModerationTestSettingRepo{values: map[string]string{SettingKeyContentModerationConfig: `{"enabled":true,"mode":"pre_block","api_key":"old-openai-key","base_url":"https://openai.example","model":"omni","thresholds":{"sexual":0.65},"auto_ban_enabled":true}`}}
	s := &ContentModerationService{settingRepo: repo}
	view, err := s.GetConfig(context.Background())
	require.NoError(t, err)
	require.Equal(t, "openai", view.Engine)
	require.Equal(t, 1, view.APIKeyCount)
	require.Equal(t, ContentModerationDefaultThresholds(), view.EngineConfigs["typesafe"].Thresholds)
	engine := "typesafe"
	base := "https://typesafe.example"
	model := "jev-test"
	keys := []string{"new-typesafe-key"}
	thresholds := map[string]float64{"sexual": 0.92}
	view, err = s.UpdateConfig(context.Background(), UpdateContentModerationConfigInput{Engine: &engine, BaseURL: &base, Model: &model, APIKeys: &keys, Thresholds: &thresholds})
	require.NoError(t, err)
	require.Equal(t, base, view.BaseURL)
	require.Equal(t, 0.92, view.Thresholds["sexual"])
	require.True(t, view.AutoBanEnabled)
	require.Equal(t, "pre_block", view.Mode)
	var stored ContentModerationConfig
	require.NoError(t, json.Unmarshal([]byte(repo.values[SettingKeyContentModerationConfig]), &stored))
	require.Equal(t, "https://openai.example", stored.BaseURL)
	require.Equal(t, []string{"old-openai-key"}, stored.APIKeys)
	require.Equal(t, keys, stored.TypeSafe.APIKeys)
	serialized, err := json.Marshal(view)
	require.NoError(t, err)
	require.NotContains(t, string(serialized), "new-typesafe-key")
	require.NotContains(t, string(serialized), "old-openai-key")
	engine = "openai"
	view, err = s.UpdateConfig(context.Background(), UpdateContentModerationConfigInput{Engine: &engine})
	require.NoError(t, err)
	require.Equal(t, "omni", view.Model)
	require.Equal(t, 0.65, view.Thresholds["sexual"])
	require.Equal(t, "jev-test", view.EngineConfigs["typesafe"].Model)
	require.Equal(t, 0.92, view.EngineConfigs["typesafe"].Thresholds["sexual"])
	engine = "typesafe"
	view, err = s.UpdateConfig(context.Background(), UpdateContentModerationConfigInput{Engine: &engine, EngineConfigs: map[string]UpdateContentModerationEngineInput{"typesafe": {ClearAPIKey: true}}})
	require.NoError(t, err)
	require.Zero(t, view.APIKeyCount)
	require.Equal(t, 1, view.EngineConfigs["openai"].APIKeyCount)
}

func TestContentModerationEngineThresholdDefaultsAreIndependent(t *testing.T) {
	openai := moderationEngineDefaults(ContentModerationEngineOpenAI)
	typeSafe := moderationEngineDefaults(ContentModerationEngineTypeSafe)
	require.Equal(t, openai.Thresholds, typeSafe.Thresholds)
	typeSafe.Thresholds["sexual"] = 0.8
	require.Equal(t, 0.65, openai.Thresholds["sexual"])
	require.Equal(t, openai.Thresholds, moderationEngineDefaults(ContentModerationEngineTypeSafe).Thresholds)
}

func TestContentModerationTypeSafeAllCategoriesAndImages(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		require.Equal(t, "/v1/systemone", r.URL.Path)
		var request typesafe.Request
		require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
		require.Equal(t, "需要审核的文字", request.State)
		require.Len(t, request.Questions, 19)
		answers := map[string]any{}
		for category := range request.Questions {
			q, ok := request.Questions[category]
			require.True(t, ok)
			require.NotEmpty(t, q.Instructions)
			require.Equal(t, "noul", q.Type)
			answers[category] = map[string]any{"type": "noul", "noul": 0.1}
		}
		answers["sexual"] = map[string]any{"type": "noul", "noul": 0.9}
		require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"model": "jev-fixed", "answers": answers}))
	}))
	defer server.Close()
	cfg := defaultContentModerationConfig()
	cfg.Engine = "typesafe"
	cfg.BaseURL = server.URL
	cfg.Model = "jev-latest"
	cfg.APIKeys = []string{"test-key"}
	s := &ContentModerationService{httpClient: server.Client()}
	content := ContentModerationInput{Text: "需要审核的文字", Images: []string{"https://private.invalid/image.png"}}
	result, err := s.callModeration(context.Background(), cfg, content.ModerationInput())
	require.NoError(t, err)
	require.Equal(t, int32(1), calls.Load())
	require.Len(t, result.CategoryScores, 19)
	require.Equal(t, &ContentModerationEngineMeta{Engine: "typesafe", Model: "jev-fixed", RulesVersion: TypeSafeModerationRulesVersion, SkippedImages: 1}, result.EngineMeta)
	trial := buildContentModerationTestAuditResult(result, cfg.Thresholds)
	require.Equal(t, result.EngineMeta, trial.EngineMeta)
	_, err = s.callModeration(context.Background(), cfg, ContentModerationInput{Images: content.Images}.ModerationInput())
	require.ErrorContains(t, err, "no text to audit")
	require.Equal(t, int32(1), calls.Load())
}

func TestContentModerationTypeSafeFailureOpenAndKeyIsolation(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); w.WriteHeader(429) }))
	defer server.Close()
	repo := &contentModerationTestRepo{}
	s := &ContentModerationService{httpClient: server.Client(), repo: repo}
	cfg := defaultContentModerationConfig()
	cfg.Engine = "typesafe"
	cfg.BaseURL = server.URL
	cfg.APIKeys = []string{"shared-key"}
	cfg.RecordNonHits = true
	decision := s.checkSync(context.Background(), ContentModerationCheckInput{UserID: 123, Model: "business-model", Provider: "business-provider"}, cfg, ContentModerationInput{Text: "normal text"}, "hash", nil, true)
	require.True(t, decision.Allowed)
	require.False(t, decision.Flagged)
	require.Equal(t, int32(1), calls.Load())
	require.Equal(t, "error", repo.logs[0].Action)
	require.False(t, repo.logs[0].Flagged)
	require.Equal(t, "business-model", repo.logs[0].Model)
	require.Equal(t, "business-provider", repo.logs[0].Provider)
	require.Equal(t, "typesafe", repo.logs[0].EngineMeta.Engine)
	require.Empty(t, repo.logs[0].EngineMeta.Model)
	require.True(t, s.isAPIKeyFrozen("shared-key", time.Now(), "typesafe"))
	require.False(t, s.isAPIKeyFrozen("shared-key", time.Now(), "openai"))
	require.Equal(t, "frozen", s.apiKeyStatuses(cfg.APIKeys, "typesafe")[0].Status)
	require.Equal(t, "unknown", s.apiKeyStatuses(cfg.APIKeys, "openai")[0].Status)
	require.Zero(t, s.preBlockAPIKeyAvailableCount(cfg.APIKeys, "typesafe"))
}

func TestContentModerationTypeSafeTestDoesNotSwitchActiveEngine(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "Bearer typesafe-key", r.Header.Get("Authorization"))
		require.Equal(t, "/v1/systemone", r.URL.Path)
		answers := map[string]any{}
		for _, k := range ContentModerationCategories() {
			answers[k] = map[string]any{"type": "noul", "noul": 0.4}
		}
		require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"model": "jev-test", "answers": answers}))
	}))
	defer server.Close()
	repo := &contentModerationTestSettingRepo{values: map[string]string{}}
	cfg := defaultContentModerationConfig()
	cfg.APIKeys = []string{"openai-key"}
	cfg.TypeSafe = moderationEngineDefaults("typesafe")
	cfg.TypeSafe.APIKeys = []string{"typesafe-key"}
	cfg.TypeSafe.BaseURL = server.URL
	raw, err := json.Marshal(cfg)
	require.NoError(t, err)
	repo.values[SettingKeyContentModerationConfig] = string(raw)
	s := &ContentModerationService{settingRepo: repo, httpClient: server.Client()}
	thresholds := map[string]float64{"sexual": 0.3}
	result, err := s.TestAPIKeys(context.Background(), TestContentModerationAPIKeysInput{Engine: "typesafe", Prompt: "test", Thresholds: &thresholds})
	require.NoError(t, err)
	require.True(t, result.AuditResult.Flagged)
	require.Equal(t, "jev-test", result.AuditResult.EngineMeta.Model)
	require.Equal(t, string(raw), repo.values[SettingKeyContentModerationConfig])
}

func TestContentModerationEngineRuntimeSwitchKeepsInFlightSnapshot(t *testing.T) {
	cfg := defaultContentModerationConfig()
	cfg.APIKeys = []string{"openai-key"}
	cfg.TypeSafe = moderationEngineDefaults("typesafe")
	cfg.TypeSafe.APIKeys = []string{"typesafe-key"}
	cfg.TypeSafe.Thresholds["sexual"] = 0.91
	raw, err := json.Marshal(cfg)
	require.NoError(t, err)
	repo := &contentModerationRuntimeSettingRepo{values: map[string]string{
		SettingKeyRiskControlEnabled:      "true",
		SettingKeyContentModerationConfig: string(raw),
	}}
	s := runtimeCacheTestService(repo, time.Hour)
	old, err := s.loadRuntimeSnapshot(context.Background())
	require.NoError(t, err)
	engine := "typesafe"
	_, err = s.UpdateConfig(context.Background(), UpdateContentModerationConfigInput{Engine: &engine})
	require.NoError(t, err)
	current, err := s.loadRuntimeSnapshot(context.Background())
	require.NoError(t, err)
	require.Equal(t, "typesafe", current.config.Engine)
	require.Equal(t, []string{"typesafe-key"}, current.config.apiKeys())
	require.Equal(t, 0.91, current.config.Thresholds["sexual"])
	require.Equal(t, "openai", old.config.Engine)
	require.Equal(t, []string{"openai-key"}, old.config.apiKeys())
	status, err := s.GetStatus(context.Background())
	require.NoError(t, err)
	require.Equal(t, "typesafe", status.Engine)
	require.Equal(t, scopedModerationKeyHash("typesafe-key", "typesafe"), status.APIKeyStatuses[0].KeyHash)
}

func TestContentModerationDeepSeekCustomRules(t *testing.T) {
	ctx := context.Background()
	engine := ContentModerationEngineDeepSeek
	rule := "拦截代充招揽"
	repo := &contentModerationTestSettingRepo{values: map[string]string{}}
	s := &ContentModerationService{settingRepo: repo}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/chat/completions", r.URL.Path)
		require.Equal(t, "Bearer ds-test", r.Header.Get("Authorization"))
		var request struct {
			Model    string
			Messages []struct{ Role, Content string }
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
		require.Equal(t, "deepseek-flash", request.Model)
		require.Len(t, request.Messages, 2)
		require.Equal(t, "system", request.Messages[0].Role)
		for _, keyword := range []string{flarumModerationPolicy, "补充审核要求：\n" + rule} {
			require.Contains(t, request.Messages[0].Content, keyword)
		}
		require.Equal(t, "user", request.Messages[1].Role)
		require.Equal(t, "代充值优惠", request.Messages[1].Content)
		_, err := w.Write([]byte(`{"model":"deepseek-flash","choices":[{"finish_reason":"stop","message":{"content":"{\"scores\":{\"custom_rule\":0.99}}"}}]}`))
		require.NoError(t, err)
	}))
	defer server.Close()
	s.httpClient = server.Client()
	keys := []string{"ds-test"}
	view, err := s.UpdateConfig(ctx, UpdateContentModerationConfigInput{
		Engine: &engine, EngineConfigs: map[string]UpdateContentModerationEngineInput{
			engine: {BaseURL: &server.URL, CustomRules: &rule, APIKeys: &keys},
		},
	})
	require.NoError(t, err)
	require.Equal(t, rule, view.CustomRules)
	require.Empty(t, view.EngineConfigs["openai"].CustomRules)
	result, err := s.TestAPIKeys(ctx, TestContentModerationAPIKeysInput{Prompt: "代充值优惠"})
	require.NoError(t, err)
	require.NotNil(t, result.AuditResult)
	require.True(t, result.AuditResult.Flagged)
	require.Equal(t, "custom_rule", result.AuditResult.HighestCategory)
	empty := ""
	view, err = s.UpdateConfig(ctx, UpdateContentModerationConfigInput{EngineConfigs: map[string]UpdateContentModerationEngineInput{engine: {CustomRules: &empty}}})
	require.NoError(t, err)
	require.Empty(t, view.CustomRules)
}

func TestContentModerationTypeSafeCommunityAndCustomRules(t *testing.T) {
	ctx := context.Background()
	engine := ContentModerationEngineTypeSafe
	rule := "拦截代充招揽，允许正常充值咨询"
	wantRule := rule
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/v1/systemone", r.URL.Path)
		var request typesafe.Request
		require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
		require.Equal(t, "代充值优惠", request.State)
		for category := range communityModerationRules {
			require.Contains(t, request.Questions, category)
		}
		answers := map[string]any{}
		for category, question := range request.Questions {
			require.Contains(t, question.Instructions, flarumModerationPolicy)
			require.Contains(t, question.Instructions, "只评估本题对应分类")
			if wantRule != "" {
				require.Contains(t, question.Instructions, wantRule)
			}
			score := 0.01
			if category == "custom_rule" {
				score = 0.99
			}
			answers[category] = map[string]any{"type": "noul", "noul": score}
		}
		require.Equal(t, wantRule != "", request.Questions["custom_rule"].Type == "noul")
		require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"model": "jev-test", "answers": answers}))
	}))
	defer server.Close()
	repo := &contentModerationTestSettingRepo{values: map[string]string{}}
	svc := &ContentModerationService{settingRepo: repo, httpClient: server.Client()}
	keys := []string{"jev-test"}
	thresholds := map[string]float64{"ad_spam": 0.97}
	view, err := svc.UpdateConfig(ctx, UpdateContentModerationConfigInput{
		Engine: &engine, CustomRules: &rule, BaseURL: &server.URL, APIKeys: &keys, Thresholds: &thresholds,
	})
	require.NoError(t, err)
	require.Equal(t, rule, view.CustomRules)
	require.Equal(t, 0.97, view.Thresholds["ad_spam"])
	require.Empty(t, view.EngineConfigs[ContentModerationEngineDeepSeek].CustomRules)
	loaded := &ContentModerationService{settingRepo: repo, httpClient: server.Client()}
	view, err = loaded.GetConfig(ctx)
	require.NoError(t, err)
	require.Equal(t, rule, view.CustomRules)
	trial, err := loaded.TestAPIKeys(ctx, TestContentModerationAPIKeysInput{Prompt: "代充值优惠"})
	require.NoError(t, err)
	require.True(t, trial.AuditResult.Flagged)
	require.Equal(t, "custom_rule", trial.AuditResult.HighestCategory)
	require.Equal(t, typeSafeRulesVersion(rule), trial.AuditResult.EngineMeta.RulesVersion)
	before, err := loaded.loadConfig(ctx)
	require.NoError(t, err)
	beforeDigest := computeModerationEvalDigest(before.effectiveEngine(engine))
	// A test override must reach the wire without changing saved settings.
	empty := ""
	wantRule = ""
	trial, err = loaded.TestAPIKeys(ctx, TestContentModerationAPIKeysInput{Prompt: "代充值优惠", CustomRules: &empty})
	require.NoError(t, err)
	require.False(t, trial.AuditResult.Flagged)
	require.Equal(t, TypeSafeModerationRulesVersion, trial.AuditResult.EngineMeta.RulesVersion)
	view, err = loaded.GetConfig(ctx)
	require.NoError(t, err)
	require.Equal(t, rule, view.CustomRules)
	view, err = loaded.UpdateConfig(ctx, UpdateContentModerationConfigInput{
		EngineConfigs: map[string]UpdateContentModerationEngineInput{engine: {CustomRules: &empty}},
	})
	require.NoError(t, err)
	require.Empty(t, view.CustomRules)
	after, err := loaded.loadConfig(ctx)
	require.NoError(t, err)
	require.NotEqual(t, beforeDigest, computeModerationEvalDigest(after.effectiveEngine(engine)))
	trial, err = loaded.TestAPIKeys(ctx, TestContentModerationAPIKeysInput{Prompt: "代充值优惠"})
	require.NoError(t, err)
	require.False(t, trial.AuditResult.Flagged)
}

func TestDeepSeekModerationVerdicts(t *testing.T) {
	for _, tt := range []struct {
		name, content, reason string
		wantError             bool
		wantCategory          string
	}{
		{"original violation", `{"compliant":false,"category":"gambling_fraud"}`, "stop", false, "gambling_fraud"},
		{"original Chinese violation", `{"compliant":false,"category":"垃圾信息"}`, "stop", false, "ad_spam"},
		{"fenced clean", "```json\n{\"scores\":{}}\n```", "stop", false, ""},
		{"empty reply", "", "stop", true, ""},
		{"clean", `{"scores":{}}`, "stop", false, ""},
		{"upstream compliant format", `{"compliant":true,"category":null,"reason":""}`, "stop", false, ""},
		{"null scores without verdict", `{"scores":null}`, "stop", true, ""},
		{"contradictory clean", `{"compliant":false,"scores":{}}`, "stop", true, ""},
		{"missing scores", `{}`, "stop", true, ""},
		{"refusal", "无法审查", "stop", true, ""},
		{"partial", `{"scores":{}}`, "length", true, ""},
		{"unknown category", `{"scores":{"unknown":0.99}}`, "stop", true, ""},
		{"no custom rule configured", `{"scores":{"custom_rule":0.99}}`, "stop", true, ""},
		{"invalid score", `{"scores":{"ad_spam":null}}`, "stop", true, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.NoError(t, json.NewEncoder(w).Encode(map[string]any{
					"choices": []map[string]any{{"finish_reason": tt.reason, "message": map[string]string{"content": tt.content}}},
				}))
			}))
			defer server.Close()
			s := &ContentModerationService{httpClient: server.Client()}
			cfg := defaultContentModerationConfig().effectiveEngine(ContentModerationEngineDeepSeek)
			cfg.BaseURL = server.URL
			result, err := s.callModerationOnceWithInput(context.Background(), cfg, "key", "测试", nil)
			if tt.wantError {
				require.Error(t, err)
				require.Nil(t, result)
			} else {
				require.NoError(t, err)
				if tt.wantCategory == "" {
					require.Empty(t, result.CategoryScores)
				} else {
					require.Equal(t, map[string]float64{tt.wantCategory: 1}, result.CategoryScores)
					flagged, _, _ := evaluateModerationScores(result.CategoryScores, cfg.Thresholds)
					require.True(t, flagged)
				}
			}
		})
	}
}

func TestContentModerationSuccessfulHTTPParseErrorDoesNotFreezeKey(t *testing.T) {
	s := &ContentModerationService{}
	s.markAPIKeyError("key", "invalid deepseek moderation verdict", 440, http.StatusOK, ContentModerationEngineDeepSeek)
	require.False(t, s.isAPIKeyFrozen("key", time.Now(), ContentModerationEngineDeepSeek))
	require.Equal(t, "error", s.apiKeyStatuses([]string{"key"}, ContentModerationEngineDeepSeek)[0].Status)
}

func TestContentModerationDeepSeekGreetingThroughTestAPIKeys(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Messages []struct{ Role, Content string }
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
		require.Equal(t, "你好", request.Messages[1].Content)
		require.NoError(t, json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"finish_reason": "stop",
				"message":       map[string]string{"content": `{"compliant":true,"category":null,"reason":""}`},
			}},
		}))
	}))
	defer server.Close()
	s := &ContentModerationService{
		httpClient:  server.Client(),
		settingRepo: &contentModerationTestSettingRepo{values: map[string]string{}},
	}
	result, err := s.TestAPIKeys(context.Background(), TestContentModerationAPIKeysInput{
		Engine: ContentModerationEngineDeepSeek, BaseURL: server.URL, APIKeys: []string{"key"}, Prompt: "你好",
	})
	require.NoError(t, err)
	require.NotNil(t, result.AuditResult)
	require.False(t, result.AuditResult.Flagged)
	require.Equal(t, "ok", result.Items[0].Status)
}
