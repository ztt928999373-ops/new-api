// Copyright (c) QuantumNous and contributors.
package service

import (
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
)

// The final attempt must still match the request lease and the enrolled channel,
// even when the distributor read stale channel metadata from memory.
func admitManagedResponses(c *gin.Context, req *http.Request, ch *model.Channel, p model.UpstreamBudget) bool {
	if !ManagedResponsesChannel(ch) || p.Model != ch.Models || c.Request.Method != http.MethodPost || c.Request.URL.Path != "/v1/responses" {
		return false
	}
	if req.URL.String() != ch.GetBaseURL()+"/v1/responses" || (req.Host != "" && req.Host != req.URL.Host) {
		return false
	}
	value, _ := c.Get(channelRequestLeaseKey)
	binding, ok := value.(channelRequestLease)
	if !ok || binding.lease == nil || binding.reference != ch.CredentialRef || binding.lease.Context().Err() != nil {
		return false
	}
	if binding.channelID != ch.Id || binding.origin != ch.GetBaseURL() {
		return false
	}
	// Never forward a different supplier's bearer, even via a second header.
	for name := range req.Header {
		if strings.EqualFold(name, "Authorization") && name != "Authorization" {
			return false
		}
	}
	auth := req.Header.Values("Authorization")
	if len(auth) != 1 || sha256.Sum256([]byte(auth[0])) != binding.authorization {
		return false
	}
	limits, _ := c.Get("token_model_limit")
	models, _ := limits.(map[string]bool)
	return c.GetInt("token_id") > 0 && !c.GetBool("token_unlimited_quota") && c.GetBool("token_model_limit_enabled") && models[p.Model] &&
		common.GetContextKeyString(c, constant.ContextKeyUsingGroup) == ch.Group && common.GetContextKeyString(c, constant.ContextKeyTokenGroup) == ch.Group &&
		!common.GetContextKeyBool(c, constant.ContextKeyTokenCrossGroupRetry)
}

// Stateless text turns only. The operator's confirmed ceiling must cover the
// full uncached context and output cap; a byte bound is not a token estimate.
func boundResponsesRequest(fields map[string]json.RawMessage, p model.UpstreamBudget) bool {
	for key := range fields {
		switch key {
		case "model", "input", "instructions", "stream", "store", "max_output_tokens", "reasoning", "include", "text",
			"tools", "tool_choice", "parallel_tool_calls", "prompt_cache_key", "metadata", "client_metadata", "temperature", "top_p":
		default:
			return false
		}
	}
	var name string
	if common.Unmarshal(fields["model"], &name) != nil || name != p.Model || (fields["store"] != nil && string(fields["store"]) != "false") {
		return false
	}
	fields["store"] = json.RawMessage("false")
	if raw, ok := fields["max_output_tokens"]; ok {
		var n int64
		if common.Unmarshal(raw, &n) != nil || n < 1 || n > p.MaxOutputTokens {
			return false
		}
	} else {
		fields["max_output_tokens"] = json.RawMessage(strconv.FormatInt(p.MaxOutputTokens, 10))
	}
	// Only client-executed tools. Hosted search, MCP, image generation and
	// other separately billed services have no approved envelope here.
	if choice, ok := fields["tool_choice"]; ok {
		switch string(choice) {
		case `"auto"`, `"none"`, `"required"`:
		default:
			return false
		}
	}
	if raw, ok := fields["tools"]; ok {
		var tools []map[string]json.RawMessage
		if common.Unmarshal(raw, &tools) != nil || tools == nil {
			return false
		}
		for _, tool := range tools {
			var kind string
			if common.Unmarshal(tool["type"], &kind) != nil || (kind != "function" && kind != "custom") {
				return false
			}
		}
		encoded, err := common.Marshal(tools)
		if err != nil {
			return false
		}
		fields["tools"] = encoded
	}
	var input any
	if common.Unmarshal(fields["input"], &input) != nil {
		return false
	}
	if _, text := input.(string); text {
		return true
	}
	items, ok := input.([]any)
	if !ok || len(items) == 0 {
		return false
	}
	for _, raw := range items {
		item, ok := raw.(map[string]any)
		if !ok {
			return false
		}
		switch item["type"] {
		case nil, "message":
			if !responsesTextContent(item["content"]) {
				return false
			}
		case "function_call_output", "custom_tool_call_output":
			if !responsesTextContent(item["output"]) {
				return false
			}
		case "function_call", "custom_tool_call", "reasoning":
		default:
			return false
		}
	}
	// Apply the same nested field interpretation that was validated above.
	canonical, err := common.Marshal(items)
	if err != nil {
		return false
	}
	fields["input"] = canonical
	return true
}

func responsesTextContent(content any) bool {
	if _, ok := content.(string); ok {
		return true
	}
	parts, ok := content.([]any)
	if !ok {
		return false
	}
	for _, part := range parts {
		obj, ok := part.(map[string]any)
		if !ok || (obj["type"] != "input_text" && obj["type"] != "output_text") {
			return false
		}
	}
	return true
}
