// Copyright (c) QuantumNous and contributors.
package credentials

import (
	"context"
	"net"
	"net/url"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/credentialcrypto"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// ValidateOpenAIKeyBundle bounds an opaque newline-separated bundle. Slot count
// is stable on rotation so existing disabled slots retain their meaning.
func ValidateOpenAIKeyBundle(ch model.Channel, secret string) error {
	if secret == "" || len(secret) > 65536 {
		return credentialcrypto.ErrUnavailable
	}
	keys := strings.Split(secret, "\n")
	if len(keys) > 128 || (!ch.ChannelInfo.IsMultiKey && len(keys) != 1) || (ch.ChannelInfo.IsMultiKey && len(keys) != ch.ChannelInfo.MultiKeySize) {
		return credentialcrypto.ErrUnavailable
	}
	for _, key := range keys {
		if key == "" || len(key) > 512 || strings.ContainsAny(key, "\r\t \"\\[]{}") {
			return credentialcrypto.ErrUnavailable
		}
	}
	return nil
}

// OpenAIManagedConfiguration deliberately excludes alternate secret writers and
// task/proxy/header overrides until they have their own credential review.
func OpenAIManagedConfiguration(ch model.Channel) bool {
	if ch.Type != constant.ChannelTypeOpenAI || ch.Other != "" || common.TLSInsecureSkipVerify || common.DebugEnabled {
		return false
	}
	if ch.BaseURL != nil && *ch.BaseURL != "" {
		target, err := url.Parse(*ch.BaseURL)
		if err != nil || target.Hostname() == "" || target.User != nil || target.RawQuery != "" || target.Fragment != "" {
			return false
		}
		if target.Scheme != "https" {
			ip := net.ParseIP(target.Hostname())
			if target.Scheme != "http" || ip == nil || !ip.IsLoopback() {
				return false
			}
		}
	}
	// Only model discovery may be active in OtherSettings. Other fields must be inert form defaults.
	configurations := []string{ch.OtherSettings}
	if ch.Setting != nil {
		configurations = append(configurations, *ch.Setting)
	}
	for index, raw := range configurations {
		if raw == "" {
			continue
		}
		var fields map[string]any
		if common.UnmarshalJsonStr(raw, &fields) != nil || fields == nil {
			return false
		}
		for key, value := range fields {
			switch key {
			case "force_format", "thinking_to_content", "pass_through_body_enabled", "responses_websocket_enabled", "system_prompt_override", "allow_service_tier", "disable_store", "allow_safety_identifier", "allow_include_obfuscation", "allow_inference_geo", "disable_task_polling_sleep":
				if value != false {
					return false
				}
			case "proxy", "system_prompt":
				if value != "" {
					return false
				}
			case "upstream_model_update_check_enabled", "upstream_model_update_auto_sync_enabled":
				if _, ok := value.(bool); index != 0 || !ok {
					return false
				}
			case "upstream_model_update_ignored_models", "upstream_model_update_last_detected_models", "upstream_model_update_last_removed_models":
				items, ok := value.([]any)
				if index != 0 || !ok || len(items) > 1024 {
					return false
				}
				for _, item := range items {
					if name, ok := item.(string); !ok || len(name) > 256 || strings.ContainsAny(name, ",\r\n") {
						return false
					}
				}
			case "upstream_model_update_last_check_time":
				n, ok := value.(float64)
				if index != 0 || !ok || n < 0 || n > 1<<53 || n != float64(int64(n)) {
					return false
				}
			default:
				return false
			}
		}
	}
	return (ch.HeaderOverride == nil || *ch.HeaderOverride == "") &&
		(ch.ParamOverride == nil || *ch.ParamOverride == "") && !common.TLSInsecureSkipVerify && !common.DebugEnabled
}

// CreateOpenAIChannels commits encrypted bundles, channel rows and abilities
// together. No plaintext is submitted to a channel SQL statement or SQL logger.
func (s *Store) CreateOpenAIChannels(ctx context.Context, actor Principal, channels []model.Channel) error {
	if len(channels) == 0 || len(channels) > 128 {
		return credentialcrypto.ErrUnavailable
	}
	for _, ch := range channels {
		if !OpenAIManagedConfiguration(ch) || ch.CredentialRef != "" || ValidateOpenAIKeyBundle(ch, ch.Key) != nil {
			return credentialcrypto.ErrUnavailable
		}
	}
	err := s.DB.WithContext(ctx).Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)}).Transaction(func(tx *gorm.DB) error {
		local := *s
		local.DB = tx
		for _, ch := range channels {
			secret := []byte(ch.Key)
			ch.Key, ch.Keys = "", nil
			head, err := local.Create(ctx, actor, true, "openai", "channel_key_bundle", "relay", secret)
			clear(secret)
			if err != nil {
				return err
			}
			ch.Id, ch.CredentialRef, ch.Status = 0, head.ID, common.ChannelStatusManuallyDisabled
			ch.UpstreamBudgetEnabled = false
			ch.ChannelInfo = model.ChannelInfo{IsMultiKey: ch.ChannelInfo.IsMultiKey, MultiKeySize: ch.ChannelInfo.MultiKeySize, MultiKeyMode: ch.ChannelInfo.MultiKeyMode}
			if err := tx.Create(&ch).Error; err != nil {
				return err
			}
			if err := ch.AddAbilities(tx); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return credentialcrypto.ErrUnavailable
	}
	return nil
}
