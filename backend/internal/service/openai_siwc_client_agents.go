package service

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/gin-gonic/gin"
)

const siwcPlaintextAgentCallsContextKey = "siwc_plaintext_agent_calls"

// prepareSIWCClientAgentTools transports client-executed collaboration through
// ordinary function tools. The upstream reserves collaboration.* for its hosted
// protocol; it rejects other client schemas under those names. Existing response
// restoration maps the wire names back to the exact client namespace and name.
// This applies to every SIWC account and model, without an account-ID allowlist.
// It does not decrypt or discard encrypted task history, enable hosted agents,
// change reasoning effort, or spawn agents inside the gateway.
func prepareSIWCClientAgentTools(c *gin.Context, body []byte) ([]byte, error) {
	if c != nil {
		c.Set(siwcPlaintextAgentCallsContextKey, map[string]bool(nil))
	}
	if !bytes.Contains(body, []byte("collaboration")) {
		return body, nil
	}
	var request map[string]any
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	if decoder.Decode(&request) != nil || request == nil {
		return body, nil // The normal request validator owns malformed JSON.
	}
	if err := liftSIWCClientAgentToolDeclarations(request); err != nil {
		return nil, err
	}
	tools, _ := request["tools"].([]any)
	preserved := map[string]bool{}
	plaintextCalls := map[string]bool{}
	found := false
	for _, raw := range tools {
		tool, _ := raw.(map[string]any)
		if tool["type"] != "namespace" {
			continue
		}
		name, _ := tool["name"].(string)
		if name != "collaboration" {
			preserved[name] = true
			continue
		}
		children, _ := tool["tools"].([]any)
		if len(children) == 0 {
			children, _ = tool["children"].([]any)
		}
		if len(children) == 0 {
			return nil, infraerrors.BadRequest("OPENAI_SIWC_UNSUPPORTED_TOOL", "Client collaboration namespace has no tool declarations.")
		}
		for _, child := range children {
			entry, ok := child.(map[string]any)
			if !ok || entry["type"] != "function" {
				return nil, infraerrors.BadRequest("OPENAI_SIWC_UNSUPPORTED_TOOL", "Client collaboration requires function declarations; no tools were discarded.")
			}
			if name, _ := entry["name"].(string); strings.TrimSpace(name) == "" {
				return nil, infraerrors.BadRequest("OPENAI_SIWC_UNSUPPORTED_TOOL", "Client collaboration function name is missing.")
			}
			// Public Responses otherwise auto-normalizes optional fields into a
			// strict schema, making the model invent model/fork/reasoning overrides.
			// Preserve an explicit client setting; omitted strict means best effort.
			if _, explicit := entry["strict"]; !explicit {
				entry["strict"] = false
			}
			plaintext, err := prepareSIWCPlaintextAgentTool(entry)
			if err != nil {
				return nil, err
			}
			if name, ok := entry["name"].(string); ok && plaintext {
				plaintextCalls[name] = true
			}
		}
		found = true
	}
	if !found {
		return body, nil
	}
	// Namespace-only tool choice has no equivalent after flattening; retain its
	// constraint by rejecting rather than silently relaxing it to auto.
	if choice, ok := request["tool_choice"].(map[string]any); ok && choice["type"] == "namespace" && choice["name"] == "collaboration" {
		return nil, infraerrors.BadRequest("OPENAI_SIWC_UNSUPPORTED_TOOL", "Select an individual collaboration function or use tool_choice required/auto.")
	}
	names, changed, err := apicompat.FlattenResponsesNamespacesExcept(request, preserved)
	if err != nil {
		return nil, infraerrors.BadRequest("OPENAI_SIWC_UNSUPPORTED_TOOL", "Client collaboration tool name conflict: "+err.Error())
	}
	if !changed {
		return body, nil
	}
	if c != nil {
		merged := make(map[string]apicompat.ResponsesNamespaceName)
		for key, entry := range openAIResponsesNamespaceNames(c) {
			merged[key] = entry
		}
		for key, entry := range names {
			if previous, exists := merged[key]; exists && previous != entry {
				return nil, infraerrors.BadRequest("OPENAI_SIWC_UNSUPPORTED_TOOL", "Client collaboration response mapping conflict.")
			}
			merged[key] = entry
		}
		setOpenAIResponsesNamespaceNames(c, merged)
		c.Set(siwcPlaintextAgentCallsContextKey, plaintextCalls)
	}
	result, err := marshalOpenAIUpstreamJSON(request)
	if err != nil {
		return nil, fmt.Errorf("encode client collaboration request: %w", err)
	}
	return result, nil
}

// additional_tools carriers are ordered protocol updates, not simultaneous
// schemas. Replace each redeclared collaboration tool with its latest complete
// declaration. A partial update retains tools not mentioned. Still reject
// incompatible duplicates inside ONE carrier, or conflicts with top-level tools.
func liftSIWCClientAgentToolDeclarations(request map[string]any) error {
	input, _ := request["input"].([]any)
	var current map[string]any
	for _, raw := range input {
		item, _ := raw.(map[string]any)
		if item["type"] != "additional_tools" {
			continue
		}
		declared, _ := item["tools"].([]any)
		kept := make([]any, 0, len(declared))
		updates := []any{}
		for _, rawTool := range declared {
			tool, _ := rawTool.(map[string]any)
			if tool["type"] == "namespace" && tool["name"] == "collaboration" {
				// Normalize only the supported namespace child spelling before duplicate
				// validation. Never inspect messages or tool-result JSON as declarations.
				copyTool := map[string]any{}
				for k, v := range tool {
					copyTool[k] = v
				}
				children, _ := copyTool["tools"].([]any)
				if len(children) == 0 {
					if alias, ok := copyTool["children"].([]any); ok {
						copyTool["tools"] = alias
						delete(copyTool, "children")
					}
				}
				children, _ = copyTool["tools"].([]any)
				if len(children) == 0 {
					return infraerrors.BadRequest("OPENAI_SIWC_UNSUPPORTED_TOOL", "Client collaboration namespace has no tool declarations.")
				}
				validated, err := mergeSIWCCompatibleTools(nil, children)
				if err != nil {
					return infraerrors.BadRequest("OPENAI_SIWC_UNSUPPORTED_TOOL", "Client collaboration declarations conflict: "+err.Error())
				}
				copyTool["tools"] = validated
				updates = append(updates, copyTool)
			} else {
				kept = append(kept, rawTool)
			}
		}
		if len(updates) == 0 {
			continue
		}
		normalized, err := mergeSIWCCompatibleTools(nil, updates)
		if err != nil {
			return infraerrors.BadRequest("OPENAI_SIWC_UNSUPPORTED_TOOL", "Client collaboration declarations conflict: "+err.Error())
		}
		for _, rawUpdate := range normalized {
			update, _ := rawUpdate.(map[string]any)
			next := map[string]any{}
			for k, v := range update {
				next[k] = v
			}
			previous, _ := current["tools"].([]any)
			children := append([]any{}, previous...)
			positions := map[string]int{}
			for i, child := range children {
				if key := openAIResponsesLiteToolIdentity(child); key != "" {
					positions[key] = i
				}
			}
			latest, _ := update["tools"].([]any)
			for _, child := range latest {
				key := openAIResponsesLiteToolIdentity(child)
				if i, ok := positions[key]; ok && key != "" {
					children[i] = child // Replace, never union schema properties or encryption.
				} else {
					if key != "" {
						positions[key] = len(children)
					}
					children = append(children, child)
				}
			}
			next["tools"] = children
			current = next
		}
		item["tools"] = kept
	}
	if current == nil {
		return nil
	}
	top, _ := request["tools"].([]any)
	top = alignSIWCClientAgentDocumentation(top, current)
	merged, err := mergeSIWCCompatibleTools(top, []any{current})
	if err != nil {
		return infraerrors.BadRequest("OPENAI_SIWC_UNSUPPORTED_TOOL", "Client collaboration declarations conflict: "+err.Error())
	}
	request["tools"] = merged
	return nil
}

// Parameter descriptions can change without changing a tool's contract. Align
// only those documentation fields before the existing strict merge. Never ignore
// strict/encrypted/type/required/default/enum or literal objects inside defaults.
func alignSIWCClientAgentDocumentation(top []any, current map[string]any) []any {
	latest := map[string]map[string]any{}
	children, _ := current["tools"].([]any)
	for _, raw := range children {
		if t, ok := raw.(map[string]any); ok {
			latest[openAIResponsesLiteToolIdentity(raw)] = t
		}
	}
	out := append([]any{}, top...)
	for i, raw := range top {
		ns, _ := raw.(map[string]any)
		if ns["type"] != "namespace" || ns["name"] != "collaboration" {
			continue
		}
		nsCopy := map[string]any{}
		for k, v := range ns {
			nsCopy[k] = v
		}
		cs, _ := ns["tools"].([]any)
		copies := append([]any{}, cs...)
		for j, child := range cs {
			old, ok := child.(map[string]any)
			next := latest[openAIResponsesLiteToolIdentity(child)]
			if !ok || next == nil {
				continue
			}
			behavioral := func(tool map[string]any) []byte {
				c := map[string]any{}
				for k, v := range tool {
					if k == "description" {
						continue
					}
					if k == "parameters" {
						c[k] = siwcSchemaWithoutDescriptions(v)
					} else {
						c[k] = v
					}
				}
				b, _ := json.Marshal(c)
				return b
			}
			if bytes.Equal(behavioral(old), behavioral(next)) {
				copyTool := map[string]any{}
				for k, v := range old {
					copyTool[k] = v
				}
				if p, exists := next["parameters"]; exists {
					copyTool["parameters"] = p
				}
				copies[j] = copyTool
			}
		}
		nsCopy["tools"] = copies
		out[i] = nsCopy
	}
	return out
}
func siwcSchemaWithoutDescriptions(value any) any {
	s, ok := value.(map[string]any)
	if !ok {
		return value
	}
	out := map[string]any{}
	for k, v := range s {
		if k == "description" {
			continue
		}
		switch k {
		case "properties", "patternProperties", "$defs", "definitions", "dependentSchemas":
			if children, ok := v.(map[string]any); ok {
				copyChildren := map[string]any{}
				for name, child := range children {
					copyChildren[name] = siwcSchemaWithoutDescriptions(child)
				}
				out[k] = copyChildren
				continue
			}
		case "items", "additionalItems", "additionalProperties", "unevaluatedItems", "unevaluatedProperties", "contains", "propertyNames", "not", "if", "then", "else":
			if children, ok := v.([]any); ok {
				list := make([]any, len(children))
				for i, child := range children {
					list[i] = siwcSchemaWithoutDescriptions(child)
				}
				out[k] = list
				continue
			}
			out[k] = siwcSchemaWithoutDescriptions(v)
			continue
		case "anyOf", "oneOf", "allOf", "prefixItems":
			if children, ok := v.([]any); ok {
				list := make([]any, len(children))
				for i, child := range children {
					list[i] = siwcSchemaWithoutDescriptions(child)
				}
				out[k] = list
				continue
			}
		}
		out[k] = v
	}
	return out
}

// Codex V2 distinguishes direct plaintext messages by an explicit empty
// encrypted_function_args array on the returned function_call. Omitting that
// field still means encrypted, even when the message happens to be plaintext.
// Negotiate both halves together: only these three client message parameters
// use plaintext upstream, and only their responses get the explicit marker.
// Existing encrypted history is never relabeled, decrypted, or discarded.
func prepareSIWCPlaintextAgentTool(tool map[string]any) (bool, error) {
	switch tool["name"] {
	case "spawn_agent", "send_message", "followup_task":
	default:
		return false, nil
	}
	parameters, _ := tool["parameters"].(map[string]any)
	properties, _ := parameters["properties"].(map[string]any)
	message, _ := properties["message"].(map[string]any)
	if message["type"] != "string" {
		return false, nil
	}
	if encrypted, exists := message["encrypted"]; exists {
		if _, ok := encrypted.(bool); !ok {
			return false, infraerrors.BadRequest("OPENAI_SIWC_UNSUPPORTED_TOOL", "Invalid collaboration message encryption annotation.")
		}
		delete(message, "encrypted")
	}
	return true, nil
}

func markSIWCPlaintextAgentCalls(c *gin.Context, payload []byte) ([]byte, error) {
	if c == nil {
		return payload, nil
	}
	raw, _ := c.Get(siwcPlaintextAgentCallsContextKey)
	calls, _ := raw.(map[string]bool)
	if len(calls) == 0 {
		return payload, nil
	}
	var value map[string]any
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return payload, err
	}
	changed := false
	var visit func(map[string]any) error
	visit = func(item map[string]any) error {
		name, _ := item["name"].(string)
		if item["type"] == "function_call" && item["namespace"] == "collaboration" && calls[name] {
			if encrypted := item["encrypted_function_args"]; encrypted != nil {
				args, ok := encrypted.([]any)
				if !ok || len(args) != 0 {
					return fmt.Errorf("upstream encrypted a negotiated plaintext collaboration call")
				}
			} else {
				item["encrypted_function_args"] = []any{}
				changed = true
			}
		}
		// Only protocol envelopes; do not touch echoed input/tool schemas or
		// JSON-looking user text and function arguments.
		for _, key := range []string{"item", "response"} {
			if child, ok := item[key].(map[string]any); ok {
				if err := visit(child); err != nil {
					return err
				}
			}
		}
		if output, ok := item["output"].([]any); ok {
			for _, raw := range output {
				if child, ok := raw.(map[string]any); ok {
					if err := visit(child); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	if err := visit(value); err != nil {
		return payload, err
	}
	if !changed {
		return payload, nil
	}
	return marshalOpenAIUpstreamJSON(value)
}
