package service

import (
	"bufio"
	"bytes"
	"io"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// siwcCompactionTriggerContextKey marks a SIWC request whose input carried
// Codex's remote-compaction-v2 "compaction_trigger" item.
const siwcCompactionTriggerContextKey = "siwc_compaction_trigger"

func markSIWCCompactionTrigger(c *gin.Context, body []byte) {
	if c == nil {
		return
	}
	for _, item := range gjson.GetBytes(body, "input").Array() {
		if item.Get("type").String() == "compaction_trigger" {
			c.Set(siwcCompactionTriggerContextKey, true)
			return
		}
	}
}

func isSIWCCompactionTrigger(c *gin.Context) bool {
	return c != nil && c.GetBool(siwcCompactionTriggerContextKey)
}

// newSIWCCompactionStreamFilter rewrites a SIWC Responses SSE stream produced
// for a compaction trigger so that, like native remote compaction v2, it carries
// exactly one output item: the first "compaction" item. Server-side compaction
// through context_management may repeat the compaction item and also emits the
// incidental short reply; those items and all their sub-events are dropped,
// and terminal response objects are rewritten to list only the kept item.
func newSIWCCompactionStreamFilter(source io.ReadCloser) io.ReadCloser {
	pr, pw := io.Pipe()
	go func() {
		defer func() { _ = source.Close() }()
		reader := bufio.NewReaderSize(source, 64*1024)
		f := &siwcCompactionFilter{}
		var block [][]byte
		flush := func() error {
			if len(block) == 0 {
				return nil
			}
			out := f.filterBlock(block)
			block = block[:0]
			if out == nil {
				return nil
			}
			_, err := pw.Write(out)
			return err
		}
		for {
			line, err := reader.ReadBytes('\n')
			if len(line) > 0 {
				if len(bytes.TrimRight(line, "\r\n")) == 0 {
					block = append(block, line)
					if werr := flush(); werr != nil {
						_ = pw.CloseWithError(werr)
						return
					}
				} else {
					block = append(block, append([]byte(nil), line...))
				}
			}
			if err != nil {
				if werr := flush(); werr != nil {
					_ = pw.CloseWithError(werr)
					return
				}
				if err == io.EOF {
					_ = pw.Close()
				} else {
					_ = pw.CloseWithError(err)
				}
				return
			}
		}
	}()
	return pr
}

type siwcCompactionFilter struct {
	keptID   string
	keptItem []byte
	done     bool
}

func (f *siwcCompactionFilter) filterBlock(block [][]byte) []byte {
	dataIdx := -1
	for i, line := range block {
		if bytes.HasPrefix(line, []byte("data:")) {
			dataIdx = i
			break
		}
	}
	if dataIdx < 0 {
		return bytes.Join(block, nil)
	}
	raw := bytes.TrimSpace(block[dataIdx][len("data:"):])
	if !gjson.ValidBytes(raw) {
		return bytes.Join(block, nil)
	}
	data := raw
	eventType := gjson.GetBytes(data, "type").String()
	switch eventType {
	case "response.output_item.added", "response.output_item.done":
		item := gjson.GetBytes(data, "item")
		id := item.Get("id").String()
		if f.done || item.Get("type").String() != "compaction" || (f.keptID != "" && id != f.keptID) {
			return nil
		}
		if f.keptID == "" {
			f.keptID = id
		}
		if eventType == "response.output_item.done" {
			f.keptItem = []byte(item.Raw)
			f.done = true
		}
		data, _ = sjson.SetBytes(data, "output_index", 0)
	default:
		if itemID := gjson.GetBytes(data, "item_id"); itemID.Exists() && itemID.String() != f.keptID {
			return nil
		}
		if gjson.GetBytes(data, "response").Exists() && gjson.GetBytes(data, "response.output").IsArray() {
			output := []byte("[]")
			if f.keptItem != nil {
				output = append(append([]byte("["), f.keptItem...), ']')
			}
			data, _ = sjson.SetRawBytes(data, "response.output", output)
		}
	}
	out := make([]byte, 0, len(data)+64)
	for i, line := range block {
		if i == dataIdx {
			out = append(out, "data: "...)
			out = append(out, data...)
			out = append(out, '\n')
			continue
		}
		out = append(out, line...)
	}
	return out
}
