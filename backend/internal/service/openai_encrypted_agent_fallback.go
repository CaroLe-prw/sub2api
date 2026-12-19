package service

import (
	"encoding/json"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

const openAIAgentMessagePayloadMarker = "Payload:"

func (s *OpenAIGatewayService) OpenAIEncryptedAgentFallbackEnabled() bool {
	return s != nil && (s.cfg == nil || !s.cfg.Gateway.DisableOpenAIEncryptedAgentFallback)
}

func (s *OpenAIGatewayService) DegradeOpenAIEncryptedAgentPayload(c *gin.Context, payload []byte, accountID int64) ([]byte, int, error) {
	digests := collectOpenAIEncryptedAgentFallbackDigestsRaw(payload)
	if len(digests) == 0 {
		return payload, 0, nil
	}
	stripped, count, err := stripOpenAIInvalidEncryptedContentRaw(payload, openAIDigestSet(digests))
	if err != nil {
		return payload, 0, err
	}
	groupID := getOpenAIGroupIDFromContext(c)
	sessionHash := s.openAIWSLineageSessionHashFromContext(c, payload)
	s.markOpenAIWSInvalidEncryptedContentLineage(groupID, sessionHash, digests)
	if scope, _ := resolveOpenAIWSExecutionScope(c, payload, getAPIKeyIDFromContext(c)); scope != "" && scope != sessionHash {
		s.markOpenAIWSInvalidEncryptedContentLineage(groupID, scope, digests)
	}
	logOpenAIWSModeInfo("encrypted_agent_fallback_degrade account_id=%d digests=%d stripped_items=%d", accountID, len(digests), count)
	return stripped, count, nil
}

func (s *OpenAIGatewayService) collectOpenAIInvalidEncryptedDigestsRaw(payload []byte) []string {
	if s.OpenAIEncryptedAgentFallbackEnabled() && HasEncryptedAgentMessage(payload) {
		return collectOpenAIEncryptedAgentFallbackDigestsRaw(payload)
	}
	return collectOpenAIEncryptedContentDigestsRaw(payload)
}

func (s *OpenAIGatewayService) stripOpenAIEncryptedAgentMessagesForRetry(reqBody map[string]any, digests []string) bool {
	if !s.OpenAIEncryptedAgentFallbackEnabled() || len(digests) == 0 {
		return false
	}
	return stripOpenAIInvalidEncryptedContentItems(reqBody, openAIDigestSet(digests)) > 0
}

func openAIDigestSet(digests []string) map[string]struct{} {
	set := make(map[string]struct{}, len(digests))
	for _, digest := range digests {
		set[digest] = struct{}{}
	}
	return set
}

func collectOpenAIEncryptedAgentFallbackDigestsRaw(payload []byte) []string {
	digests := collectOpenAIEncryptedContentDigestsRaw(payload)
	if len(payload) == 0 {
		return digests
	}
	input := gjson.Get(openAIWSPayloadStringView(payload), "input")
	appendItem := func(item gjson.Result) {
		if strings.TrimSpace(item.Get("type").String()) != "agent_message" {
			return
		}
		parts, _, ok := openAIAgentMessageParts(item.Get("content").Value())
		if !ok {
			return
		}
		for _, raw := range parts {
			if encrypted, isEncrypted := openAIAgentMessageEncryptedPart(raw); isEncrypted && encrypted != "" {
				digests = append(digests, openAIEncryptedContentDigest(encrypted))
			}
		}
	}
	if input.IsArray() {
		input.ForEach(func(_, item gjson.Result) bool {
			appendItem(item)
			return true
		})
	} else if input.IsObject() {
		appendItem(input)
	}
	return digests
}

func openAIAgentMessageParts(value any) ([]any, bool, bool) {
	if raw, isString := value.(string); isString {
		var decoded any
		if json.Unmarshal([]byte(raw), &decoded) != nil {
			return nil, true, false
		}
		parts, ok := decoded.([]any)
		return parts, true, ok
	}
	parts, ok := value.([]any)
	return parts, false, ok
}

func openAIAgentMessageEncryptedPart(raw any) (string, bool) {
	part, ok := raw.(map[string]any)
	if !ok || strings.TrimSpace(stringFromAny(part["type"])) != "encrypted_content" {
		return "", false
	}
	return strings.TrimSpace(stringFromAny(part["encrypted_content"])), true
}

func openAIAgentMessageHasInvalidDigest(value any, invalid map[string]struct{}) bool {
	if len(invalid) == 0 {
		return false
	}
	parts, _, ok := openAIAgentMessageParts(value)
	if !ok {
		return false
	}
	for _, raw := range parts {
		encrypted, isEncrypted := openAIAgentMessageEncryptedPart(raw)
		if !isEncrypted || encrypted == "" {
			continue
		}
		if _, matched := invalid[openAIEncryptedContentDigest(encrypted)]; matched {
			return true
		}
	}
	return false
}

func stripOpenAIAgentMessageEncryptedItem(item map[string]any, invalid map[string]struct{}) (any, bool, bool) {
	value, exists := item["content"]
	if !exists || len(invalid) == 0 {
		return item, false, true
	}
	parts, stringEncoded, ok := openAIAgentMessageParts(value)
	if !ok {
		return item, false, true
	}
	filtered := make([]any, 0, len(parts))
	changed := false
	meaningful := false
	for _, raw := range parts {
		encrypted, isEncrypted := openAIAgentMessageEncryptedPart(raw)
		if isEncrypted {
			if _, matched := invalid[openAIEncryptedContentDigest(encrypted)]; matched {
				changed = true
				continue
			}
			meaningful = true
			filtered = append(filtered, raw)
			continue
		}
		if openAIAgentMessagePartMeaningful(raw) {
			meaningful = true
		}
		filtered = append(filtered, raw)
	}
	if !changed {
		return item, false, true
	}
	if !meaningful {
		return nil, true, false
	}
	if stringEncoded {
		encoded, err := json.Marshal(filtered)
		if err != nil {
			return item, false, true
		}
		item["content"] = string(encoded)
		return item, true, true
	}
	item["content"] = filtered
	return item, true, true
}

func openAIAgentMessagePartMeaningful(raw any) bool {
	part, ok := raw.(map[string]any)
	if !ok {
		return raw != nil
	}
	text, isText := part["text"].(string)
	if !isText {
		return true
	}
	if idx := strings.LastIndex(text, openAIAgentMessagePayloadMarker); idx >= 0 {
		text = text[idx+len(openAIAgentMessagePayloadMarker):]
	}
	return strings.TrimSpace(text) != ""
}
