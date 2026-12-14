package service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseSIWCModelSlugsKeepsListedModels(t *testing.T) {
	body := []byte(`{"models":[{"slug":"gpt-6.1-sol","display_name":"GPT-6.1 Sol","visibility":"list"},{"slug":"internal-x","visibility":"hide"},{"slug":"gpt-6-astra"},{"slug":"gpt-6.1-sol","visibility":"list"}]}`)
	require.Equal(t, []string{"gpt-6.1-sol", "gpt-6-astra"}, parseSIWCModelSlugs(body))
	require.Equal(t, []string{"a", "b"}, parseSIWCModelSlugs([]byte(`{"data":[{"id":"a"},{"id":"b"}]}`)))
	require.Empty(t, parseSIWCModelSlugs([]byte(`{}`)))
}
