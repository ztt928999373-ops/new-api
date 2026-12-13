package controller

import (
	"encoding/json"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service/authz"
	"github.com/gin-gonic/gin"
)

func requestHasField(requestData map[string]any, name string) bool {
	for field := range requestData {
		if strings.EqualFold(field, name) {
			return true
		}
	}
	return false
}

func channelFieldIsClassified(fields map[string]struct{}, name string) bool {
	for field := range fields {
		if strings.EqualFold(field, name) {
			return true
		}
	}
	return false
}

func takeChannelSensitiveFieldsRedacted(requestData map[string]any) bool {
	redacted := false
	for field, value := range requestData {
		if !strings.EqualFold(field, "sensitive_fields_redacted") {
			continue
		}
		if marked, _ := value.(bool); marked {
			redacted = true
		}
		delete(requestData, field)
	}
	return redacted
}

func channelHasSensitiveChanges(channel *PatchChannel, origin *model.Channel, requestData map[string]any) bool {
	if requestHasField(requestData, "type") && channel.Type != origin.Type {
		return true
	}
	if requestHasField(requestData, "key") && channel.Key != "" && channel.Key != origin.Key {
		return true
	}
	if requestHasField(requestData, "base_url") && !equalStringPtr(channel.BaseURL, origin.BaseURL) {
		return true
	}
	if requestHasField(requestData, "openai_organization") && !equalStringPtr(channel.OpenAIOrganization, origin.OpenAIOrganization) {
		return true
	}
	if requestHasField(requestData, "header_override") && !equalStringPtr(channel.HeaderOverride, origin.HeaderOverride) {
		return true
	}
	if requestHasField(requestData, "param_override") && !equalStringPtr(channel.ParamOverride, origin.ParamOverride) {
		return true
	}
	if requestHasField(requestData, "setting") && !equalStringPtr(channel.Setting, origin.Setting) {
		return true
	}
	if requestHasField(requestData, "other") && channel.Other != origin.Other {
		return true
	}
	if requestHasField(requestData, "settings") && channel.OtherSettings != origin.OtherSettings {
		return true
	}
	if requestHasField(requestData, "key_mode") && channel.KeyMode != nil {
		return true
	}
	// Fail closed: any field present in the request that is neither a known
	// sensitive field (gated above) nor an explicitly classified non-sensitive
	// field must be treated as sensitive. This keeps a newly added channel field
	// from silently becoming editable by ChannelWrite-only admins until it is
	// consciously classified in channelNonSensitiveFields.
	for field := range requestData {
		if channelFieldIsClassified(channelSensitiveFields, field) ||
			channelFieldIsClassified(channelNonSensitiveFields, field) ||
			channelFieldIsClassified(channelOperationalFields, field) ||
			channelFieldIsClassified(channelReadOnlyFields, field) {
			continue
		}
		return true
	}
	return false
}

// channelSensitiveFields lists the channel fields whose modification requires
// ChannelSensitiveWrite. They are each checked individually in
// channelHasSensitiveChanges with a precise old-vs-new comparison; this set is
// used to exclude them from the fail-closed scan for unknown fields.
var channelSensitiveFields = map[string]struct{}{
	"type":                {},
	"key":                 {},
	"base_url":            {},
	"openai_organization": {},
	"header_override":     {},
	"param_override":      {},
	"setting":             {},
	"other":               {},
	"settings":            {},
	"key_mode":            {},
}

// channelOperationalFields lists fields managed by operation endpoints instead
// of the general channel edit endpoint.
var channelOperationalFields = map[string]struct{}{
	"status": {},
}

// channelReadOnlyFields lists server-managed/accounting fields that the general
// channel edit endpoint must ignore even if a client sends them.
var channelReadOnlyFields = map[string]struct{}{
	"created_time":         {},
	"test_time":            {},
	"response_time":        {},
	"balance":              {},
	"balance_updated_time": {},
	"used_quota":           {},
}

func clearChannelReadOnlyFields(channel *PatchChannel, requestData map[string]any) {
	for field := range requestData {
		switch {
		case strings.EqualFold(field, "created_time"):
			channel.CreatedTime = 0
		case strings.EqualFold(field, "test_time"):
			channel.TestTime = 0
		case strings.EqualFold(field, "response_time"):
			channel.ResponseTime = 0
		case strings.EqualFold(field, "balance"):
			channel.Balance = 0
		case strings.EqualFold(field, "balance_updated_time"):
			channel.BalanceUpdatedTime = 0
		case strings.EqualFold(field, "used_quota"):
			channel.UsedQuota = 0
		}
	}
}

// channelNonSensitiveFields lists routing / server-managed channel
// fields a ChannelWrite admin may edit without ChannelSensitiveWrite. When a new
// field is added to model.Channel it must be added to either this set or
// channelSensitiveFields or channelOperationalFields; otherwise it falls through
// to the fail-closed branch and is treated as sensitive. The
// TestChannelFieldsAreClassified guard test enforces this.
var channelNonSensitiveFields = map[string]struct{}{
	"id":                  {},
	"test_model":          {},
	"name":                {},
	"weight":              {},
	"models":              {},
	"group":               {},
	"model_mapping":       {},
	"status_code_mapping": {},
	"priority":            {},
	"auto_ban":            {},
	"other_info":          {},
	"tag":                 {},
	"remark":              {},
	"channel_info":        {},
	"multi_key_mode":      {},
}

// channelReadDTO uses a response copy and a public field allowlist. Opaque
// historical config is never classified by guessing secret names or formats.
func channelReadDTO(c *gin.Context, channel *model.Channel) (map[string]json.RawMessage, error) {
	c.Header("Cache-Control", "no-store")
	copy := *channel
	copy.Key = ""
	clearChannelInfo(&copy)
	copy.ChannelInfo.MultiKeyDisabledReason = nil
	copy.ChannelInfo.MultiKeyDisabledTime = nil
	data, err := common.Marshal(copy)
	if err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err = common.Unmarshal(data, &fields); err != nil {
		return nil, err
	}
	sensitive := authz.Can(c.GetInt("id"), c.GetInt("role"), authz.ChannelSecretView)
	if !sensitive {
		for field := range fields {
			_, routing := channelNonSensitiveFields[field]
			_, readonly := channelReadOnlyFields[field]
			_, operational := channelOperationalFields[field]
			if field == "other_info" || (!routing && !readonly && !operational && field != "type" && field != "key") {
				delete(fields, field)
			}
		}
	}
	fields["sensitive_fields_redacted"], err = common.Marshal(!sensitive)
	return fields, err
}

func channelReadDTOs(c *gin.Context, channels []*model.Channel) ([]map[string]json.RawMessage, error) {
	result := make([]map[string]json.RawMessage, 0, len(channels))
	for _, channel := range channels {
		item, err := channelReadDTO(c, channel)
		if err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, nil
}
