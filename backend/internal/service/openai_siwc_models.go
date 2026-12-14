package service

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"strings"

	"github.com/tidwall/gjson"
)

const siwcModelsURL = "https://api.openai.com/v1/models"

// FetchSIWCModelSlugs lists the models available to a SIWC (ChatGPT plan
// usage) account. Per OpenAI's SIWC contract the same access token used for
// inference may call GET /v1/models; the response carries a "models" array of
// {slug, display_name, visibility}. Only entries meant for display
// (visibility "list", or no visibility field) are returned.
func (s *OpenAIGatewayService) FetchSIWCModelSlugs(ctx context.Context, account *Account) ([]string, []byte, error) {
	if s == nil || account == nil || !account.IsSIWCEnabled() {
		return nil, nil, fmt.Errorf("SIWC account is required")
	}
	if s.httpUpstream == nil {
		return nil, nil, fmt.Errorf("upstream HTTP client is not configured")
	}
	token, kind, err := s.GetAccessToken(ctx, account)
	if err != nil {
		return nil, nil, fmt.Errorf("SIWC token: %w", err)
	}
	if kind != "siwc" || strings.TrimSpace(token) == "" {
		return nil, nil, fmt.Errorf("SIWC is not authorized for this account")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, siwcModelsURL, nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Sub2API ("+runtime.GOOS+"; "+runtime.GOARCH+")")
	req = req.WithContext(WithHTTPUpstreamProfile(req.Context(), HTTPUpstreamProfileOpenAI))
	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}
	resp, err := s.httpUpstream.Do(req, proxyURL, account.ID, account.Concurrency)
	if err != nil {
		return nil, nil, fmt.Errorf("SIWC model list request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, nil, fmt.Errorf("read SIWC model list: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, body, fmt.Errorf("SIWC model list returned HTTP %d", resp.StatusCode)
	}
	slugs := parseSIWCModelSlugs(body)
	if len(slugs) == 0 {
		return nil, body, fmt.Errorf("SIWC model list returned no models")
	}
	return slugs, body, nil
}

func parseSIWCModelSlugs(body []byte) []string {
	seen := map[string]bool{}
	var out []string
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	for _, m := range gjson.GetBytes(body, "models").Array() {
		if v := m.Get("visibility"); v.Exists() && v.String() != "list" {
			continue
		}
		add(m.Get("slug").String())
	}
	if len(out) == 0 { // tolerate the standard OpenAI list shape as well
		for _, m := range gjson.GetBytes(body, "data").Array() {
			add(m.Get("id").String())
		}
	}
	return out
}
