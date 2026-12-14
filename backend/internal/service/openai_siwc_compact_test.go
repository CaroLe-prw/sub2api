package service

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestSIWCCompactSummaryBodyAppendsPromptAndDisablesTools(t *testing.T) {
	req := map[string]any{"model": "gpt-6-astra", "instructions": "rules", "prompt_cache_key": "k1",
		"tools":  []any{map[string]any{"type": "function", "name": "shell"}},
		"input":  []any{map[string]any{"type": "message", "role": "user", "content": "build it"}},
		"stream": true}
	raw, err := buildSIWCCompactSummaryBody(req)
	require.NoError(t, err)
	require.Equal(t, "gpt-6-astra", gjson.GetBytes(raw, "model").String())
	require.False(t, gjson.GetBytes(raw, "stream").Bool())
	require.Equal(t, "none", gjson.GetBytes(raw, "tool_choice").String())
	require.Equal(t, "k1", gjson.GetBytes(raw, "prompt_cache_key").String())
	require.Equal(t, int64(2), gjson.GetBytes(raw, "input.#").Int())
	require.Contains(t, gjson.GetBytes(raw, "input.1.content.0.text").String(), "CONTEXT CHECKPOINT COMPACTION")
}

func TestSIWCCompactionOutputKeepsUserMessagesAndAppendsSummary(t *testing.T) {
	req := map[string]any{"input": []any{
		map[string]any{"type": "message", "role": "developer", "content": "sys"},
		map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "first ask"}}},
		map[string]any{"type": "function_call", "name": "shell"},
		map[string]any{"type": "message", "role": "user", "content": siwcCompactSummaryPrefix + "\nold summary"},
		map[string]any{"type": "message", "role": "user", "content": "second ask"},
	}}
	out := buildSIWCCompactionOutput(req, "new summary")
	raw, _ := json.Marshal(out)
	require.Equal(t, int64(3), gjson.GetBytes(raw, "#").Int())
	require.Equal(t, "first ask", gjson.GetBytes(raw, "0.content.0.text").String())
	require.Equal(t, "second ask", gjson.GetBytes(raw, "1.content.0.text").String())
	last := gjson.GetBytes(raw, "2.content.0.text").String()
	require.True(t, strings.HasPrefix(last, siwcCompactSummaryPrefix))
	require.True(t, strings.HasSuffix(last, "new summary"))
	require.NotContains(t, string(raw), "old summary")
}

func TestExtractSIWCResponseTextJoinsOutputText(t *testing.T) {
	body := []byte(`{"output":[{"type":"reasoning"},{"type":"message","content":[{"type":"output_text","text":" a"},{"type":"output_text","text":"b "}]}]}`)
	require.Equal(t, "ab", extractSIWCResponseText(body))
}

func TestSIWCNativeCompactBodyRequestsServerCompaction(t *testing.T) {
	req := map[string]any{"model": "gpt-6-astra", "prompt_cache_key": "k",
		"tools": []any{map[string]any{"type": "function", "name": "shell"}},
		"input": []any{map[string]any{"type": "message", "role": "user", "content": "hi"}}}
	raw, err := buildSIWCNativeCompactBody(req)
	require.NoError(t, err)
	require.True(t, gjson.GetBytes(raw, "stream").Bool())
	require.Equal(t, "compaction", gjson.GetBytes(raw, "context_management.0.type").String())
	require.Equal(t, int64(siwcNativeCompactThreshold), gjson.GetBytes(raw, "context_management.0.compact_threshold").Int())
	require.Equal(t, "none", gjson.GetBytes(raw, "tool_choice").String())
	require.Equal(t, "developer", gjson.GetBytes(raw, "input.1.role").String())
	require.Equal(t, "k", gjson.GetBytes(raw, "prompt_cache_key").String())
}

func TestFirstSIWCCompactionItemPicksFirstCompactionAndUsage(t *testing.T) {
	sse := []byte("event: response.output_item.done\n" +
		`data: {"type":"response.output_item.done","item":{"type":"compaction","id":"cmp_1","encrypted_content":"AAA"}}` + "\n\n" +
		`data: {"type":"response.output_item.done","item":{"type":"message","role":"assistant"}}` + "\n\n" +
		`data: {"type":"response.output_item.done","item":{"type":"compaction","id":"cmp_2","encrypted_content":"BBB"}}` + "\n\n" +
		`data: {"type":"response.completed","response":{"usage":{"input_tokens":10,"output_tokens":2}}}` + "\n\n")
	item, usage := firstSIWCCompactionItem(sse)
	require.Equal(t, "cmp_1", item["id"])
	require.Equal(t, "AAA", item["encrypted_content"])
	require.Equal(t, int64(10), gjson.GetBytes(usage, "input_tokens").Int())

	none, _ := firstSIWCCompactionItem([]byte(`data: {"type":"response.output_item.done","item":{"type":"message"}}` + "\n"))
	require.Nil(t, none)
}

func TestRetainedSIWCCompactUserMessagesDropsNonUserItems(t *testing.T) {
	req := map[string]any{"input": []any{
		map[string]any{"type": "message", "role": "user", "content": "a"},
		map[string]any{"type": "message", "role": "assistant", "content": "x"},
		map[string]any{"type": "compaction", "encrypted_content": "old"},
		map[string]any{"type": "message", "role": "user", "content": "b"},
	}}
	out := retainedSIWCCompactUserMessages(req)
	raw, _ := json.Marshal(out)
	require.Equal(t, int64(2), gjson.GetBytes(raw, "#").Int())
	require.Equal(t, "a", gjson.GetBytes(raw, "0.content.0.text").String())
	require.Equal(t, "b", gjson.GetBytes(raw, "1.content.0.text").String())
}

func TestSIWCNormalizeGivesFunctionNamespacesADescription(t *testing.T) {
	raw, err := normalizeSIWCBody([]byte(`{"tools":[{"type":"function","name":"shell","parameters":{"type":"object"}},{"type":"namespace","name":"mcp","tools":[{"type":"function","name":"x"}]}]}`))
	require.NoError(t, err)
	for _, ns := range gjson.GetBytes(raw, "tools").Array() {
		require.Equal(t, "namespace", ns.Get("type").String())
		require.NotEmpty(t, ns.Get("description").String(), ns.Raw)
	}
}

func TestSIWCNormalizeTranslatesCompactionTrigger(t *testing.T) {
	raw, err := normalizeSIWCBody([]byte(`{"input":[{"type":"message","role":"user","content":"hi"},{"type":"compaction_trigger"}]}`))
	require.NoError(t, err)
	require.NotContains(t, string(raw), "compaction_trigger")
	require.Equal(t, "compaction", gjson.GetBytes(raw, "context_management.0.type").String())
	require.Equal(t, "developer", gjson.GetBytes(raw, "input.1.role").String())

	plain, err := normalizeSIWCBody([]byte(`{"input":[{"type":"message","role":"user","content":"hi"}]}`))
	require.NoError(t, err)
	require.False(t, gjson.GetBytes(plain, "context_management").Exists())
}
