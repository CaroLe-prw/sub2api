package service

import (
	"bytes"
	"context"
	"strings"

	"github.com/tidwall/gjson"
)

func RequestRequiresNonSIWC(body []byte) bool {
	if !bytes.Contains(body, []byte("input_audio")) {
		return false
	}
	input := gjson.Get(openAIWSPayloadStringView(body), "input")
	if !input.IsArray() {
		return false
	}
	found := false
	input.ForEach(func(_, item gjson.Result) bool {
		if strings.TrimSpace(item.Get("type").String()) == "input_audio" {
			found = true
			return false
		}
		item.Get("content").ForEach(func(_, part gjson.Result) bool {
			if strings.TrimSpace(part.Get("type").String()) == "input_audio" {
				found = true
				return false
			}
			return true
		})
		return !found
	})
	return found
}

func (s *OpenAIGatewayService) GroupHasAccountForCapability(ctx context.Context, groupID *int64, platform string, capability OpenAIEndpointCapability) bool {
	if s == nil {
		return false
	}
	accounts, err := s.listSchedulableAccounts(ctx, groupID, platform)
	if err != nil {
		return true
	}
	for i := range accounts {
		if accounts[i].SupportsOpenAIEndpointCapability(capability) {
			return true
		}
	}
	return false
}
