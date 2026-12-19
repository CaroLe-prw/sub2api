package migrations

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGroupSIWCEstimateCacheWriteMigration(t *testing.T) {
	content, err := FS.ReadFile("261_group_siwc_estimate_cache_write.sql")
	require.NoError(t, err)

	sql := strings.Join(strings.Fields(string(content)), " ")
	require.Contains(t, sql,
		"ADD COLUMN IF NOT EXISTS siwc_estimate_cache_write BOOLEAN NOT NULL DEFAULT FALSE")
	require.Contains(t, sql, "COMMENT ON COLUMN groups.siwc_estimate_cache_write")
}
