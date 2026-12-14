package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func normalizeSIWCBody(body []byte) ([]byte, error) {
	prepared, err := prepareSIWCProtocol(nil, body)
	if err != nil {
		return nil, err
	}
	body = prepared
	var payload map[string]any
	if json.Unmarshal(body, &payload) != nil || payload == nil {
		return nil, infraerrors.BadRequest("OPENAI_SIWC_INVALID_REQUEST", "Invalid Responses request")
	}
	// This route has no server-side conversation storage or hosted tool_search.
	for _, key := range []string{"background", "conversation", "previous_response_id", "max_output_tokens", "max_completion_tokens", "max_tool_calls", "metadata", "moderation", "multi_agent", "prompt", "prompt_cache_retention", "prompt_cache_options", "safety_identifier", "temperature", "top_logprobs", "top_p", "truncation", "user", "client_metadata"} {
		delete(payload, key)
	}
	payload["store"] = false
	payload["stream"] = true
	if text, ok := payload["input"].(string); ok {
		payload["input"] = []any{map[string]any{"type": "message", "role": "user", "content": text}}
	}
	if payload["input"] == nil {
		payload["input"] = []any{}
	}
	compactionTriggered := false
	if items, ok := payload["input"].([]any); ok {
		kept := make([]any, 0, len(items))
		for _, raw := range items {
			if item, ok := raw.(map[string]any); ok {
				if item["type"] == "configuration_update" {
					if update, ok := item["reasoning"].(map[string]any); ok {
						if effort, ok := update["effort"].(string); ok && effort != "" {
							reasoning, _ := payload["reasoning"].(map[string]any)
							if reasoning == nil {
								reasoning = map[string]any{}
							}
							reasoning["effort"] = effort
							payload["reasoning"] = reasoning
						}
					}
					continue
				}
				if item["type"] == "compaction_trigger" {
					// Codex remote compaction v2 asks for server-side compaction with a
					// trigger item that subscription sharing rejects; request the same
					// compaction through context_management instead.
					compactionTriggered = true
					continue
				}

				if item["type"] == "image_generation_call" {
					// Text history has no provider-side image item ID. Do not
					// silently invalidate item_reference links to this event.
					imageID, _ := item["id"].(string)
					for _, other := range items {
						reference, _ := other.(map[string]any)
						referenceID, _ := reference["id"].(string)
						if reference["type"] == "item_reference" && imageID != "" && referenceID == imageID {
							return nil, infraerrors.BadRequest("OPENAI_SIWC_UNSUPPORTED_INPUT", "An image-generation item is referenced by its protocol ID; use a compatible route. History was not removed.")
						}
					}
					converted, err := convertSIWCFailedImageHistory(item)
					if err != nil {
						return nil, err
					}
					kept = append(kept, converted)
					continue
				}
				if item["type"] == "agent_message" {
					converted, err := convertSIWCAgentMessage(item)
					if err != nil {
						return nil, err
					}
					kept = append(kept, converted)
					continue
				}
				if item["role"] == "system" {
					item["role"] = "developer"
				}
			}
			kept = append(kept, raw)
		}
		if compactionTriggered {
			kept = append(kept, map[string]any{"type": "message", "role": "developer",
				"content": []any{map[string]any{"type": "input_text", "text": siwcNativeCompactTail}}})
			payload["context_management"] = []any{map[string]any{"type": "compaction", "compact_threshold": siwcNativeCompactThreshold}}
			if _, hasTools := payload["tools"]; hasTools {
				payload["tool_choice"] = "none"
			}
		}
		payload["input"] = kept
	}
	if tools, ok := payload["tools"].([]any); ok {
		var local []any
		grouped := make([]any, 0, len(tools))
		for _, raw := range tools {
			tool, ok := raw.(map[string]any)
			if !ok {
				return nil, errors.New("invalid SIWC tool declaration")
			}
			switch tool["type"] {
			case "function", "custom":
				local = append(local, tool)
			case "namespace":
				children, _ := tool["tools"].([]any)
				for _, child := range children {
					entry, ok := child.(map[string]any)
					if !ok || (entry["type"] != "function" && entry["type"] != "custom") {
						return nil, infraerrors.BadRequest("OPENAI_SIWC_UNSUPPORTED_TOOL", "SIWC namespaces support function/custom tools")
					}
				}
				if desc, _ := tool["description"].(string); strings.TrimSpace(desc) == "" {
					name, _ := tool["name"].(string)
					tool["description"] = strings.TrimSpace("Tools in namespace " + name)
				}
				grouped = append(grouped, tool)
			case "web_search", "web_search_preview":
				grouped = append(grouped, tool)
			default:
				return nil, infraerrors.BadRequest("OPENAI_SIWC_UNSUPPORTED_TOOL", "SIWC does not support this hosted tool; select Codex or use function/custom tools")
			}
		}
		if len(local) > 0 {
			merged := false
			for _, raw := range grouped {
				if namespace, ok := raw.(map[string]any); ok && namespace["type"] == "namespace" && namespace["name"] == "functions" {
					children, _ := namespace["tools"].([]any)
					namespace["tools"] = append(children, local...)
					merged = true
					break
				}
			}
			if !merged {
				grouped = append(grouped, map[string]any{"type": "namespace", "name": "functions", "description": "Client-defined functions", "tools": local})
			}
		}
		payload["tools"] = grouped
	}
	if err := normalizeSIWCHistory(payload); err != nil {
		return nil, err
	}
	return json.Marshal(payload)
}

// convertSIWCAgentMessage rewrites a Codex multi-agent `agent_message` input
// item, which subscription sharing rejects as an input type, into a developer
// text message. Text-only messages (e.g. a child agent's FINAL_ANSWER) keep
// their full content. Messages carrying `encrypted_content` (e.g. NEW_TASK
// payloads produced by spawn_agent) cannot be forwarded: subscription sharing
// accepts only text/image/file content and the payload has no plaintext copy.
func convertSIWCAgentMessage(item map[string]any) (map[string]any, error) {
	parts, ok := item["content"].([]any)
	if !ok {
		if text, isText := item["content"].(string); isText {
			parts = []any{map[string]any{"type": "input_text", "text": text}}
		}
	}
	if len(parts) == 0 {
		return nil, infraerrors.BadRequest("OPENAI_SIWC_UNSUPPORTED_INPUT", "Empty agent_message content; resend the complete child task.")
	}
	content := make([]any, 0, len(parts))
	for _, raw := range parts {
		part, ok := raw.(map[string]any)
		if !ok {
			return nil, infraerrors.BadRequest("OPENAI_SIWC_UNSUPPORTED_INPUT", "Invalid agent_message content")
		}
		switch part["type"] {
		case "input_text", "output_text", "text":
			text, ok := part["text"].(string)
			if !ok {
				return nil, infraerrors.BadRequest("OPENAI_SIWC_UNSUPPORTED_INPUT", "Invalid agent_message text; resend the complete child task.")
			}
			content = append(content, map[string]any{"type": "input_text", "text": text})
		default:
			return nil, infraerrors.BadRequest("OPENAI_SIWC_UNSUPPORTED_INPUT",
				"This task history contains an unsupported agent message part. Reissue the original task from its parent using the current client-agent adapter, or use a route supporting encrypted agent messages. The original task was not modified.")
		}
	}
	identity := map[string]string{}
	for _, key := range []string{"author", "recipient"} {
		if value, ok := item[key].(string); ok && value != "" {
			identity[key] = value
		}
	}
	if len(identity) > 0 {
		routing, _ := json.Marshal(identity)
		content = append(content, map[string]any{"type": "input_text", "text": "Agent message routing: " + string(routing)})
	}
	return map[string]any{"type": "message", "role": "developer", "content": content}, nil
}

func (s *OpenAIGatewayService) buildSIWCRequest(ctx context.Context, c *gin.Context, body []byte, token string) (*http.Request, error) {
	if suffix := openAIResponsesRequestPathSuffix(c); suffix != "" {
		return nil, infraerrors.BadRequest("OPENAI_SIWC_UNSUPPORTED_ENDPOINT", "SIWC supports /v1/responses; compact and other endpoints are unavailable")
	}
	if token == "" {
		return nil, infraerrors.BadRequest("OPENAI_SIWC_AUTH_REQUIRED", "Authorize SIWC for this account first")
	}
	protocolBody, err := prepareSIWCProtocol(c, body)
	if err != nil {
		return nil, err
	}
	clientBody, err := prepareSIWCClientAgentTools(c, protocolBody)
	if err != nil {
		return nil, err
	}
	normalized, err := normalizeSIWCBody(clientBody)
	if err != nil {
		return nil, err
	}
	// Apply only verified image-format and nullable strict-schema repairs.
	normalized, err = repairSIWCKnownInputs(ctx, normalized)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.openai.com/v1/responses", bytes.NewReader(normalized))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req = withSIWCRequestIdentity(req, c, codexAccountIdentitySource(c, nil), gjson.GetBytes(normalized, "prompt_cache_key").String())
	applySIWCRequestHeaders(req)
	return req.WithContext(WithHTTPUpstreamProfile(req.Context(), HTTPUpstreamProfileOpenAI)), nil
}

func (s *OpenAIGatewayService) forwardSIWC(ctx context.Context, c *gin.Context, account *Account, body []byte, start time.Time) (*OpenAIForwardResult, error) {
	if suffix := openAIResponsesRequestPathSuffix(c); suffix != "" {
		if suffix == "/compact" {
			return s.forwardSIWCCompact(ctx, c, account, body, start)
		}
		return nil, infraerrors.BadRequest("OPENAI_SIWC_UNSUPPORTED_ENDPOINT", "SIWC supports /v1/responses and /v1/responses/compact only")
	}
	markSIWCCompactionTrigger(c, body)
	reqModel := gjson.GetBytes(body, "model").String()
	mapped := normalizeOpenAIModelForUpstream(account, resolveOpenAIForwardModel(account, reqModel, ""))
	upstream, err := sjson.SetBytes(body, "model", mapped)
	if err != nil {
		return nil, err
	}
	if cacheKey := gjson.GetBytes(upstream, "prompt_cache_key").String(); cacheKey != "" {
		upstream, err = sjson.SetBytes(upstream, "prompt_cache_key", isolateOpenAIUpstreamSessionID(getAPIKeyIDFromContext(c), account, cacheKey))
		if err != nil {
			return nil, err
		}
	}
	// Validate before acquiring tokens. Preserve the downstream stream preference;
	// the shared parser converts the upstream SSE terminal response to JSON.
	if _, err = normalizeSIWCBody(upstream); err != nil {
		return nil, err
	}
	SetActualOpenAIUpstreamEndpoint(c, openAIResponsesUpstreamEndpoint)
	return s.forwardOpenAIPassthrough(ctx, c, account, body, upstream, reqModel, false, extractOpenAIReasoningEffortFromBody(body, reqModel), gjson.GetBytes(body, "stream").Bool(), start)
}

// OpenAISIWCRequestRejection returns the local, pre-send 4xx rejection raised
// while validating a request for the SIWC route (unsupported tool, input item
// or endpoint), or nil. Such rejections describe the client request, not the
// account or upstream, so callers should surface them verbatim and must not
// count them against account scheduling health.
func OpenAISIWCRequestRejection(err error) *infraerrors.ApplicationError {
	var appErr *infraerrors.ApplicationError
	if !errors.As(err, &appErr) || appErr == nil {
		return nil
	}
	if appErr.Code < 400 || appErr.Code >= 500 || !strings.HasPrefix(appErr.Reason, "OPENAI_SIWC_") {
		return nil
	}
	return appErr
}

// Preserve an unsuccessful, empty hosted-image history event as an assistant
// transcript entry. This does not provide hosted image generation, create an
// image, discard history, or promote historical content to system/developer.
func convertSIWCFailedImageHistory(item map[string]any) (map[string]any, error) {
	unsupported := func() (map[string]any, error) {
		return nil, infraerrors.BadRequest("OPENAI_SIWC_UNSUPPORTED_INPUT", "This subscription route cannot replay this image-generation item losslessly. Only failed events with an empty result and known metadata can be represented as historical text. Use a compatible route for image output; the request was not sent or truncated.")
	}
	if item["type"] != "image_generation_call" || item["status"] != "failed" {
		return unsupported()
	}
	id, ok := item["id"].(string)
	if !ok || strings.TrimSpace(id) == "" {
		return unsupported()
	}
	result, exists := item["result"]
	if !exists {
		return unsupported()
	}
	if result != nil {
		text, ok := result.(string)
		if !ok || text != "" {
			return unsupported()
		}
	}
	for key := range item {
		switch key {
		case "type", "id", "status", "result":
		case "internal_chat_message_metadata_passthrough":
			metadata, ok := item[key].(map[string]any)
			if !ok || len(metadata) != 1 {
				return unsupported()
			}
			turn, ok := metadata["turn_id"].(string)
			if !ok || !siwcValidTurnID(turn) {
				return unsupported()
			}
		default:
			return unsupported()
		}
	}
	metadata, err := marshalOpenAIUpstreamJSON(item)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"type": "message", "role": "assistant",
		"content": []any{map[string]any{
			"type": "output_text",
			"text": "Historical image-generation event; status=failed; no image was produced. Original event metadata: " + string(metadata),
		}},
	}, nil
}

func siwcValidTurnID(id string) bool {
	_, err := uuid.Parse(id)
	return err == nil && len(id) == 36
}
