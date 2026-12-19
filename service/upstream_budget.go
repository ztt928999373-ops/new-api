package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

const UpstreamBudgetManagedKey = "upstream_budget_managed_channel"
const UpstreamBudgetProtectedKey = "upstream_budget_protected_channel"

var ErrUpstreamChannelUnavailable = errors.New("upstream channel unavailable")

const (
	UpstreamBudgetProviderOpenAI  = "openai"
	UpstreamBudgetProviderBailian = "bailian"
)

// IsSupportedUpstreamBudgetChannel is the configuration-side allowlist. It
// deliberately accepts only the managed channel shapes whose final request
// boundary can be checked without reading a supplier secret.
func IsSupportedUpstreamBudgetChannel(channel *model.Channel) bool {
	if channel == nil || channel.CredentialRef == "" || channel.Key != "" {
		return false
	}
	if channel.Type == constant.ChannelTypeOpenAI {
		return true
	}
	return isManagedBailianChannel(*channel)
}

func isManagedBailianChannel(channel model.Channel) bool {
	if channel.Type != constant.ChannelTypeAli || channel.CredentialRef == "" || channel.Key != "" {
		return false
	}
	return channel.BaseURL != nil && ValidateBailianBaseURL(*channel.BaseURL) &&
		channel.Models == "qwen4-max" && !channel.ChannelInfo.IsMultiKey && hasDefaultBailianOptions(&channel)
}

// ReadEnabledUpstreamChannel checks the authoritative row at the final send
// boundary. Selection snapshots and budget flags cannot authorize dispatch.
func ReadEnabledUpstreamChannel(ctx context.Context, channelID int) (model.Channel, error) {
	var channel model.Channel
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if channelID <= 0 || model.DB == nil || model.DB.WithContext(ctx).Select("id", "status", "type", "key", "credential_ref", "upstream_budget_enabled", "group", "models", "base_url", "other", "settings", "setting", "param_override", "header_override", "model_mapping", "channel_info").First(&channel, channelID).Error != nil || channel.Status != common.ChannelStatusEnabled {
		return channel, ErrUpstreamChannelUnavailable
	}
	return channel, nil
}

type UpstreamBudgetAttempt struct {
	id   string
	db   *gorm.DB
	once sync.Once
}

func (a *UpstreamBudgetAttempt) Finish() {
	if a == nil {
		return
	}
	a.once.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		// Failed settlement leaves durable held liability; never free on error.
		_ = model.ChargeUpstreamCeiling(ctx, a.db, a.id)
	})
}

type upstreamBudgetBody struct {
	io.ReadCloser
	attempt *UpstreamBudgetAttempt
}

func (b *upstreamBudgetBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		b.attempt.Finish()
	}
	return n, err
}
func (b *upstreamBudgetBody) Close() error {
	err := b.ReadCloser.Close()
	b.attempt.Finish()
	return err
}

func (a *UpstreamBudgetAttempt) BindResponse(resp *http.Response) {
	if a == nil {
		return
	}
	if resp == nil || resp.Body == nil {
		a.Finish()
		return
	}
	resp.Body = &upstreamBudgetBody{ReadCloser: resp.Body, attempt: a}
}

// BeginUpstreamBudget is called on each FINAL outbound attempt, after mapping
// and parameter overrides. Every channel is checked even without a budget.
// A declared ceiling is financial configuration, never an observed invoice.
func BeginUpstreamBudget(c *gin.Context, req *http.Request, channelID, channelType int) (*UpstreamBudgetAttempt, error) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
	defer cancel()
	channel, err := ReadEnabledUpstreamChannel(ctx, channelID)
	if err != nil {
		return nil, err
	}
	managedBailian := isManagedBailianChannel(channel)
	if channel.Type == constant.ChannelTypeAli && channel.CredentialRef != "" && !managedBailian {
		return nil, model.ErrUpstreamBudget
	}
	if !channel.UpstreamBudgetEnabled {
		if managedBailian || managedSupplierRequiresResponses(&channel) || (c.Request.URL.Path == "/v1/responses" && (channel.CredentialRef != "" || c.GetBool(UpstreamBudgetManagedKey) || c.GetBool(UpstreamBudgetProtectedKey))) {
			return nil, model.ErrUpstreamBudget
		}
		return nil, nil
	}
	var p model.UpstreamBudget
	if model.DB.WithContext(ctx).First(&p, "channel_id = ?", channelID).Error != nil || !p.Enabled || !p.CeilingConfirmed || len(p.CostBasisHash) != 64 || p.ValidUntil <= time.Now().Unix() || !p.ValidRequestLimit() || p.MaxOutputTokens < 1 || p.MaxOutputTokens > 32768 {
		return nil, model.ErrUpstreamBudget
	}
	if common.DebugEnabled || common.TLSInsecureSkipVerify || req.Method != http.MethodPost || req.URL.User != nil || req.URL.RawQuery != "" || req.URL.Fragment != "" || req.Body == nil {
		return nil, model.ErrUpstreamBudget
	}
	requestedModel := p.Model
	oversizeErr := model.ErrUpstreamBudget
	if p.Provider == model.ResponsesBudgetProvider {
		requestedModel = c.GetString("original_model")
		oversizeErr = common.ErrRequestBodyTooLarge
		if channelType != constant.ChannelTypeOpenAI || !admitManagedResponses(c, req, &channel, p, requestedModel) {
			return nil, model.ErrUpstreamBudget
		}
	} else {
		if managedBailian {
			if p.Provider != UpstreamBudgetProviderBailian || p.Model != "qwen4-max" || channelType != constant.ChannelTypeAli || !validBailianRequestURL(channel, req.URL) {
				return nil, model.ErrUpstreamBudget
			}
		} else if p.Provider != "" && p.Provider != UpstreamBudgetProviderOpenAI {
			return nil, model.ErrUpstreamBudget
		}
		playgroundManagedOpenAI := c.Request.URL.Path == "/pg/chat/completions" && channel.Type == constant.ChannelTypeOpenAI && channel.CredentialRef != "" && channel.Key == ""
		if (!managedBailian && channelType != constant.ChannelTypeOpenAI) || (c.Request.URL.Path != "/v1/chat/completions" && !playgroundManagedOpenAI) {
			return nil, model.ErrUpstreamBudget
		}
		if !managedBailian && (req.URL.Scheme != "https" || req.URL.Host != "api.openai.com" || req.URL.EscapedPath() != "/v1/chat/completions") {
			return nil, model.ErrUpstreamBudget
		}
	}
	data, err := io.ReadAll(io.LimitReader(req.Body, p.MaxRequestBytes+1))
	_ = req.Body.Close()
	if err != nil {
		return nil, model.ErrUpstreamBudget
	}
	if int64(len(data)) > p.MaxRequestBytes {
		return nil, oversizeErr
	}
	var fields map[string]json.RawMessage
	if common.Unmarshal(data, &fields) != nil {
		return nil, model.ErrUpstreamBudget
	}
	if p.Provider == model.ResponsesBudgetProvider {
		if !boundResponsesRequest(fields, p, requestedModel) {
			return nil, model.ErrUpstreamBudget
		}
	} else if !validBudgetChat(fields, p, managedBailian) {
		return nil, model.ErrUpstreamBudget
	}
	// Canonicalize duplicates before sending; upstream parser precedence cannot
	// reinterpret a different output limit. Disable replayable-body retries.
	data, err = common.Marshal(fields)
	if err != nil {
		return nil, model.ErrUpstreamBudget
	}
	if int64(len(data)) > p.MaxRequestBytes {
		return nil, oversizeErr
	}
	req.Body = io.NopCloser(bytes.NewReader(data))
	req.GetBody = nil
	req.ContentLength = int64(len(data))
	if c.Request.Context().Err() != nil {
		return nil, model.ErrUpstreamBudget
	}
	r, err := model.ReserveUpstreamModelCost(ctx, model.DB, p, requestedModel)
	if err != nil {
		return nil, model.ErrUpstreamBudget
	}
	c.Header("X-Upstream-Reservation-ID", r.ID)
	return &UpstreamBudgetAttempt{id: r.ID, db: model.DB}, nil
}

func validBudgetChat(fields map[string]json.RawMessage, p model.UpstreamBudget, managedBailian bool) bool {
	for key := range fields {
		switch key {
		case "model", "messages", "max_tokens", "max_completion_tokens", "n", "stream", "stream_options":
		case "enable_thinking":
			if !managedBailian {
				return false
			}
		default:
			return false
		}
	}
	var name string
	if common.Unmarshal(fields["model"], &name) != nil || name != p.Model {
		return false
	}
	var messages []map[string]json.RawMessage
	if common.Unmarshal(fields["messages"], &messages) != nil || len(messages) < 1 || len(messages) > 16 {
		return false
	}
	for _, message := range messages {
		if len(message) != 2 {
			return false
		}
		var role, content string
		if common.Unmarshal(message["role"], &role) != nil || common.Unmarshal(message["content"], &content) != nil {
			return false
		}
		if string(message["content"]) == "null" {
			return false
		}
		if role != "user" && role != "system" && role != "assistant" {
			return false
		}
	}
	encoded, err := common.Marshal(messages)
	fields["messages"] = encoded
	if err != nil {
		return false
	}
	var maximum int64
	limit, exists := fields["max_tokens"]
	if other, ok := fields["max_completion_tokens"]; ok {
		if exists {
			return false
		}
		limit, exists = other, true
	}
	if !exists || common.Unmarshal(limit, &maximum) != nil || maximum < 1 || maximum > p.MaxOutputTokens {
		return false
	}
	if n, ok := fields["n"]; ok {
		var count int64
		if common.Unmarshal(n, &count) != nil || count != 1 {
			return false
		}
	}
	if stream, ok := fields["stream"]; ok {
		var value bool
		if string(stream) == "null" || common.Unmarshal(stream, &value) != nil {
			return false
		}
		if managedBailian && value {
			return false
		}
	}
	if managedBailian {
		thinking, ok := fields["enable_thinking"]
		var value bool
		if !ok || string(thinking) == "null" || common.Unmarshal(thinking, &value) != nil || value {
			return false
		}
	}
	if options, ok := fields["stream_options"]; ok {
		if managedBailian {
			return false
		}
		var value map[string]bool
		if common.Unmarshal(options, &value) != nil {
			return false
		}
		for key := range value {
			if key != "include_usage" {
				return false
			}
		}
	}
	return true
}

func validBailianRequestURL(channel model.Channel, target *url.URL) bool {
	if channel.BaseURL == nil || target == nil {
		return false
	}
	base, err := url.Parse(*channel.BaseURL)
	if err != nil || target.Scheme != "https" || target.Host != base.Host || target.Port() != "" || target.Path != "/compatible-mode/v1/chat/completions" {
		return false
	}
	return true
}
