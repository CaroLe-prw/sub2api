package service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func codexPrefixTestInput() []any {
	return []any{
		map[string]any{"type": "additional_tools", "tools": []any{}},
		map[string]any{"type": responsesConfigurationUpdate, "reasoning": map[string]any{"effort": "high"}},
		map[string]any{"type": "message", "role": "developer", "content": "client policy"},
		map[string]any{"type": "message", "role": "user", "content": "hi"},
	}
}

func TestCodexInitialDeveloperInstructionsSkipsLeadingConfigItems(t *testing.T) {
	require.Equal(t, "client policy", codexInitialDeveloperInstructions(map[string]any{"input": codexPrefixTestInput()}))
	require.Empty(t, codexInitialDeveloperInstructions(map[string]any{"input": []any{
		map[string]any{"type": responsesConfigurationUpdate},
	}}))
}

func TestApplyCodexCacheableInstructionsTemplateReplacesPrefixAfterConfigItems(t *testing.T) {
	body := map[string]any{"input": codexPrefixTestInput()}
	require.True(t, applyCodexCacheableInstructionsTemplate(body, "server rules\n\nclient policy", "client policy"))
	input := siwcTestSlice(t, body["input"])
	require.Len(t, input, 4)
	require.Equal(t, "additional_tools", siwcTestMap(t, input[0])["type"])
	require.Equal(t, responsesConfigurationUpdate, siwcTestMap(t, input[1])["type"])
	require.Equal(t, "server rules\n\nclient policy", siwcTestMap(t, input[2])["content"])
}

func TestApplyCodexCacheableInstructionsTemplateInsertsAfterConfigItems(t *testing.T) {
	body := map[string]any{"input": []any{
		map[string]any{"type": responsesConfigurationUpdate},
		map[string]any{"type": "message", "role": "user", "content": "hi"},
	}}
	require.True(t, applyCodexCacheableInstructionsTemplate(body, "server rules", ""))
	input := siwcTestSlice(t, body["input"])
	require.Len(t, input, 3)
	require.Equal(t, responsesConfigurationUpdate, siwcTestMap(t, input[0])["type"])
	require.Equal(t, "developer", siwcTestMap(t, input[1])["role"])
	require.Equal(t, "server rules", siwcTestMap(t, input[1])["content"])
	require.Equal(t, "user", siwcTestMap(t, input[2])["role"])
}
