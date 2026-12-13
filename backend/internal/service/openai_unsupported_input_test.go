package service

import (
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"net/http/httptest"
	"testing"
)

func TestUnsupportedInputItemResponse(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	body := []byte(`{"input":[{"role":"user","content":[{"type":"input_image","image_url":"private"},{"type":"input_image"}]},{"type":"reasoning"}]}`)
	require.NoError(t, rejectUnsupportedInputItem(c, 503, body, []byte(`{"error":{"code":"overloaded"}}`)))
	require.False(t, c.Writer.Written())
	require.ErrorIs(t, rejectUnsupportedInputItem(c, 503, body, []byte(`{"error":{"code":"unsupported_input_item"}}`)), ErrOpenAIUnsupportedInputItem)
	require.Equal(t, 400, w.Code)
	require.Contains(t, w.Body.String(), "unsupported_input_item")
	require.Equal(t, 503, c.GetInt(OpsUpstreamStatusCodeKey))
	require.Equal(t, "unsupported_input_item input_types=message,input_image,reasoning", c.GetString(OpsUpstreamErrorDetailKey))
}
