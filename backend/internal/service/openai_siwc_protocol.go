package service

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

const siwcSearchName = "codex_client_tool_search"
const siwcSearchKey = "siwc_client_tool_search"

type siwcSearchState struct{ Items map[string]bool }

// Merge only declaration documentation and namespace subsets. Schemas, strict,
// encryption flags, and other behavioral fields must still agree exactly.
func mergeSIWCCompatibleTools(a, b []any) ([]any, error) {
	out := []any{}
	seen := map[string]int{}
	for _, raw := range append(append([]any{}, a...), b...) {
		key := openAIResponsesLiteToolIdentity(raw)
		if i, ok := seen[key]; ok && key != "" {
			x, xok := out[i].(map[string]any)
			y, yok := raw.(map[string]any)
			if !xok || !yok {
				return nil, fmt.Errorf("invalid tool declarations")
			}
			merged := map[string]any{}
			left, right := map[string]any{}, map[string]any{}
			for k, v := range x {
				merged[k] = v
				if k != "description" && !(k == "tools" && x["type"] == "namespace") {
					left[k] = v
				}
			}
			for k, v := range y {
				if k != "description" && !(k == "tools" && y["type"] == "namespace") {
					right[k] = v
				}
			}
			if !reflect.DeepEqual(left, right) {
				return nil, fmt.Errorf("conflicting schema for %s", openAIResponsesLiteToolIdentityForError(raw))
			}
			xd, _ := x["description"].(string)
			yd, _ := y["description"].(string)
			if xd == "" {
				if yd != "" {
					merged["description"] = yd
				}
			} else if yd != "" && !strings.Contains(xd, yd) {
				merged["description"] = xd + "\n\n" + yd
			}
			if x["type"] == "namespace" {
				xt, _ := x["tools"].([]any)
				yt, _ := y["tools"].([]any)
				tools, err := mergeSIWCCompatibleTools(xt, yt)
				if err != nil {
					return nil, err
				}
				merged["tools"] = tools
			}
			out[i] = merged
		} else {
			if key != "" {
				seen[key] = len(out)
			}
			out = append(out, raw)
		}
	}
	return out, nil
}

// Touch protocol identifiers only. Never rewrite arguments, tool results,
// message text, or opaque encrypted data that happen to contain the same ID.
func normalizeSIWCHistory(request map[string]any) error {
	input, _ := request["input"].([]any)
	used := map[string]bool{}
	ids := map[string]string{}
	isCall := func(item map[string]any) bool {
		switch item["type"] {
		case "function_call", "function_call_output", "custom_tool_call", "custom_tool_call_output", "tool_search_call", "tool_search_output":
			return true
		}
		return false
	}
	for _, raw := range input {
		item, _ := raw.(map[string]any)
		if isCall(item) {
			if id, ok := item["call_id"].(string); ok {
				used[id] = true
			}
		}
	}
	for _, raw := range input {
		item, _ := raw.(map[string]any)
		if !isCall(item) {
			continue
		}
		id, _ := item["call_id"].(string)
		if len(id) <= 64 {
			continue
		}
		short, ok := ids[id]
		if !ok {
			for salt := 0; ; salt++ {
				h := sha256.Sum256([]byte(fmt.Sprintf("%d:%s", salt, id)))
				short = "call_" + hex.EncodeToString(h[:])[:59]
				if !used[short] {
					break
				}
			}
			used[short] = true
			ids[id] = short
		}
		item["call_id"] = short
	}
	// Namespace inference is permitted only when the declarations identify one
	// unique target, including the presence of a same-named unnamespaced tool.
	candidates := map[string]map[string]bool{}
	add := func(name, namespace string) {
		if name == "" {
			return
		}
		if candidates[name] == nil {
			candidates[name] = map[string]bool{}
		}
		candidates[name][namespace] = true
	}
	var declarations func([]any)
	declarations = func(tools []any) {
		for _, raw := range tools {
			t, _ := raw.(map[string]any)
			name, _ := t["name"].(string)
			if t["type"] == "namespace" {
				children, _ := t["tools"].([]any)
				for _, r := range children {
					c, _ := r.(map[string]any)
					n, _ := c["name"].(string)
					add(n, name)
				}
			} else if t["type"] == "function" || t["type"] == "custom" {
				add(name, "")
			}
		}
	}
	top, _ := request["tools"].([]any)
	declarations(top)
	for _, raw := range input {
		item, _ := raw.(map[string]any)
		if item["type"] == "additional_tools" {
			t, _ := item["tools"].([]any)
			declarations(t)
		}
	}
	for _, raw := range input {
		item, _ := raw.(map[string]any)
		if item["type"] != "function_call" && item["type"] != "custom_tool_call" {
			continue
		}
		if ns, _ := item["namespace"].(string); ns != "" {
			continue
		}
		name, _ := item["name"].(string)
		if len(candidates[name]) == 1 {
			for ns := range candidates[name] {
				if ns != "" {
					item["namespace"] = ns
				}
			}
		}
	}
	return nil
}

func undeferSIWCTool(t map[string]any) {
	delete(t, "defer_loading")
	if children, ok := t["tools"].([]any); ok {
		for _, raw := range children {
			if c, ok := raw.(map[string]any); ok {
				undeferSIWCTool(c)
			}
		}
	}
}

func prepareSIWCProtocol(c *gin.Context, body []byte) ([]byte, error) {
	var r map[string]any
	if err := decodeOpenAIJSONUseNumber(body, &r); err != nil || r == nil {
		return body, nil
	}
	if c != nil {
		c.Set(siwcSearchKey, (*siwcSearchState)(nil))
	}
	tools, _ := r["tools"].([]any)
	input, _ := r["input"].([]any)
	active := false
	// Both Desktop tool carriers are supported; preserve unrelated declarations.
	for _, raw := range input {
		item, _ := raw.(map[string]any)
		if item["type"] != "additional_tools" {
			continue
		}
		decl, _ := item["tools"].([]any)
		kept := []any{}
		for _, t := range decl {
			m, _ := t.(map[string]any)
			if m["type"] == "tool_search" && m["execution"] == "client" {
				tools = append(tools, t)
			} else {
				kept = append(kept, t)
			}
		}
		item["tools"] = kept
	}
	for _, raw := range tools {
		t, _ := raw.(map[string]any)
		if t["type"] == "tool_search" && t["execution"] == "client" {
			active = true
		}
	}
	for _, raw := range input {
		item, _ := raw.(map[string]any)
		if (item["type"] == "tool_search_call" || item["type"] == "tool_search_output") && item["execution"] == "client" {
			active = true
		}
	}
	if active {
		for _, raw := range tools {
			t, _ := raw.(map[string]any)
			if t["name"] == siwcSearchName {
				return nil, infraerrors.BadRequest("OPENAI_SIWC_UNSUPPORTED_TOOL", "Client search adapter tool name conflicts with an existing declaration.")
			}
		}
		out := []any{}
		for _, raw := range tools {
			t, _ := raw.(map[string]any)
			if t["type"] == "tool_search" && t["execution"] == "client" {
				m := map[string]any{"type": "function", "name": siwcSearchName, "strict": false, "description": "Search tools on the client; the client returns tool declarations.", "parameters": map[string]any{"type": "object", "properties": map[string]any{"query": map[string]any{"type": "string"}}, "required": []any{"query"}}}
				for _, k := range []string{"description", "parameters", "strict"} {
					if v, ok := t[k]; ok {
						m[k] = v
					}
				}
				out = append(out, m)
			} else {
				out = append(out, raw)
			}
		}
		for i, raw := range input {
			item, _ := raw.(map[string]any)
			if item["execution"] != "client" {
				continue
			}
			switch item["type"] {
			case "tool_search_call":
				args := item["arguments"]
				if _, ok := args.(string); !ok {
					data, err := marshalOpenAIUpstreamJSON(args)
					if err != nil {
						return nil, err
					}
					args = string(data)
				}
				input[i] = map[string]any{"type": "function_call", "name": siwcSearchName, "call_id": item["call_id"], "arguments": args}
			case "tool_search_output":
				loaded, _ := item["tools"].([]any)
				var err error
				out, err = mergeSIWCCompatibleTools(out, loaded)
				if err != nil {
					return nil, infraerrors.BadRequest("OPENAI_SIWC_UNSUPPORTED_TOOL", err.Error())
				}
				data, _ := marshalOpenAIUpstreamJSON(map[string]any{"loaded_tools": loaded})
				input[i] = map[string]any{"type": "function_call_output", "call_id": item["call_id"], "output": string(data)}
			}
		}
		for _, raw := range out {
			if t, ok := raw.(map[string]any); ok {
				undeferSIWCTool(t)
			}
		}
		tools = out
		if choice, ok := r["tool_choice"].(map[string]any); ok && choice["type"] == "tool_search" {
			r["tool_choice"] = map[string]any{"type": "function", "name": siwcSearchName}
		}
		if c != nil {
			c.Set(siwcSearchKey, &siwcSearchState{Items: map[string]bool{}})
		}
	}
	if tools != nil {
		r["tools"] = tools
	}
	if err := normalizeSIWCHistory(r); err != nil {
		return nil, err
	}
	return marshalOpenAIUpstreamJSON(r)
}

func siwcSearchContext(c *gin.Context) *siwcSearchState {
	if c == nil {
		return nil
	}
	v, _ := c.Get(siwcSearchKey)
	s, _ := v.(*siwcSearchState)
	return s
}
func shouldDropSIWCSearchDelta(c *gin.Context, payload []byte) bool {
	s := siwcSearchContext(c)
	if s == nil {
		return false
	}
	typ := gjson.GetBytes(payload, "type").String()
	return (typ == "response.function_call_arguments.delta" || typ == "response.function_call_arguments.done") && s.Items[gjson.GetBytes(payload, "item_id").String()]
}
func restoreSIWCSearchPayload(c *gin.Context, payload []byte) ([]byte, error) {
	s := siwcSearchContext(c)
	if s == nil {
		return payload, nil
	}
	var r map[string]any
	if err := decodeOpenAIJSONUseNumber(payload, &r); err != nil {
		return payload, err
	}
	changed := false
	var visit func(map[string]any) error
	visit = func(item map[string]any) error {
		if item["type"] == "function_call" && item["name"] == siwcSearchName && (item["namespace"] == nil || item["namespace"] == "" || item["namespace"] == "functions") {
			args := map[string]any{}
			if a, ok := item["arguments"].(string); ok && a != "" {
				if err := json.Unmarshal([]byte(a), &args); err != nil {
					return fmt.Errorf("invalid client tool search arguments: %w", err)
				}
			}
			if id, ok := item["id"].(string); ok {
				s.Items[id] = true
			}
			delete(item, "name")
			delete(item, "namespace")
			item["type"] = "tool_search_call"
			item["execution"] = "client"
			item["arguments"] = args
			changed = true
		}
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
	if err := visit(r); err != nil {
		return payload, err
	}
	if !changed {
		return payload, nil
	}
	return marshalOpenAIUpstreamJSON(r)
}
