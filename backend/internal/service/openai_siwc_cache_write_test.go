package service

import (
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestEstimateSIWCCacheWriteTokens(t *testing.T) {
	require.Equal(t, int64(0), estimateSIWCCacheWriteTokens(800, 0))
	require.Equal(t, int64(12416), estimateSIWCCacheWriteTokens(12518, 0))
	require.Equal(t, int64(128), estimateSIWCCacheWriteTokens(12518, 12288))
	require.Equal(t, int64(0), estimateSIWCCacheWriteTokens(12288, 12288))
}

func TestSIWCCacheWriteEstimateStreamRewritesOnlyTerminalUsage(t *testing.T) {
	in := "event: response.output_text.delta\n" +
		`data: {"type":"response.output_text.delta","delta":"usage"}` + "\n\n" +
		"event: response.completed\n" +
		`data: {"type":"response.completed","response":{"id":"r","usage":{"input_tokens":12518,"input_tokens_details":{"cache_write_tokens":0,"cached_tokens":0},"output_tokens":5}}}` + "\n\n"
	out, err := io.ReadAll(newSIWCCacheWriteEstimateStream(io.NopCloser(strings.NewReader(in))))
	require.NoError(t, err)
	parts := strings.Split(string(out), "\n\n")
	require.Contains(t, parts[0], `"delta":"usage"`)
	data := parts[1][strings.Index(parts[1], "data: ")+6:]
	require.Equal(t, int64(12416), gjson.Get(data, "response.usage.input_tokens_details.cache_write_tokens").Int())
	require.Equal(t, int64(12518), gjson.Get(data, "response.usage.input_tokens").Int())
}

func TestSIWCCacheWriteEstimateKeepsReportedValueAndRespectsGroupToggle(t *testing.T) {
	data := []byte(`{"usage":{"input_tokens":5000,"input_tokens_details":{"cache_write_tokens":64,"cached_tokens":0}}}`)
	require.Equal(t, string(data), string(withSIWCEstimatedCacheWrite(data, "usage")))
	require.False(t, siwcEstimateCacheWriteEnabled(nil))
	require.False(t, siwcEstimateCacheWriteEnabled(&Group{}))
	require.True(t, siwcEstimateCacheWriteEnabled(&Group{SIWCEstimateCacheWrite: true}))
}
