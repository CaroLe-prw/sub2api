package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
)

// SIWC (ChatGPT plan usage) only serves /v1/responses; there is no upstream
// /responses/compact. Codex remote compaction is therefore emulated: the
// conversation is summarized through the regular SIWC Responses route and the
// summary is returned in the compaction shape Codex expects, i.e. the recent
// user messages followed by Codex's standard summary hand-off message.
const (
	siwcCompactSummaryPrefix = "Another language model started to solve this problem and produced a summary of its thinking process. " +
		"You also have access to the state of the tools that were used by that language model. Use this to build on " +
		"the work that has already been done and avoid duplicating work. Here is the summary produced by the other " +
		"language model, use the information in this summary to assist with your own analysis:"
	siwcCompactSummaryPrompt = "You are performing a CONTEXT CHECKPOINT COMPACTION. Create a handoff summary for another LLM that will " +
		"resume the task. Include: the user goal and constraints, current progress and key decisions, important " +
		"files, commands, identifiers and results, what remains to be done, and any critical context needed to " +
		"continue without repeating work. Be concise but complete. Do not call tools; reply with the summary only."
	siwcCompactUserMessageBudget = 80000
)

func siwcCompactTextOf(content any) string {
	switch v := content.(type) {
	case string:
		return v
	case []any:
		parts := make([]string, 0, len(v))
		for _, raw := range v {
			if part, ok := raw.(map[string]any); ok {
				if text, ok := part["text"].(string); ok {
					parts = append(parts, text)
				}
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

func buildSIWCCompactSummaryBody(req map[string]any) ([]byte, error) {
	var history []any
	if items, ok := req["input"].([]any); ok {
		history = append(history, items...)
	} else if text := siwcCompactTextOf(req["input"]); text != "" {
		history = append(history, map[string]any{"type": "message", "role": "user",
			"content": []any{map[string]any{"type": "input_text", "text": text}}})
	}
	history = append(history, map[string]any{"type": "message", "role": "user",
		"content": []any{map[string]any{"type": "input_text", "text": siwcCompactSummaryPrompt}}})
	body := map[string]any{"model": req["model"], "stream": false, "store": false, "input": history}
	for _, key := range []string{"instructions", "tools", "reasoning", "text", "prompt_cache_key"} {
		if v, ok := req[key]; ok && v != nil {
			body[key] = v
		}
	}
	if tools, ok := body["tools"].([]any); ok && len(tools) > 0 {
		body["tool_choice"] = "none"
	}
	return json.Marshal(body)
}

func buildSIWCCompactionOutput(req map[string]any, summary string) []any {
	items, _ := req["input"].([]any)
	var users []any
	used := 0
	for i := len(items) - 1; i >= 0; i-- {
		item, ok := items[i].(map[string]any)
		if !ok || item["role"] != "user" {
			continue
		}
		if t, _ := item["type"].(string); t != "" && t != "message" {
			continue
		}
		text := siwcCompactTextOf(item["content"])
		if text == "" || strings.HasPrefix(text, siwcCompactSummaryPrefix) {
			continue
		}
		if used+len(text) > siwcCompactUserMessageBudget {
			break
		}
		used += len(text)
		users = append(users, map[string]any{"type": "message", "role": "user",
			"content": []any{map[string]any{"type": "input_text", "text": text}}})
	}
	for i, j := 0, len(users)-1; i < j; i, j = i+1, j-1 {
		users[i], users[j] = users[j], users[i]
	}
	return append(users, map[string]any{"type": "message", "role": "user",
		"content": []any{map[string]any{"type": "input_text", "text": siwcCompactSummaryPrefix + "\n" + summary}}})
}

func extractSIWCResponseText(body []byte) string {
	var b strings.Builder
	for _, item := range gjson.GetBytes(body, "output").Array() {
		if item.Get("type").String() != "message" {
			continue
		}
		for _, part := range item.Get("content").Array() {
			if part.Get("type").String() == "output_text" {
				_, _ = b.WriteString(part.Get("text").String())
			}
		}
	}
	return strings.TrimSpace(b.String())
}

// siwcCaptureWriter buffers the inner non-streaming Responses reply so it can
// be converted into a compaction response before anything reaches the client.
type siwcCaptureWriter struct {
	gin.ResponseWriter
	header http.Header
	body   bytes.Buffer
	status int
}

func (w *siwcCaptureWriter) Header() http.Header { return w.header }
func (w *siwcCaptureWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
}
func (w *siwcCaptureWriter) WriteHeaderNow() {
	if w.status == 0 {
		w.status = http.StatusOK
	}
}
func (w *siwcCaptureWriter) Write(b []byte) (int, error) {
	w.WriteHeaderNow()
	return w.body.Write(b)
}
func (w *siwcCaptureWriter) WriteString(s string) (int, error) {
	w.WriteHeaderNow()
	return w.body.WriteString(s)
}
func (w *siwcCaptureWriter) Written() bool { return w.status != 0 }
func (w *siwcCaptureWriter) Status() int {
	if w.status == 0 {
		return http.StatusOK
	}
	return w.status
}
func (w *siwcCaptureWriter) Size() int {
	if w.status == 0 {
		return -1
	}
	return w.body.Len()
}
func (w *siwcCaptureWriter) Flush() {}

// siwcNativeCompactThreshold is passed as context_management.compact_threshold
// so the upstream always compacts the supplied window. Requests whose body is
// clearly below it go straight to the text-summary fallback.
const (
	siwcNativeCompactThreshold    = 1000
	siwcNativeCompactMinBodyBytes = 6000
	siwcNativeCompactTail         = "Context checkpoint only. Reply with exactly: OK"
)

// buildSIWCNativeCompactBody asks the SIWC Responses route for server-side
// compaction (context_management), which yields the same encrypted
// "compaction" item that native /responses/compact returns. A trailing
// developer instruction keeps the incidental model reply to a few tokens.
func buildSIWCNativeCompactBody(req map[string]any) ([]byte, error) {
	var history []any
	if items, ok := req["input"].([]any); ok {
		history = append(history, items...)
	} else if text := siwcCompactTextOf(req["input"]); text != "" {
		history = append(history, map[string]any{"type": "message", "role": "user",
			"content": []any{map[string]any{"type": "input_text", "text": text}}})
	}
	history = append(history, map[string]any{"type": "message", "role": "developer",
		"content": []any{map[string]any{"type": "input_text", "text": siwcNativeCompactTail}}})
	body := map[string]any{"model": req["model"], "stream": true, "store": false, "input": history,
		"context_management": []any{map[string]any{"type": "compaction", "compact_threshold": siwcNativeCompactThreshold}}}
	for _, key := range []string{"instructions", "tools", "reasoning", "text", "prompt_cache_key"} {
		if v, ok := req[key]; ok && v != nil {
			body[key] = v
		}
	}
	if tools, ok := body["tools"].([]any); ok && len(tools) > 0 {
		body["tool_choice"] = "none"
	}
	return json.Marshal(body)
}

// firstSIWCCompactionItem returns the first compaction item and the terminal
// usage from a captured Responses SSE stream.
func firstSIWCCompactionItem(sse []byte) (item map[string]any, usage json.RawMessage) {
	for _, line := range bytes.Split(sse, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		data := bytes.TrimSpace(line[5:])
		switch gjson.GetBytes(data, "type").String() {
		case "response.output_item.done":
			if item == nil && gjson.GetBytes(data, "item.type").String() == "compaction" &&
				gjson.GetBytes(data, "item.encrypted_content").String() != "" {
				var parsed map[string]any
				if json.Unmarshal([]byte(gjson.GetBytes(data, "item").Raw), &parsed) == nil {
					item = parsed
				}
			}
		case "response.completed", "response.incomplete":
			if u := gjson.GetBytes(data, "response.usage"); u.Exists() {
				usage = json.RawMessage(u.Raw)
			}
		}
	}
	return item, usage
}

// retainedSIWCCompactUserMessages mirrors native compaction: prior user
// messages are kept verbatim (within a budget, newest first), everything else
// is represented by the compaction item.
func retainedSIWCCompactUserMessages(req map[string]any) []any {
	out := buildSIWCCompactionOutput(req, "")
	return out[:len(out)-1]
}

func (s *OpenAIGatewayService) runSIWCCompactInner(ctx context.Context, c *gin.Context, account *Account, body []byte, start time.Time) (*OpenAIForwardResult, *siwcCaptureWriter, error) {
	origPath := c.Request.URL.Path
	c.Request.URL.Path = strings.TrimSuffix(strings.TrimRight(origPath, "/"), "/compact")
	origWriter := c.Writer
	capture := &siwcCaptureWriter{ResponseWriter: origWriter, header: make(http.Header)}
	c.Writer = capture
	defer func() {
		c.Writer = origWriter
		c.Request.URL.Path = origPath
	}()
	result, err := s.forwardSIWC(ctx, c, account, body, start)
	return result, capture, err
}

func writeSIWCCompaction(c *gin.Context, output []any, usage json.RawMessage) error {
	out := map[string]any{
		"id":         "resp_cmp_" + strings.ReplaceAll(uuid.NewString(), "-", ""),
		"object":     "response.compaction",
		"created_at": time.Now().Unix(),
		"output":     output,
		"usage":      json.RawMessage(`{}`),
	}
	if len(usage) > 0 {
		out["usage"] = usage
	}
	payload, err := json.Marshal(out)
	if err != nil {
		return err
	}
	c.Header("Cache-Control", "no-store")
	c.Data(http.StatusOK, "application/json; charset=utf-8", payload)
	return nil
}

func relaySIWCCompactCapture(c *gin.Context, capture *siwcCaptureWriter) {
	if capture.Written() {
		c.Data(capture.Status(), firstNonEmpty(capture.header.Get("Content-Type"), "application/json"), capture.body.Bytes())
	}
}

func (s *OpenAIGatewayService) forwardSIWCCompact(ctx context.Context, c *gin.Context, account *Account, body []byte, start time.Time) (*OpenAIForwardResult, error) {
	var req map[string]any
	if json.Unmarshal(body, &req) != nil || req == nil {
		return nil, badSIWCCompactRequest()
	}

	// 1) Native: server-side compaction -> encrypted compaction item.
	if len(body) >= siwcNativeCompactMinBodyBytes {
		nativeBody, err := buildSIWCNativeCompactBody(req)
		if err != nil {
			return nil, err
		}
		result, capture, ferr := s.runSIWCCompactInner(ctx, c, account, nativeBody, start)
		if ferr != nil {
			relaySIWCCompactCapture(c, capture)
			return result, ferr
		}
		if capture.Status() == http.StatusOK {
			if item, usage := firstSIWCCompactionItem(capture.body.Bytes()); item != nil {
				output := append(retainedSIWCCompactUserMessages(req), item)
				return result, writeSIWCCompaction(c, output, usage)
			}
		}
		// No compaction item (or a non-200 body): fall through to the text summary.
	}

	// 2) Fallback: plain-text hand-off summary (same shape as Codex local compaction).
	summaryBody, err := buildSIWCCompactSummaryBody(req)
	if err != nil {
		return nil, err
	}
	result, capture, ferr := s.runSIWCCompactInner(ctx, c, account, summaryBody, start)
	if ferr != nil {
		relaySIWCCompactCapture(c, capture)
		return result, ferr
	}
	if capture.Status() != http.StatusOK {
		relaySIWCCompactCapture(c, capture)
		return result, nil
	}
	summary := extractSIWCResponseText(capture.body.Bytes())
	if summary == "" {
		c.JSON(http.StatusBadGateway, gin.H{"error": gin.H{"type": "upstream_error", "code": "OPENAI_SIWC_COMPACT_EMPTY",
			"message": "SIWC compaction produced no summary"}})
		return result, fmt.Errorf("non-streaming openai protocol error: SIWC compaction produced no summary")
	}
	var usage json.RawMessage
	if u := gjson.GetBytes(capture.body.Bytes(), "usage"); u.Exists() {
		usage = json.RawMessage(u.Raw)
	}
	return result, writeSIWCCompaction(c, buildSIWCCompactionOutput(req, summary), usage)
}

func badSIWCCompactRequest() error {
	return infraerrors.BadRequest("OPENAI_SIWC_INVALID_REQUEST", "Invalid compaction request")
}
