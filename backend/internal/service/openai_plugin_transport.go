package service

import (
	"fmt"
	"net/http"
	"strings"
)

func (s *OpenAIGatewayService) SetPluginManager(manager *PluginManager) {
	s.pluginManager = manager
}

// doOpenAIUpstream 只在 OpenAI OAuth 能力绑定已启用时把真实请求交给插件。
// 插件返回标准 http.Response，响应解析、错误映射、SSE 和计费仍由现有核心链处理。
func (s *OpenAIGatewayService) doOpenAIUpstream(request *http.Request, proxyURL string, account *Account) (*http.Response, error) {
	if account.IsSIWCEnabled() {
		return s.doSIWCUpstream(request, proxyURL, account)
	}
	var err error
	request, err = prepareOpenAIAPIKeyDeviceRequest(request, account)
	if err != nil {
		return nil, &openAIAPIKeyDeviceConvergenceError{cause: err}
	}
	if s.pluginManager != nil {
		response, handled, err := s.pluginManager.RoundTripOpenAIOAuth(request.Context(), request, proxyURL, account)
		if handled {
			return response, err
		}
	}
	// Compress only what goes over the wire, after every step that reads or
	// rewrites the body (including plugins) has run.
	if err := applyCodexRequestCompression(request, account); err != nil {
		return nil, err
	}
	return s.httpUpstream.Do(request, proxyURL, account.ID, account.Concurrency)
}

// doOpenAIAccountTestUpstream 让 OpenAI OAuth 账号测试与真实转发使用同一插件路径。
// API Key 和未命中插件的账号保持各自原有的 HTTPUpstream 行为。
func (s *AccountTestService) doOpenAIAccountTestUpstream(
	request *http.Request,
	proxyURL string,
	account *Account,
	useTLSFallback bool,
) (*http.Response, error) {
	var err error
	request, err = prepareOpenAIAPIKeyDeviceRequest(request, account)
	if err != nil {
		return nil, &openAIAPIKeyDeviceConvergenceError{cause: err}
	}
	if s.pluginManager != nil {
		response, handled, err := s.pluginManager.RoundTripOpenAIOAuth(request.Context(), request, proxyURL, account)
		if handled {
			return response, err
		}
	}
	if useTLSFallback {
		return s.httpUpstream.DoWithTLS(
			request,
			proxyURL,
			account.ID,
			account.Concurrency,
			s.tlsFPProfileService.ResolveTLSProfile(account),
		)
	}
	return s.httpUpstream.Do(request, proxyURL, account.ID, account.Concurrency)
}

func (s *OpenAIGatewayService) doSIWCUpstream(request *http.Request, proxyURL string, account *Account) (*http.Response, error) {
	if request.URL == nil || request.URL.Scheme != "https" || request.URL.Host != "api.openai.com" || request.URL.Path != "/v1/responses" {
		return nil, fmt.Errorf("SIWC request must use the official Responses endpoint")
	}
	authorization := request.Header.Get("Authorization")
	applySIWCRequestHeaders(request)
	request.Host = ""
	resp, err := s.httpUpstream.Do(request, proxyURL, account.ID, account.Concurrency)
	if err == nil && resp != nil && resp.StatusCode == http.StatusUnauthorized && s.siwcService != nil {
		var cache OpenAITokenCache
		if s.openAITokenProvider != nil {
			cache = s.openAITokenProvider.tokenCache
		}
		s.siwcService.rejectSIWCAccessToken(request.Context(), account, strings.TrimPrefix(authorization, "Bearer "), cache)
	}
	return resp, err
}
