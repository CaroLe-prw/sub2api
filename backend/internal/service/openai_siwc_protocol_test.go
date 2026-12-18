package service

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestSIWCProtocolLongCallIDsAndNamespaces(t *testing.T) {
	id := strings.Repeat("call_X", 15)
	r := map[string]any{"tools": []any{map[string]any{"type": "namespace", "name": "collaboration", "tools": []any{map[string]any{"type": "function", "name": "list_agents"}}}}, "input": []any{
		map[string]any{"type": "function_call", "call_id": id, "name": "list_agents", "arguments": id},
		map[string]any{"type": "function_call_output", "call_id": id, "output": id},
		map[string]any{"type": "reasoning", "encrypted_content": id},
	}}
	require.NoError(t, normalizeSIWCHistory(r))
	items := siwcTestSlice(t, r["input"])
	call := siwcTestMap(t, items[0])
	output := siwcTestMap(t, items[1])
	require.Len(t, call["call_id"], 64)
	require.Equal(t, call["call_id"], output["call_id"])
	require.Equal(t, "collaboration", call["namespace"])
	require.Equal(t, id, call["arguments"])
	require.Equal(t, id, output["output"])
	require.Equal(t, id, siwcTestMap(t, items[2])["encrypted_content"])
	before, _ := json.Marshal(r)
	require.NoError(t, normalizeSIWCHistory(r))
	after, _ := json.Marshal(r)
	require.Equal(t, before, after)
}

func TestSIWCProtocolAmbiguousNamespaceNotGuessed(t *testing.T) {
	for _, other := range []any{map[string]any{"type": "function", "name": "js"}, map[string]any{"type": "namespace", "name": "two", "tools": []any{map[string]any{"type": "function", "name": "js"}}}} {
		r := map[string]any{"tools": []any{map[string]any{"type": "namespace", "name": "one", "tools": []any{map[string]any{"type": "function", "name": "js"}}}, other}, "input": []any{map[string]any{"type": "function_call", "name": "js", "call_id": "c"}}}
		require.NoError(t, normalizeSIWCHistory(r))
		require.NotContains(t, siwcTestSlice(t, r["input"])[0], "namespace")
	}
}

func TestSIWCProtocolCompatibleDeclarationSubset(t *testing.T) {
	tool := func(name, desc string) any {
		return map[string]any{"type": "function", "name": name, "description": desc, "parameters": map[string]any{"type": "object"}}
	}
	ns := func(tools ...any) any {
		return map[string]any{"type": "namespace", "name": "collaboration", "tools": tools}
	}
	merged, err := mergeSIWCCompatibleTools([]any{ns(tool("spawn_agent", "Full documentation"), tool("list_agents", "List agents"))}, []any{ns(tool("spawn_agent", "Extra documentation"))})
	require.NoError(t, err)
	raw, _ := json.Marshal(merged)
	require.Len(t, gjson.GetBytes(raw, "0.tools").Array(), 2)
	require.Contains(t, gjson.GetBytes(raw, "0.tools.0.description").String(), "Extra documentation")
	bad := siwcTestMap(t, tool("spawn_agent", "Full documentation"))
	bad["strict"] = true
	_, err = mergeSIWCCompatibleTools(merged, []any{ns(bad)})
	require.ErrorContains(t, err, "conflicting schema")
}

const protocolSearchFixture = `{"model":"gpt-5.6-luna","input":[{"role":"user","content":"Find a tool"}],"tools":[{"type":"tool_search","execution":"client","parameters":{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}}]}`

func TestSIWCProtocolClientSearchRestoresAllEnvelopes(t *testing.T) {
	c := clientAgentTestContext()
	body, err := prepareSIWCProtocol(c, []byte(protocolSearchFixture))
	require.NoError(t, err)
	_, err = normalizeSIWCBody(body)
	require.NoError(t, err)
	for _, envelope := range []string{`{"type":"response.output_item.added","item":ITEM}`, `{"type":"response.output_item.done","item":ITEM}`, `{"object":"response","output":[ITEM]}`, `{"type":"response.completed","response":{"output":[ITEM]}}`} {
		item := `{"id":"fc_search","type":"function_call","namespace":"functions","name":"codex_client_tool_search","call_id":"c1","arguments":"{\"query\":\"files\"}"}`
		payload := strings.ReplaceAll(envelope, "ITEM", item)
		out, err := restoreOpenAIResponsesNamespacePayload(c, []byte(payload))
		require.NoError(t, err)
		require.Contains(t, string(out), `"type":"tool_search_call"`)
		require.Contains(t, string(out), `"execution":"client"`)
		require.NotContains(t, string(out), `codex_client_tool_search`)
	}
	require.True(t, shouldDropSIWCSearchDelta(c, []byte(`{"type":"response.function_call_arguments.delta","item_id":"fc_search","delta":"query"}`)))
	require.False(t, shouldDropSIWCSearchDelta(c, []byte(`{"type":"response.function_call_arguments.delta","item_id":"other","delta":"query"}`)))
}

func TestSIWCProtocolClientSearchHistoryAndNewModels(t *testing.T) {
	for _, model := range []string{"gpt-5.6-luna", "gpt-6-astra", "future-model"} {
		raw := `{"model":"` + model + `","input":[{"type":"additional_tools","tools":[{"type":"tool_search","execution":"client"}]},{"type":"tool_search_call","execution":"client","call_id":"c","arguments":{"query":"files"}},{"type":"tool_search_output","execution":"client","call_id":"c","tools":[{"type":"namespace","name":"files","tools":[{"type":"function","name":"read","defer_loading":true}]}]}]}`
		out, err := prepareSIWCProtocol(clientAgentTestContext(), []byte(raw))
		require.NoError(t, err)
		require.Equal(t, model, gjson.GetBytes(out, "model").String())
		require.Equal(t, "function_call", gjson.GetBytes(out, "input.1.type").String())
		require.NotContains(t, gjson.GetBytes(out, "tools").Raw, "defer_loading")
		require.Contains(t, string(out), `"name":"read"`)
		out, err = normalizeSIWCBody(out)
		require.NoError(t, err)
		require.Equal(t, "functions", gjson.GetBytes(out, "input.1.namespace").String())
	}
}

func TestSIWCProtocolHostedSearchAndCollisionRemainErrors(t *testing.T) {
	_, err := normalizeSIWCBody([]byte(`{"tools":[{"type":"tool_search","execution":"server"}]}`))
	require.Error(t, err)
	_, err = prepareSIWCProtocol(nil, []byte(`{"tools":[{"type":"tool_search","execution":"client"},{"type":"function","name":"codex_client_tool_search"}]}`))
	require.ErrorContains(t, err, "conflict")
}
