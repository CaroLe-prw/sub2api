package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"hash/crc32"
	"io"
	"net"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"
)

// repairSIWCKnownInputs only fixes the two verified input defects. On helper
// failure the original image survives; unsupported schemas remain untouched.
func repairSIWCKnownInputs(ctx context.Context, body []byte) ([]byte, error) {
	if !bytes.Contains(body, []byte("json_schema")) && !bytes.Contains(body, []byte("data:")) && !bytes.Contains(body, []byte("prompt_cache_breakpoint")) {
		return body, nil
	}
	var p map[string]any
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if dec.Decode(&p) != nil || p == nil {
		return body, nil
	}
	changed := repairSIWCNullableSchema(p)
	if repairSIWCUnsupportedCacheHint(p) {
		changed = true
	}
	if socket := os.Getenv("SIWC_IMAGE_CONVERTER_SOCKET"); socket != "" {
		items, _ := p["input"].([]any)
		for _, raw := range items {
			item, _ := raw.(map[string]any)
			content, _ := item["content"].([]any)
			for _, rawPart := range content {
				part, _ := rawPart.(map[string]any)
				if part["type"] != "input_image" {
					continue
				}
				url, _ := part["image_url"].(string)
				data := siwcRepairableImageData(url)
				if data == nil {
					continue
				}
				if converted, ok := convertSIWCImage(ctx, socket, data); ok {
					part["image_url"] = converted
					changed = true
				}
			}
		}
	}
	if !changed {
		return body, nil
	}
	return json.Marshal(p)
}

type siwcSchemaEdit struct {
	node     map[string]any
	required []any
}

func repairSIWCNullableSchema(p map[string]any) bool {
	text, _ := p["text"].(map[string]any)
	format, _ := text["format"].(map[string]any)
	if format["type"] != "json_schema" || format["strict"] != true {
		return false
	}
	schema, _ := format["schema"].(map[string]any)
	if schema == nil {
		return false
	}
	edits := []siwcSchemaEdit{}
	var walk func(map[string]any, int) bool
	walk = func(s map[string]any, depth int) bool {
		if depth > 64 {
			return false
		}
		if props, ok := s["properties"].(map[string]any); ok {
			req := []any{}
			if v, exists := s["required"]; exists {
				var valid bool
				req, valid = v.([]any)
				if !valid {
					return false
				}
			}
			seen := map[string]bool{}
			for _, v := range req {
				k, ok := v.(string)
				if !ok || seen[k] {
					return false
				}
				seen[k] = true
			}
			next := append([]any{}, req...)
			// JSON object order is immaterial; sort to keep output deterministic.
			keys := siwcSortedKeys(props)
			for _, k := range keys {
				child, ok := props[k].(map[string]any)
				if !ok {
					return false
				}
				if !seen[k] {
					def, has := child["default"]
					if !has || def != nil || !siwcExplicitNullable(child) {
						return false
					}
					next = append(next, k)
				}
				if !walk(child, depth+1) {
					return false
				}
			}
			if len(next) != len(req) {
				edits = append(edits, siwcSchemaEdit{s, next})
			}
		}
		for _, k := range []string{"items", "additionalProperties"} {
			if v, ok := s[k].(map[string]any); ok {
				if !walk(v, depth+1) {
					return false
				}
			}
		}
		for _, k := range []string{"anyOf", "allOf", "oneOf"} {
			if a, ok := s[k].([]any); ok {
				for _, v := range a {
					if child, ok := v.(map[string]any); ok {
						if !walk(child, depth+1) {
							return false
						}
					}
				}
			}
		}
		for _, k := range []string{"$defs", "definitions"} {
			if a, ok := s[k].(map[string]any); ok {
				for _, v := range a {
					if child, ok := v.(map[string]any); ok {
						if !walk(child, depth+1) {
							return false
						}
					}
				}
			}
		}
		return true
	}
	if !walk(schema, 0) {
		return false
	}
	for _, e := range edits {
		e.node["required"] = e.required
	}
	return len(edits) > 0
}

func siwcSortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	// Kept in a separate helper so no schema content is converted into a string.
	sort.Strings(keys)
	return keys
}
func siwcExplicitNullable(s map[string]any) bool {
	for _, k := range []string{"$ref", "allOf", "oneOf", "not", "if"} {
		if _, ok := s[k]; ok {
			return false
		}
	}
	if value, ok := s["const"]; ok && value != nil {
		return false
	}
	if e, ok := s["enum"].([]any); ok {
		found := false
		for _, v := range e {
			if v == nil {
				found = true
			}
		}
		if !found {
			return false
		}
	}
	if s["type"] == "null" {
		return true
	}
	if a, ok := s["type"].([]any); ok {
		for _, v := range a {
			if v == "null" {
				return true
			}
		}
	}
	if a, ok := s["anyOf"].([]any); ok {
		for _, v := range a {
			if child, ok := v.(map[string]any); ok && child["type"] == "null" && siwcExplicitNullable(child) {
				return true
			}
		}
	}
	return false
}

const siwcImageLimit = 16 * 1024 * 1024

func siwcHEICData(url string) []byte {
	if !strings.HasPrefix(url, "data:") {
		return nil
	}
	i := strings.Index(url, ";base64,")
	if i < 5 || i > 100 {
		return nil
	}
	encoded := url[i+8:]
	if len(encoded) < 16 || len(encoded) > base64.StdEncoding.EncodedLen(siwcImageLimit) {
		return nil
	}
	prefix, err := base64.StdEncoding.DecodeString(encoded[:16])
	if err != nil || len(prefix) != 12 || string(prefix[4:8]) != "ftyp" {
		return nil
	}
	switch string(prefix[8:12]) {
	case "heic", "heix", "hevc", "hevx", "mif1":
	default:
		return nil
	}
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(data) > siwcImageLimit {
		return nil
	}
	return data
}
func convertSIWCImage(ctx context.Context, socket string, data []byte) (string, bool) {
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "unix", socket)
		},
		DisableKeepAlives: true, MaxConnsPerHost: 1,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 50 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://local/convert", bytes.NewReader(data))
	if err != nil {
		return "", false
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := client.Do(req)
	if err != nil {
		return "", false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", false
	}
	image, err := io.ReadAll(io.LimitReader(resp.Body, siwcImageLimit+1))
	if err != nil || len(image) > siwcImageLimit {
		return "", false
	}
	mime := resp.Header.Get("Content-Type")
	valid := (mime == "image/webp" && len(image) >= 12 && string(image[:4]) == "RIFF" && string(image[8:12]) == "WEBP") ||
		(mime == "image/png" && bytes.HasPrefix(image, []byte{137, 80, 78, 71, 13, 10, 26, 10}))
	if !valid {
		return "", false
	}
	return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(image), true
}

// Candidate only: scope cache filtering to the route/model with observed rejection.
// Do not recurse into user text, tool arguments, defaults, or tool outputs.
func repairSIWCUnsupportedCacheHint(p map[string]any) bool {
	if p["model"] != "gpt-6.1-sol" {
		return false
	}
	changed := false
	if _, ok := p["prompt_cache_breakpoint"]; ok {
		delete(p, "prompt_cache_breakpoint")
		changed = true
	}
	items, _ := p["input"].([]any)
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		typ, _ := item["type"].(string)
		if typ != "message" && (typ != "" || item["role"] == nil) {
			continue
		}
		parts, _ := item["content"].([]any)
		for _, raw := range parts {
			part, _ := raw.(map[string]any)
			switch part["type"] {
			case "input_text", "output_text", "input_image", "input_file":
				if _, ok := part["prompt_cache_breakpoint"]; ok {
					delete(part, "prompt_cache_breakpoint")
					changed = true
				}
			}
		}
	}
	return changed
}

func siwcRepairableImageData(url string) []byte {
	if b := siwcHEICData(url); b != nil {
		return b
	}
	if !strings.HasPrefix(url, "data:") {
		return nil
	}
	i := strings.Index(url, ";base64,")
	if i < 5 || i > 100 || len(url[i+8:]) > base64.StdEncoding.EncodedLen(siwcImageLimit) {
		return nil
	}
	b, e := base64.StdEncoding.DecodeString(url[i+8:])
	if e != nil || len(b) > siwcImageLimit || !bytes.HasPrefix(b, []byte{137, 80, 78, 71, 13, 10, 26, 10}) {
		return nil
	}
	bad := false
	end := false
	idat := false
	for off := 8; off < len(b); {
		if len(b)-off < 12 {
			return nil
		}
		n := int(binary.BigEndian.Uint32(b[off : off+4]))
		if n > len(b)-off-12 {
			return nil
		}
		kind := string(b[off+4 : off+8])
		payload := b[off+4 : off+8+n]
		if kind == "acTL" {
			return nil
		}
		if kind == "IDAT" {
			idat = true
		}
		if crc32.ChecksumIEEE(payload) != binary.BigEndian.Uint32(b[off+8+n:off+12+n]) {
			if kind != "IDAT" {
				return nil
			}
			bad = true
		}
		off += 12 + n
		if kind == "IEND" {
			end = off == len(b)
			break
		}
	}
	if !end || !idat || !bad {
		return nil
	}
	return b
}
