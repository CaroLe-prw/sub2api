package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const clientAgentFixture = `{"model":"gpt-5.6-luna","reasoning":{"effort":"max"},"input":[{"role":"user","content":"Preserve exact task"}],"tools":[{"type":"namespace","name":"collaboration","description":"Client agents","tools":[{"type":"function","name":"spawn_agent","parameters":{"type":"object","properties":{"message":{"type":"string"}},"required":["message"],"additionalProperties":false}}]},{"type":"namespace","name":"shell","description":"Shell tools","tools":[{"type":"function","name":"run","parameters":{"type":"object"}}]}]}`

func clientAgentTestContext() *gin.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	return c
}

func TestSIWCClientAgentsMapOnlyCollaboration(t *testing.T) {
	c := clientAgentTestContext()
	original := []byte(clientAgentFixture)
	body, err := prepareSIWCClientAgentTools(c, original)
	require.NoError(t, err)
	require.Equal(t, "max", gjson.GetBytes(body, "reasoning.effort").String())
	require.Equal(t, "Preserve exact task", gjson.GetBytes(body, "input.0.content").String())
	require.Equal(t, "shell", gjson.GetBytes(body, "tools.1.name").String())
	require.Equal(t, "namespace", gjson.GetBytes(body, "tools.1.type").String())
	require.Equal(t, "function", gjson.GetBytes(body, "tools.0.type").String())
	require.Equal(t, false, gjson.GetBytes(body, "tools.0.strict").Bool())
	require.True(t, gjson.GetBytes(body, "tools.0.strict").Exists())
	require.Equal(t, gjson.GetBytes(original, "tools.0.tools.0.parameters").Value(), gjson.GetBytes(body, "tools.0.parameters").Value())
	names := openAIResponsesNamespaceNames(c)
	require.Len(t, names, 1)
	flat := gjson.GetBytes(body, "tools.0.name").String()
	require.Equal(t, "collaboration", names[flat].Namespace)
	require.Equal(t, "spawn_agent", names[flat].Name)
	for _, input := range []string{
		`{"type":"response.output_item.added","item":{"type":"function_call","name":"` + flat + `","namespace":"functions","call_id":"call_1","arguments":""}}`,
		`{"object":"response","output":[{"type":"function_call","name":"` + flat + `","namespace":"functions","call_id":"call_1","arguments":"{\"message\":\"task\"}"}]}`,
		`{"type":"response.completed","response":{"output":[{"type":"function_call","name":"` + flat + `","call_id":"call_1","arguments":"{}"}]}}`,
	} {
		restored, err := restoreOpenAIResponsesNamespacePayload(c, []byte(input))
		require.NoError(t, err)
		require.Contains(t, string(restored), `"namespace":"collaboration"`)
		require.Contains(t, string(restored), `"name":"spawn_agent"`)
		require.Contains(t, string(restored), `"call_id":"call_1"`)
	}
}

func TestSIWCClientAgentsReplayAndToolChoice(t *testing.T) {
	var body map[string]any
	require.NoError(t, json.Unmarshal([]byte(clientAgentFixture), &body))
	body["input"] = []any{map[string]any{"type": "function_call", "namespace": "collaboration", "name": "spawn_agent", "call_id": "c", "arguments": `{"message":"task"}`}, map[string]any{"type": "function_call_output", "call_id": "c", "output": "child-result"}}
	body["tool_choice"] = map[string]any{"type": "function", "namespace": "collaboration", "name": "spawn_agent"}
	raw, _ := json.Marshal(body)
	mapped, err := prepareSIWCClientAgentTools(clientAgentTestContext(), raw)
	require.NoError(t, err)
	flat := gjson.GetBytes(mapped, "tools.0.name").String()
	require.Equal(t, flat, gjson.GetBytes(mapped, "input.0.name").String())
	require.False(t, gjson.GetBytes(mapped, "input.0.namespace").Exists())
	require.Equal(t, flat, gjson.GetBytes(mapped, "tool_choice.name").String())
	require.Equal(t, "child-result", gjson.GetBytes(mapped, "input.1.output").String())
	require.Equal(t, `{"message":"task"}`, gjson.GetBytes(mapped, "input.0.arguments").String())
}

func TestSIWCClientAgentsPreserveUnrelatedRequests(t *testing.T) {
	for _, input := range []string{` {"input":"collaboration is text","model":"m"} `, `{`, `{"tools":[{"type":"function","name":"other"}],"input":[]}`} {
		result, err := prepareSIWCClientAgentTools(clientAgentTestContext(), []byte(input))
		require.NoError(t, err)
		require.Equal(t, input, string(result))
	}
}

func TestSIWCClientAgentsRejectLossyDeclarations(t *testing.T) {
	for _, child := range []string{`{"type":"custom","name":"spawn_agent"}`, `{"type":"function","name":""}`, `null`} {
		_, err := prepareSIWCClientAgentTools(clientAgentTestContext(), []byte(`{"tools":[{"type":"namespace","name":"collaboration","tools":[`+child+`]}]}`))
		require.Error(t, err)
	}
	_, err := prepareSIWCClientAgentTools(clientAgentTestContext(), []byte(`{"tool_choice":{"type":"namespace","name":"collaboration"},"tools":[{"type":"namespace","name":"collaboration","tools":[{"type":"function","name":"spawn_agent"}]}]}`))
	require.Error(t, err)
}

func TestSIWCClientAgentsEveryConfiguredModelSameRequestPath(t *testing.T) {
	for _, model := range []string{"gpt-5.6-luna", "gpt-5.6-terra", "gpt-5.6-sol", "gpt-6-luna", "gpt-6-sol", "gpt-6-astra", "gpt-6.1-terra", "gpt-6.1-sol"} {
		t.Run(model, func(t *testing.T) {
			c := clientAgentTestContext()
			req, err := (&OpenAIGatewayService{}).buildSIWCRequest(context.Background(), c, []byte(strings.Replace(clientAgentFixture, "gpt-5.6-luna", model, 1)), "fixture-token")
			require.NoError(t, err)
			wire, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			require.Equal(t, model, gjson.GetBytes(wire, "model").String())
			require.Equal(t, "max", gjson.GetBytes(wire, "reasoning.effort").String())
			require.Len(t, openAIResponsesNamespaceNames(c), 1)
			require.NotContains(t, string(wire), `"name":"collaboration"`)
		})
	}
}

func TestSIWCClientAgentsKeepIdentityAndRejectOpaqueHistory(t *testing.T) {
	body, err := normalizeSIWCBody([]byte(`{"input":[{"type":"agent_message","author":"/root","recipient":"/root/child","content":"Original task"}]}`))
	require.NoError(t, err)
	require.Equal(t, "Original task", gjson.GetBytes(body, "input.0.content.0.text").String())
	require.Contains(t, gjson.GetBytes(body, "input.0.content.1.text").String(), `"recipient":"/root/child"`)
	_, err = normalizeSIWCBody([]byte(`{"input":[{"type":"agent_message","content":[{"type":"encrypted_content","encrypted_content":"opaque-original"}]}]}`))
	require.Error(t, err)
}

func TestSIWCClientAgentsNonStreamingRestoresClientTool(t *testing.T) {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	body, err := prepareSIWCClientAgentTools(c, []byte(clientAgentFixture))
	require.NoError(t, err)
	flat := gjson.GetBytes(body, "tools.0.name").String()
	sse := `data: {"type":"response.completed","response":{"id":"r","status":"completed","output":[{"type":"function_call","name":"` + flat + `","namespace":"functions","call_id":"c","arguments":"{\"message\":\"task\"}"}],"usage":{"input_tokens":2,"output_tokens":3}}}` + "\n\n"
	resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(bytes.NewBufferString(sse))}
	_, err = (&OpenAIGatewayService{}).handleNonStreamingResponsePassthrough(context.Background(), resp, c, &Account{ID: 99999, Platform: PlatformOpenAI, Type: AccountTypeOAuth}, "gpt-5.6-luna", "")
	require.NoError(t, err)
	require.Equal(t, "spawn_agent", gjson.GetBytes(recorder.Body.Bytes(), "output.0.name").String())
	require.Equal(t, "collaboration", gjson.GetBytes(recorder.Body.Bytes(), "output.0.namespace").String())
	require.Equal(t, "[]", gjson.GetBytes(recorder.Body.Bytes(), "output.0.encrypted_function_args").Raw)
}

func TestSIWCClientAgentsV2EncryptionNegotiation(t *testing.T) {
	for _, name := range []string{"spawn_agent", "send_message", "followup_task"} {
		t.Run(name, func(t *testing.T) {
			original, err := sjson.Set(clientAgentFixture, "tools.0.tools.0.name", name)
			require.NoError(t, err)
			original, err = sjson.Set(original, "tools.0.tools.0.parameters.properties.message.encrypted", true)
			require.NoError(t, err)
			original, err = sjson.SetRaw(original, "tools.0.tools.0.parameters.properties.other", `{"type":"string","encrypted":true}`)
			require.NoError(t, err)
			c := clientAgentTestContext()
			body, err := prepareSIWCClientAgentTools(c, []byte(original))
			require.NoError(t, err)
			require.False(t, gjson.GetBytes(body, "tools.0.parameters.properties.message.encrypted").Exists())
			require.True(t, gjson.GetBytes(body, "tools.0.parameters.properties.other.encrypted").Bool())
			expected, err := sjson.Delete(gjson.Get(original, "tools.0.tools.0.parameters").Raw, "properties.message.encrypted")
			require.NoError(t, err)
			require.JSONEq(t, expected, gjson.GetBytes(body, "tools.0.parameters").Raw)
			require.Equal(t, "max", gjson.GetBytes(body, "reasoning.effort").String())
			require.JSONEq(t, gjson.Get(original, "input").Raw, gjson.GetBytes(body, "input").Raw)
			flat := gjson.GetBytes(body, "tools.0.name").String()
			for _, envelope := range []struct{ prefix, suffix, path string }{
				{`{"type":"response.output_item.added","item":`, `}`, "item"},
				{`{"type":"response.output_item.done","item":`, `}`, "item"},
				{`{"output":[`, `]}`, "output.0"},
				{`{"type":"response.completed","response":{"output":[`, `]}}`, "response.output.0"},
			} {
				call := map[string]any{"type": "function_call", "namespace": "functions", "name": flat, "call_id": "call_exact", "arguments": `{"message":"Exact task, 中文 / <>&", "fork_turns":"none"}`}
				raw, _ := json.Marshal(call)
				restored, err := restoreOpenAIResponsesNamespacePayload(c, []byte(envelope.prefix+string(raw)+envelope.suffix))
				require.NoError(t, err)
				item := gjson.GetBytes(restored, envelope.path)
				require.Equal(t, "[]", item.Get("encrypted_function_args").Raw)
				require.Equal(t, call["arguments"], item.Get("arguments").String())
				require.Equal(t, "call_exact", item.Get("call_id").String())
				require.Equal(t, name, item.Get("name").String())
				require.Equal(t, "collaboration", item.Get("namespace").String())
			}
		})
	}
}

func TestSIWCClientAgentsNeverRelabelEncryptedResponse(t *testing.T) {
	c := clientAgentTestContext()
	body, err := prepareSIWCClientAgentTools(c, []byte(clientAgentFixture))
	require.NoError(t, err)
	flat := gjson.GetBytes(body, "tools.0.name").String()
	for _, marker := range []string{`["message"]`, `"message"`, `{}`} {
		payload := []byte(`{"output":[{"type":"function_call","name":"` + flat + `","encrypted_function_args":` + marker + `,"arguments":"{\"message\":\"opaque\"}"}]}`)
		_, err := restoreOpenAIResponsesNamespacePayload(c, payload)
		require.ErrorContains(t, err, "upstream encrypted")
		require.Contains(t, string(payload), `"encrypted_function_args":`+marker)
	}
}

func TestSIWCClientAgentsPlaintextMarkerDoesNotLeakAcrossRoutes(t *testing.T) {
	c := clientAgentTestContext()
	_, err := prepareSIWCClientAgentTools(c, []byte(clientAgentFixture))
	require.NoError(t, err)
	for _, payload := range []string{
		`{"type":"function_call","namespace":"shell","name":"spawn_agent","arguments":"{}"}`,
		`{"type":"function_call","namespace":"collaboration","name":"list_agents","arguments":"{}"}`,
		`{"input":[{"type":"function_call","namespace":"collaboration","name":"spawn_agent","arguments":"{}"}]}`,
	} {
		out, err := markSIWCPlaintextAgentCalls(c, []byte(payload))
		require.NoError(t, err)
		require.Equal(t, payload, string(out))
	}
	clearOpenAIResponsesNamespaceNames(c)
	payload := []byte(`{"type":"function_call","namespace":"collaboration","name":"spawn_agent","arguments":"{}"}`)
	out, err := markSIWCPlaintextAgentCalls(c, payload)
	require.NoError(t, err)
	require.Equal(t, payload, out)
	_, err = prepareSIWCClientAgentTools(c, []byte(clientAgentFixture))
	require.NoError(t, err)
	_, err = prepareSIWCClientAgentTools(c, []byte(`{"input":"ordinary"}`))
	require.NoError(t, err)
	out, err = markSIWCPlaintextAgentCalls(c, payload)
	require.NoError(t, err)
	require.Equal(t, payload, out)
}

func TestSIWCClientAgentsRejectMalformedAnnotation(t *testing.T) {
	original, err := sjson.Set(clientAgentFixture, "tools.0.tools.0.parameters.properties.message.encrypted", "true")
	require.NoError(t, err)
	_, err = prepareSIWCClientAgentTools(clientAgentTestContext(), []byte(original))
	require.ErrorContains(t, err, "encryption annotation")
}

func TestSIWCClientAgentsDesktopAdditionalTools(t *testing.T) {
	for _, model := range []string{"gpt-5.6-luna", "gpt-5.6-terra", "gpt-5.6-sol", "gpt-6-luna", "gpt-6-sol", "gpt-6-astra", "gpt-6.1-terra", "gpt-6.1-sol"} {
		t.Run(model, func(t *testing.T) {
			var request map[string]any
			require.NoError(t, json.Unmarshal([]byte(clientAgentFixture), &request))
			tools, ok := request["tools"].([]any)
			require.True(t, ok)
			collab, ok := tools[0].(map[string]any)
			require.True(t, ok)
			message := siwcTestMap(t, siwcTestMap(t, siwcTestMap(t, siwcTestMap(t, siwcTestSlice(t, collab["tools"])[0])["parameters"])["properties"])["message"])
			message["encrypted"] = true
			delete(request, "tools")
			request["model"] = model
			request["input"] = append([]any{map[string]any{"type": "additional_tools", "id": "at_exact", "role": "developer", "tools": tools}}, siwcTestSlice(t, request["input"])...)
			raw, err := json.Marshal(request)
			require.NoError(t, err)
			c := clientAgentTestContext()
			req, err := (&OpenAIGatewayService{}).buildSIWCRequest(context.Background(), c, raw, "fixture-token")
			require.NoError(t, err)
			wire, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			require.Equal(t, model, gjson.GetBytes(wire, "model").String())
			require.Equal(t, "max", gjson.GetBytes(wire, "reasoning.effort").String())
			require.Equal(t, "Preserve exact task", gjson.GetBytes(wire, "input.1.content").String())
			require.Equal(t, "at_exact", gjson.GetBytes(wire, "input.0.id").String())
			require.Equal(t, "developer", gjson.GetBytes(wire, "input.0.role").String())
			require.Equal(t, "shell", gjson.GetBytes(wire, "input.0.tools.0.name").String())
			require.Len(t, gjson.GetBytes(wire, "input.0.tools").Array(), 1)
			require.Equal(t, "collaboration__spawn_agent", gjson.GetBytes(wire, "tools.0.tools.0.name").String())
			require.False(t, gjson.GetBytes(wire, "tools.0.tools.0.parameters.properties.message.encrypted").Exists())
			out, err := restoreOpenAIResponsesNamespacePayload(c, []byte(`{"type":"response.output_item.done","item":{"type":"function_call","name":"collaboration__spawn_agent","arguments":"{\"message\":\"exact task\"}"}}`))
			require.NoError(t, err)
			require.Equal(t, "[]", gjson.GetBytes(out, "item.encrypted_function_args").Raw)
		})
	}
}

func TestSIWCClientAgentsDesktopDuplicateAndConflictingDeclarations(t *testing.T) {
	var request map[string]any
	require.NoError(t, json.Unmarshal([]byte(clientAgentFixture), &request))
	collab := siwcTestSlice(t, request["tools"])[0]
	request["input"] = []any{map[string]any{"type": "additional_tools", "tools": []any{collab}}}
	raw, _ := json.Marshal(request)
	body, err := prepareSIWCClientAgentTools(clientAgentTestContext(), raw)
	require.NoError(t, err)
	require.Len(t, gjson.GetBytes(body, "tools").Array(), 2)
	require.Equal(t, "[]", gjson.GetBytes(body, "input.0.tools").Raw)
	conflicting, err := sjson.SetBytes(raw, "input.0.tools.0.description", "different")
	require.NoError(t, err)
	_, err = prepareSIWCClientAgentTools(clientAgentTestContext(), conflicting)
	require.NoError(t, err) // Documentation-only differences preserve both descriptions.
	conflicting, err = sjson.SetBytes(raw, "input.0.tools.0.tools.0.strict", true)
	require.NoError(t, err)
	_, err = prepareSIWCClientAgentTools(clientAgentTestContext(), conflicting)
	require.ErrorContains(t, err, "conflict")
}

func siwcTestMap(t *testing.T, v any) map[string]any {
	t.Helper()
	m, ok := v.(map[string]any)
	require.True(t, ok)
	return m
}

func siwcTestSlice(t *testing.T, v any) []any {
	t.Helper()
	a, ok := v.([]any)
	require.True(t, ok)
	return a
}
