package handler

import (
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestUnsupportedInputItemScheduling(t *testing.T) {
	require.Equal(t, "request_error_not_retryable", openAIForwardFailureReason(503, service.ErrOpenAIUnsupportedInputItem))
	require.Equal(t, "upstream_error", openAIForwardFailureReason(503, nil))
}
