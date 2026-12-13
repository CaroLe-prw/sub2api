package service

import (
	"errors"
	"net/http"
	"regexp"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

var ErrOpenAIUnsupportedInputItem = errors.New("unsupported_input_item")
var inputItemTypeName = regexp.MustCompile("^[a-zA-Z0-9_-]{1,64}$")

// Keep the original upstream status for diagnostics even when a gateway wraps a request error in a 503.
func rejectUnsupportedInputItem(c *gin.Context, status int, request, response []byte) error {
	if gjson.GetBytes(response, "error.code").String() != "unsupported_input_item" {
		return nil
	}
	const msg = "The model does not support one or more input items. Remove unsupported items and retry."
	setOpsUpstreamError(c, status, msg, "unsupported_input_item input_types="+openAIInputTypeSummary(request))
	c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"type": "invalid_request_error", "code": "unsupported_input_item", "param": "input", "message": msg}})
	return ErrOpenAIUnsupportedInputItem
}

func openAIInputTypeSummary(body []byte) string {
	input := gjson.GetBytes(body, "input")
	if input.Type == gjson.String {
		return "text"
	}
	if !input.IsArray() {
		return "unknown"
	}
	seen := map[string]bool{}
	var names []string
	add := func(item gjson.Result) bool {
		name := item.Get("type").String()
		if name == "" && item.Get("role").Exists() {
			name = "message"
		}
		if !inputItemTypeName.MatchString(name) {
			name = "unknown"
		}
		if !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
		return len(names) < 32
	}
	input.ForEach(func(_, item gjson.Result) bool {
		if !add(item) {
			return false
		}
		if content := item.Get("content"); content.IsArray() {
			content.ForEach(func(_, part gjson.Result) bool { return add(part) })
		}
		return len(names) < 32
	})
	return strings.Join(names, ",")
}
