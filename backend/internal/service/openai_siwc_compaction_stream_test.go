package service

import (
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestSIWCCompactionStreamFilterKeepsExactlyOneCompaction(t *testing.T) {
	in := strings.Join([]string{
		"event: response.created\n" + `data: {"type":"response.created","response":{"id":"r1","output":[]}}` + "\n\n",
		"event: response.output_item.added\n" + `data: {"type":"response.output_item.added","output_index":0,"item":{"type":"compaction","id":"cmp_1"}}` + "\n\n",
		"event: response.output_item.done\n" + `data: {"type":"response.output_item.done","output_index":0,"item":{"type":"compaction","id":"cmp_1","encrypted_content":"AAA"}}` + "\n\n",
		"event: response.output_item.added\n" + `data: {"type":"response.output_item.added","output_index":1,"item":{"type":"message","id":"msg_1"}}` + "\n\n",
		"event: response.output_text.delta\n" + `data: {"type":"response.output_text.delta","item_id":"msg_1","delta":"OK"}` + "\n\n",
		"event: response.output_item.done\n" + `data: {"type":"response.output_item.done","output_index":1,"item":{"type":"message","id":"msg_1"}}` + "\n\n",
		"event: response.output_item.done\n" + `data: {"type":"response.output_item.done","output_index":2,"item":{"type":"compaction","id":"cmp_1","encrypted_content":"AAA"}}` + "\n\n",
		"event: response.completed\n" + `data: {"type":"response.completed","response":{"id":"r1","output":[{"type":"message"},{"type":"compaction"}],"usage":{"input_tokens":5}}}` + "\n\n",
	}, "")
	out, err := io.ReadAll(newSIWCCompactionStreamFilter(io.NopCloser(strings.NewReader(in))))
	require.NoError(t, err)
	text := string(out)
	require.Equal(t, 1, strings.Count(text, `"type":"response.output_item.done"`))
	require.Equal(t, 1, strings.Count(text, `"type":"response.output_item.added"`))
	require.NotContains(t, text, "msg_1")
	require.NotContains(t, text, "output_text.delta")
	var completed string
	for _, block := range strings.Split(text, "\n\n") {
		if strings.Contains(block, `"response.completed"`) {
			completed = block[strings.Index(block, "data: ")+6:]
		}
	}
	require.Equal(t, int64(1), gjson.Get(completed, "response.output.#").Int())
	require.Equal(t, "cmp_1", gjson.Get(completed, "response.output.0.id").String())
	require.Equal(t, int64(5), gjson.Get(completed, "response.usage.input_tokens").Int())
}
