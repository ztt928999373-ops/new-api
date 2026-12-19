// Copyright (c) QuantumNous and contributors.
package service

import (
	"context"
	"crypto/sha256"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/credentialcrypto"
	"github.com/QuantumNous/new-api/service/credentials"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"gorm.io/gorm"
)

// Credential wiring is explicit; startup does not migrate data or create KEKs.
var channelCredentialResolver atomic.Pointer[credentials.Resolver]

var bailianWorkspaceHost = regexp.MustCompile(`^ws-[a-z0-9]{16}\.cn-beijing\.maas\.aliyuncs\.com$`)
var bailianModelName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,127}$`)

var defaultBailianModels = map[string]struct{}{
	"qwen3.7-flash-2026-07-15": {},
	"qwen4-max":                {},
}

func BailianModelAllowed(name string) bool {
	if !bailianModelName.MatchString(name) {
		return false
	}
	configured := os.Getenv("BAILIAN_ALLOWED_MODELS")
	if configured == "" {
		_, ok := defaultBailianModels[name]
		return ok
	}
	for modelName := range strings.SplitSeq(configured, ",") {
		if modelName == name {
			return true
		}
	}
	return false
}

func ValidateBailianBaseURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Opaque != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawPath != "" {
		return false
	}
	if u.Host == "dashscope.aliyuncs.com" && u.Path == "" {
		return true
	}
	return bailianWorkspaceHost.MatchString(u.Host) && u.Path == "/compatible-mode/v1"
}

func ConfiguredBailianBaseURL() string {
	baseURL := os.Getenv("BAILIAN_BASE_URL")
	if baseURL == "" {
		baseURL = "https://dashscope.aliyuncs.com"
	}
	if !ValidateBailianBaseURL(baseURL) {
		return ""
	}
	return baseURL
}

// Configuration is opt-in; schema setup never creates KEKs or migrates legacy secrets.
func InitSupplierCredentialStorage(db *gorm.DB) error {
	path := os.Getenv("SUPPLIER_CREDENTIAL_KEYRING_PATH")
	if path == "" {
		return nil
	}
	environment := os.Getenv("SUPPLIER_CREDENTIAL_ENVIRONMENT")
	if environment != "development" && environment != "test" && environment != "production" {
		return credentialcrypto.ErrUnavailable
	}
	p, err := credentialcrypto.NewLocalFileKeyProvider(path)
	if err != nil {
		return credentialcrypto.ErrUnavailable
	}
	id := "local-" + environment
	s := &credentials.Store{DB: db, Environment: environment, ProviderID: id, Provider: p}
	if err := s.MigrateSchema(); err != nil {
		return credentialcrypto.ErrUnavailable
	}
	SetChannelCredentialResolver(&credentials.Resolver{Environment: environment, Repository: s, Providers: map[string]credentialcrypto.KeyProvider{id: p}, Audit: s})
	return nil
}

func SetChannelCredentialResolver(r *credentials.Resolver) *credentials.Resolver {
	return channelCredentialResolver.Swap(r)
}

func ConfiguredCredentialStore() *credentials.Store {
	r := channelCredentialResolver.Load()
	if r == nil {
		return nil
	}
	s, _ := r.Repository.(*credentials.Store)
	return s
}

// The channel editor serializes these defaults even when no options are enabled.
// Keep the two objects separate: future or misplaced fields require review.
var bailianSettingDefaults = map[string]string{
	"force_format":                "false",
	"thinking_to_content":         "false",
	"proxy":                       `""`,
	"pass_through_body_enabled":   "false",
	"responses_websocket_enabled": "false",
	"system_prompt":               `""`,
	"system_prompt_override":      "false",
}

var bailianOtherDefaults = map[string]string{
	"disable_task_polling_sleep":                 "false",
	"upstream_model_update_check_enabled":        "false",
	"upstream_model_update_auto_sync_enabled":    "false",
	"upstream_model_update_ignored_models":       "[]",
	"upstream_model_update_last_detected_models": "[]",
	"upstream_model_update_last_check_time":      "0",
}

func matchesBailianDefaults(raw string, defaults map[string]string) bool {
	if raw == "" {
		return true
	}
	if !gjson.Valid(raw) {
		return false
	}
	obj := gjson.Parse(raw)
	if !obj.IsObject() {
		return false
	}
	// Inspect every occurrence before any decoder can merge duplicate keys.
	seen := make(map[string]bool, len(defaults))
	valid := true
	obj.ForEach(func(key, value gjson.Result) bool {
		name := key.String()
		expected, known := defaults[name]
		if !known || seen[name] || value.Raw != expected {
			valid = false
			return false
		}
		seen[name] = true
		return true
	})
	return valid
}

func hasDefaultBailianOptions(ch *model.Channel) bool {
	if ch.Other != "" || !matchesBailianDefaults(ch.OtherSettings, bailianOtherDefaults) {
		return false
	}
	for _, override := range []*string{ch.ParamOverride, ch.HeaderOverride, ch.ModelMapping} {
		if override != nil && *override != "" {
			return false
		}
	}
	return ch.Setting == nil || matchesBailianDefaults(*ch.Setting, bailianSettingDefaults)
}

// acquireChannelForRequest is private: plaintext is only exposed together with
// a request-lifetime lease through BindChannelCredentialRequest.
func acquireChannelForRequest(ctx context.Context, ch *model.Channel, userID int) (*model.Channel, *credentials.Lease, error) {
	if ch == nil {
		return nil, nil, credentialcrypto.ErrUnavailable
	}
	if ch.CredentialRef == "" {
		return ch, nil, nil
	}
	if ch.Type == constant.ChannelTypeOpenAI && !credentials.OpenAIManagedConfiguration(*ch) {
		return nil, nil, credentialcrypto.ErrUnavailable
	}
	if ch.Type != constant.ChannelTypeOpenAI && (ch.Type != constant.ChannelTypeAli || !hasDefaultBailianOptions(ch)) {
		return nil, nil, credentialcrypto.ErrUnavailable
	}
	r := channelCredentialResolver.Load()
	if r == nil || userID <= 0 {
		return nil, nil, credentialcrypto.ErrUnavailable
	}
	if ch.Type == constant.ChannelTypeOpenAI {
		if store := ConfiguredCredentialStore(); store != nil {
			head, err := store.Metadata(ctx, credentials.Principal{TenantID: "default", UserID: strconv.Itoa(userID), PlatformOperator: true}, ch.CredentialRef)
			if err != nil || head.Provider == "bailian" {
				return nil, nil, credentialcrypto.ErrUnavailable
			}
		}
	}
	// Managed Bailian credentials are limited to approved models and official
	// Beijing endpoints; no user-controlled redirect target is accepted.
	if ch.Type == constant.ChannelTypeAli {
		if ch.BaseURL == nil || !ValidateBailianBaseURL(*ch.BaseURL) || !BailianModelAllowed(ch.Models) || ch.ChannelInfo.IsMultiKey || common.TLSInsecureSkipVerify || common.DebugEnabled {
			return nil, nil, credentialcrypto.ErrUnavailable
		}
		store := ConfiguredCredentialStore()
		if store == nil {
			return nil, nil, credentialcrypto.ErrUnavailable
		}
		head, err := store.Metadata(ctx, credentials.Principal{TenantID: "default", UserID: strconv.Itoa(userID), PlatformOperator: true}, ch.CredentialRef)
		if err != nil || head.Provider != "bailian" || head.CredentialType != "api_key" {
			return nil, nil, credentialcrypto.ErrUnavailable
		}
	}
	copy := *ch
	copy.Key, copy.Keys = "", nil
	lease, err := r.AcquireCurrent(ctx, credentials.Principal{TenantID: "default", UserID: strconv.Itoa(userID), PlatformOperator: true}, ch.CredentialRef, "relay", func(secret []byte) error { copy.Key = string(secret); return nil })
	if err != nil {
		return nil, nil, credentialcrypto.ErrUnavailable
	}
	return &copy, lease, nil
}

type channelRequestLease struct {
	lease         *credentials.Lease
	parent        context.Context
	reference     string
	channelID     int
	origin        string
	modelName     string
	authorization [sha256.Size]byte
}

const channelRequestLeaseKey = "supplier_credential_request_lease"

// The operator mounts a read-only directory and atomically replaces the file.
// Each line pins one channel ID, credential metadata ID (never a key), and
// exact HTTPS origin. Reload before acquiring a lease and again before sending:
// approving B never authorizes changing A's destination to B.
var responsesOrigin = regexp.MustCompile(`^https://(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
var responsesCredentialID = regexp.MustCompile(`^[0-9a-f]{32}$`)

func approvedResponsesBinding(ch *model.Channel) bool {
	return approvedResponsesTarget(ch, false)
}

// A create-form preview uses only the operator-supplied key; it never resolves
// an existing binding by origin alone. Saved credentials always require an exact match.
func approvedResponsesTarget(ch *model.Channel, preview bool) bool {
	single := os.Getenv("MANAGED_RESPONSES_ORIGIN")
	path, configured := os.LookupEnv("MANAGED_RESPONSES_BINDINGS_FILE")
	if !configured {
		return responsesOrigin.MatchString(single) && single == ch.GetBaseURL()
	}
	if single != "" || !filepath.IsAbs(path) {
		return false
	}
	const maxSize = 64 << 10
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxSize {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxSize+1))
	if err != nil || len(data) > maxSize {
		return false
	}
	ids, refs := make(map[int]bool), make(map[string]bool)
	matched := false
	for line := range strings.SplitSeq(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if len(fields) != 3 {
			return false
		}
		id, err := strconv.Atoi(fields[0])
		ref, origin := fields[1], fields[2]
		if err != nil || id <= 0 || strconv.Itoa(id) != fields[0] || ids[id] || refs[ref] {
			return false
		}
		if !responsesCredentialID.MatchString(ref) || !responsesOrigin.MatchString(origin) {
			return false
		}
		ids[id], refs[ref] = true, true
		if origin == ch.GetBaseURL() && (preview || (id == ch.Id && ref == ch.CredentialRef)) {
			matched = true
		}
	}
	return matched
}

// ManagedResponsesChannel requires an independently approved HTTPS origin.
// Absent configuration leaves this path closed, including for existing pilots.
func ManagedResponsesChannel(ch *model.Channel) bool {
	if ch == nil || ch.CredentialRef == "" || ch.Key != "" || ch.ChannelInfo.IsMultiKey || !credentials.OpenAIManagedConfiguration(*ch) {
		return false
	}
	for name := range strings.SplitSeq(ch.Models, ",") {
		if !model.ValidResponsesModelID(name) {
			return false
		}
	}
	return ch.BaseURL != nil && *ch.BaseURL != "" && ch.GetModelMapping() == "" &&
		ch.Group != "" && ch.Group != "auto" && !strings.Contains(ch.Group, ",") && approvedResponsesBinding(ch)
}

// Revoking an origin must not turn a commercial supplier into an unbudgeted
// Chat or playground channel. Keep the original OpenAI pilot separate.
func managedSupplierRequiresResponses(ch *model.Channel) bool {
	return ch.Type == constant.ChannelTypeOpenAI && ch.CredentialRef != "" &&
		strings.HasPrefix(strings.ToLower(ch.GetBaseURL()), "https://") && ch.GetBaseURL() != "https://api.openai.com"
}

// BindChannelCredentialRequest is the runtime entry point. Retries first release
// the previous lease and restore its parent context; they never reuse plaintext.
func BindChannelCredentialRequest(c *gin.Context, ch *model.Channel, userID int) (*model.Channel, error) {
	ReleaseChannelCredentialRequest(c)
	if c.Request == nil || ch == nil {
		return nil, credentialcrypto.ErrUnavailable
	}
	switch c.Request.URL.Path {
	case "/v1/chat/completions", "/pg/chat/completions":
		if managedSupplierRequiresResponses(ch) {
			return nil, credentialcrypto.ErrUnavailable
		}
	case "/v1/responses":
		if c.Request.Method != http.MethodPost || !ManagedResponsesChannel(ch) || !ch.UpstreamBudgetEnabled || model.DB == nil {
			return nil, credentialcrypto.ErrUnavailable
		}
		name := c.GetString("original_model")
		var policy model.UpstreamBudget
		if !slices.Contains(ch.GetModels(), name) || model.DB.WithContext(c.Request.Context()).First(&policy, "channel_id = ?", ch.Id).Error != nil || !policy.CanFundResponse(name) {
			return nil, credentialcrypto.ErrUnavailable
		}
	default:
		return nil, credentialcrypto.ErrUnavailable
	}
	parent := c.Request.Context()
	copy, lease, err := acquireChannelForRequest(parent, ch, userID)
	if err != nil {
		return nil, err
	}
	if lease != nil {
		if ch.Type == constant.ChannelTypeAli {
			c.Set("bailian_pilot_no_retry", true)
			c.Set("bailian_managed_channel", true)
		}
		binding := channelRequestLease{lease: lease, parent: parent, reference: ch.CredentialRef}
		if c.Request.URL.Path == "/v1/responses" {
			binding.channelID, binding.origin, binding.modelName = ch.Id, ch.GetBaseURL(), c.GetString("original_model")
			binding.authorization = sha256.Sum256([]byte("Bearer " + copy.Key))
		}
		c.Set(channelRequestLeaseKey, binding)
		c.Request = c.Request.WithContext(lease.Context())
	}
	return copy, nil
}

func ReleaseChannelCredentialRequest(c *gin.Context) {
	value, ok := c.Get(channelRequestLeaseKey)
	state, valid := value.(channelRequestLease)
	if !ok || !valid {
		return
	}
	state.lease.Release()
	if c.Request != nil {
		c.Request = c.Request.WithContext(state.parent)
	}
	c.Set(channelRequestLeaseKey, nil)
	c.Set(string(constant.ContextKeyChannelKey), "")
}

func WithConfiguredCredentialContext(ctx context.Context, actor credentials.Principal, id string, version uint64, use func(context.Context, []byte) error) error {
	r := channelCredentialResolver.Load()
	if r == nil {
		return credentialcrypto.ErrUnavailable
	}
	return r.WithCredentialContext(ctx, actor, id, version, "relay", use)
}
