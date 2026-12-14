package service

import (
	"bufio"
	"bytes"
	"io"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// OpenAISIWCEstimateCacheWriteKey disables (when set to false in account
// extra) the cache-write estimate below. Default: enabled.
const OpenAISIWCEstimateCacheWriteKey = "openai_siwc_estimate_cache_write"

// SIWC (ChatGPT plan usage) always reports input_tokens_details.cache_write_tokens
// as 0, even when the request demonstrably populated the prompt cache. To keep
// usage records comparable with API-key upstreams, which report cache writes,
// estimate it as the uncached part of the prompt once the prompt is large
// enough to be cached (1024 tokens), rounded down to the 128-token cache block.
const (
	siwcCacheMinPromptTokens = 1024
	siwcCacheBlockTokens     = 128
)

func estimateSIWCCacheWriteTokens(inputTokens, cachedTokens int64) int64 {
	if inputTokens < siwcCacheMinPromptTokens {
		return 0
	}
	uncached := inputTokens - cachedTokens
	if uncached <= 0 {
		return 0
	}
	return uncached / siwcCacheBlockTokens * siwcCacheBlockTokens
}

func siwcEstimateCacheWriteEnabled(account *Account) bool {
	if account == nil || account.Extra == nil {
		return true
	}
	if v, ok := account.Extra[OpenAISIWCEstimateCacheWriteKey].(bool); ok {
		return v
	}
	return true
}

// withSIWCEstimatedCacheWrite fills a zero cache_write_tokens in a usage
// object at path (e.g. "response.usage" or "usage").
func withSIWCEstimatedCacheWrite(data []byte, path string) []byte {
	usage := gjson.GetBytes(data, path)
	if !usage.IsObject() || usage.Get("input_tokens_details.cache_write_tokens").Int() > 0 {
		return data
	}
	est := estimateSIWCCacheWriteTokens(usage.Get("input_tokens").Int(), usage.Get("input_tokens_details.cached_tokens").Int())
	if est <= 0 {
		return data
	}
	out, err := sjson.SetBytes(data, path+".input_tokens_details.cache_write_tokens", est)
	if err != nil {
		return data
	}
	return out
}

// newSIWCCacheWriteEstimateStream rewrites terminal Responses SSE events so
// their usage carries the estimated cache write. Other lines pass unchanged.
func newSIWCCacheWriteEstimateStream(source io.ReadCloser) io.ReadCloser {
	pr, pw := io.Pipe()
	go func() {
		defer func() { _ = source.Close() }()
		reader := bufio.NewReaderSize(source, 64*1024)
		for {
			line, err := reader.ReadBytes('\n')
			if len(line) > 0 {
				if bytes.HasPrefix(line, []byte("data:")) && bytes.Contains(line, []byte(`"usage"`)) {
					payload := bytes.TrimSpace(line[len("data:"):])
					switch gjson.GetBytes(payload, "type").String() {
					case "response.completed", "response.incomplete", "response.done", "response.failed":
						rewritten := withSIWCEstimatedCacheWrite(payload, "response.usage")
						if !bytes.Equal(rewritten, payload) {
							line = append(append([]byte("data: "), rewritten...), '\n')
						}
					}
				}
				if _, werr := pw.Write(line); werr != nil {
					_ = pw.CloseWithError(werr)
					return
				}
			}
			if err != nil {
				if err == io.EOF {
					_ = pw.Close()
				} else {
					_ = pw.CloseWithError(err)
				}
				return
			}
		}
	}()
	return pr
}
