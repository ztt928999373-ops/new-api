// Copyright (c) QuantumNous and contributors.
package service

import (
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
)

// ResponsesModelPriced excludes implicit self-use fallbacks. Price lookup
// remains independent from the supplier's model catalog and procurement cap.
func ResponsesModelPriced(name string) bool {
	if billing_setting.GetBillingMode(name) == billing_setting.BillingModeTieredExpr {
		expr, ok := billing_setting.GetBillingExpr(name)
		if !ok || strings.TrimSpace(expr) == "" {
			return false
		}
		_, err := billingexpr.CompileFromCache(expr)
		return err == nil
	}
	if price, ok := ratio_setting.GetModelPrice(name, false); ok {
		return price > 0
	}
	ratio, _, _ := ratio_setting.GetModelRatio(name)
	return ratio_setting.HasConfiguredModelRatio(name) && ratio > 0
}

// The final attempt must still match the request lease and the enrolled channel,
// even when the distributor read stale channel metadata from memory.
func admitManagedResponses(c *gin.Context, req *http.Request, ch *model.Channel, p model.UpstreamBudget, name string) bool {
	if !ManagedResponsesChannel(ch) || c.Request.Method != http.MethodPost || c.Request.URL.Path != "/v1/responses" {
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
	if binding.channelID != ch.Id || binding.origin != ch.GetBaseURL() || binding.modelName != name {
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
	if !p.CanFundResponse(name) || !slices.Contains(ch.GetModels(), name) || !ResponsesModelPriced(name) {
		return false
	}
	limits, _ := c.Get("token_model_limit")
	models, _ := limits.(map[string]bool)
	return c.GetInt("token_id") > 0 && !c.GetBool("token_unlimited_quota") && c.GetBool("token_model_limit_enabled") && models[name] &&
		common.GetContextKeyString(c, constant.ContextKeyUsingGroup) == ch.Group && common.GetContextKeyString(c, constant.ContextKeyTokenGroup) == ch.Group &&
		!common.GetContextKeyBool(c, constant.ContextKeyTokenCrossGroupRetry)
}

// Stateless text turns only. The operator's confirmed ceiling must cover the
// full uncached context and output cap; a byte bound is not a token estimate.
func boundResponsesRequest(fields map[string]json.RawMessage, p model.UpstreamBudget, requestedModel string) bool {
	if p.Currency == model.UpstreamBudgetCurrencyCNY {
		// The one-attempt pilot is plain streamed text, not a general Responses plan.
		if string(fields["stream"]) != "true" || common.GetJsonType(fields["input"]) != "string" {
			return false
		}
		for key := range fields {
			switch key {
			case "model", "input", "stream", "store", "max_output_tokens":
			default:
				return false
			}
		}
	}
	for key := range fields {
		switch key {
		case "model", "input", "instructions", "stream", "store", "max_output_tokens", "reasoning", "include", "text",
			"tools", "tool_choice", "parallel_tool_calls", "prompt_cache_key", "metadata", "client_metadata", "temperature", "top_p":
		default:
			return false
		}
	}
	var name string
	if common.Unmarshal(fields["model"], &name) != nil || name != requestedModel || (fields["store"] != nil && string(fields["store"]) != "false") {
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
	if fields["tools"] != nil && !boundLocalTools(fields, true) {
		return false
	}
	if common.GetJsonType(fields["input"]) == "string" {
		return true
	}
	var items []map[string]json.RawMessage
	if common.Unmarshal(fields["input"], &items) != nil || len(items) == 0 {
		return false
	}
	for _, item := range items {
		switch string(item["type"]) {
		case "", `"message"`:
			if !boundResponsesText(item, "content") {
				return false
			}
		case `"function_call_output"`, `"custom_tool_call_output"`:
			if !boundResponsesText(item, "output") {
				return false
			}
		case `"additional_tools"`:
			if string(item["role"]) != `"developer"` || !boundLocalTools(item, true) {
				return false
			}
			for key := range item {
				switch key {
				case "type", "id", "role", "tools":
				default:
					return false
				}
			}
		case `"function_call"`, `"custom_tool_call"`, `"reasoning"`:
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

// Codex sends client tools either at the top level or in additional_tools.
// A namespace may group local leaves, never another namespace or hosted tool.
func boundLocalTools(parent map[string]json.RawMessage, allowNamespace bool) bool {
	var tools []map[string]json.RawMessage
	if common.Unmarshal(parent["tools"], &tools) != nil || tools == nil || (!allowNamespace && len(tools) == 0) {
		return false
	}
	for _, tool := range tools {
		switch string(tool["type"]) {
		case `"function"`, `"custom"`:
			if tool["tools"] != nil {
				return false
			}
		case `"namespace"`:
			if !allowNamespace || !boundLocalTools(tool, false) {
				return false
			}
		default:
			return false
		}
	}
	encoded, err := common.Marshal(tools)
	if err != nil {
		return false
	}
	parent["tools"] = encoded
	return true
}

func boundResponsesText(item map[string]json.RawMessage, field string) bool {
	if common.GetJsonType(item[field]) == "string" {
		return true
	}
	var parts []map[string]json.RawMessage
	if common.Unmarshal(item[field], &parts) != nil || parts == nil {
		return false
	}
	for _, part := range parts {
		switch string(part["type"]) {
		case `"input_text"`, `"output_text"`:
		default:
			return false
		}
	}
	encoded, err := common.Marshal(parts)
	if err != nil {
		return false
	}
	item[field] = encoded
	return true
}
