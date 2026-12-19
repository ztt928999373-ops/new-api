// Copyright (c) QuantumNous and contributors.
package service

import (
	"context"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/credentialcrypto"
	"github.com/QuantumNous/new-api/service/credentials"
	"github.com/QuantumNous/new-api/setting/system_setting"
)

// FetchManagedModelIDs is the only metadata operation for a managed Responses
// supplier. It has no inference path, user-controlled headers, or redirects.
func FetchManagedModelIDs(ctx context.Context, ch *model.Channel, actorID string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if actorID == "" || actorID == "0" || ch == nil || ch.BaseURL == nil || *ch.BaseURL == "" || !credentials.OpenAIManagedConfiguration(*ch) || ch.ChannelInfo.IsMultiKey {
		return nil, credentialcrypto.ErrUnavailable
	}
	if ch.Id == 0 && ch.CredentialRef == "" {
		if !approvedResponsesTarget(ch, true) || credentials.ValidateOpenAIKeyBundle(*ch, ch.Key) != nil {
			return nil, credentialcrypto.ErrUnavailable
		}
		return readSupplierModelIDs(ctx, ch.GetBaseURL(), ch.Key)
	}
	store := ConfiguredCredentialStore()
	if store == nil || ch.Id <= 0 || !ManagedResponsesChannel(ch) {
		return nil, credentialcrypto.ErrUnavailable
	}
	actor := credentials.Principal{TenantID: "default", UserID: actorID, PlatformOperator: true}
	head, err := store.Metadata(ctx, actor, ch.CredentialRef)
	if err != nil || head.Status != "active" || head.OwnerType != "platform" || head.Provider != "openai" ||
		(head.CredentialType != "api_key" && head.CredentialType != "channel_key_bundle") {
		return nil, credentialcrypto.ErrUnavailable
	}
	var models []string
	err = WithConfiguredCredentialContext(ctx, actor, ch.CredentialRef, uint64(head.CurrentVersion), func(lease context.Context, secret []byte) error {
		var current model.Channel
		if store.DB.WithContext(lease).First(&current, ch.Id).Error != nil || current.CredentialRef != ch.CredentialRef ||
			current.GetBaseURL() != ch.GetBaseURL() || current.Status != ch.Status || !ManagedResponsesChannel(&current) ||
			credentials.ValidateOpenAIKeyBundle(current, string(secret)) != nil {
			return credentialcrypto.ErrUnavailable
		}
		var fetchErr error
		models, fetchErr = readSupplierModelIDs(lease, current.GetBaseURL(), string(secret))
		return fetchErr
	})
	if err != nil {
		return nil, credentialcrypto.ErrUnavailable
	}
	return models, nil
}

func readSupplierModelIDs(ctx context.Context, origin, key string) ([]string, error) {
	setting := system_setting.GetFetchSetting()
	client := GetSSRFProtectedHTTPClient()
	if client == nil || client.Transport == nil || setting == nil || !setting.EnableSSRFProtection || setting.AllowPrivateIp || !setting.ApplyIPFilterForDomain {
		return nil, credentialcrypto.ErrUnavailable
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+"/v1/models", nil)
	if err != nil {
		return nil, credentialcrypto.ErrUnavailable
	}
	// The shared protected transport normally observes environment proxies.
	// This endpoint must use its address-checked direct dialer instead.
	if proxy, err := http.ProxyFromEnvironment(req); err != nil || proxy != nil {
		return nil, credentialcrypto.ErrUnavailable
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept", "application/json")
	scoped := &http.Client{Transport: client.Transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := scoped.Do(req)
	if err != nil {
		return nil, credentialcrypto.ErrUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, credentialcrypto.ErrUnavailable
	}
	const maxCatalogSize = 1 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxCatalogSize+1))
	var response struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err != nil || len(body) > maxCatalogSize || common.Unmarshal(body, &response) != nil || len(response.Data) == 0 || len(response.Data) > 1024 {
		return nil, credentialcrypto.ErrUnavailable
	}
	ids := make([]string, 0, len(response.Data))
	seen := make(map[string]bool, len(response.Data))
	for _, item := range response.Data {
		if !model.ValidResponsesModelID(item.ID) || strings.Contains(item.ID, key) || strings.HasPrefix(strings.ToLower(item.ID), "sk-") {
			return nil, credentialcrypto.ErrUnavailable
		}
		if !seen[item.ID] {
			ids = append(ids, item.ID)
			seen[item.ID] = true
		}
	}
	return ids, nil
}
