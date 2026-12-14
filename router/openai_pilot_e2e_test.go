// Copyright (c) QuantumNous and contributors.
package router

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	urlpkg "net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/credentialcrypto"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/service/authz"
	"github.com/QuantumNous/new-api/service/credentials"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/bytedance/gopkg/util/gopool"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOpenAIPilotAuthenticatedSettlement(t *testing.T)  { testPilotAuthenticatedSettlement(t, false) }
func TestBailianPilotAuthenticatedSettlement(t *testing.T) { testPilotAuthenticatedSettlement(t, true) }

type pilotTransport func(*http.Request) (*http.Response, error)

func (f pilotTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type syntheticBudgetKeyProvider struct {
	key []byte
}

func newSyntheticBudgetKeyProvider() (*syntheticBudgetKeyProvider, error) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		clear(key)
		return nil, credentialcrypto.ErrUnavailable
	}
	return &syntheticBudgetKeyProvider{key: key}, nil
}

func (p *syntheticBudgetKeyProvider) EncryptDEK(ctx context.Context, dek, aad []byte) (credentialcrypto.WrappedDEK, error) {
	if err := ctx.Err(); err != nil {
		return credentialcrypto.WrappedDEK{}, credentialcrypto.ErrUnavailable
	}
	block, err := aes.NewCipher(p.key)
	if err != nil {
		return credentialcrypto.WrappedDEK{}, credentialcrypto.ErrUnavailable
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return credentialcrypto.WrappedDEK{}, credentialcrypto.ErrUnavailable
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return credentialcrypto.WrappedDEK{}, credentialcrypto.ErrUnavailable
	}
	return credentialcrypto.WrappedDEK{KeyVersion: "synthetic-v1", Nonce: nonce, Ciphertext: gcm.Seal(nil, nonce, dek, aad)}, nil
}

func (p *syntheticBudgetKeyProvider) DecryptDEK(ctx context.Context, wrapped credentialcrypto.WrappedDEK, aad []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil || wrapped.KeyVersion != "synthetic-v1" {
		return nil, credentialcrypto.ErrUnavailable
	}
	block, err := aes.NewCipher(p.key)
	if err != nil {
		return nil, credentialcrypto.ErrUnavailable
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, credentialcrypto.ErrUnavailable
	}
	return gcm.Open(nil, wrapped.Nonce, wrapped.Ciphertext, aad)
}

func (p *syntheticBudgetKeyProvider) RotateKEK(context.Context) (string, error) {
	return "synthetic-v1", credentialcrypto.ErrUnavailable
}

func (p *syntheticBudgetKeyProvider) RewrapDEK(ctx context.Context, wrapped credentialcrypto.WrappedDEK, aad []byte) (credentialcrypto.WrappedDEK, error) {
	dek, err := p.DecryptDEK(ctx, wrapped, aad)
	if err != nil {
		return credentialcrypto.WrappedDEK{}, credentialcrypto.ErrUnavailable
	}
	defer clear(dek)
	return p.EncryptDEK(ctx, dek, aad)
}

func (p *syntheticBudgetKeyProvider) GetKeyVersion(ctx context.Context) (string, error) {
	if ctx.Err() != nil {
		return "", credentialcrypto.ErrUnavailable
	}
	return "synthetic-v1", nil
}
func testPilotAuthenticatedSettlement(t *testing.T, bailian bool) {
	require.NoError(t, i18n.Init())
	scenarios := []string{"ordinary", "replaced", "stream", "retry", "failure", "timeout", "interrupted", "insufficient", "invalid_token", "disabled", "revoked", "concurrent"}
	if !bailian {
		scenarios = append(scenarios, "legacy_failure", "legacy_http_failure")
	}
	for _, scenario := range scenarios {
		t.Run(scenario, func(t *testing.T) {
			legacyFailure := scenario == "legacy_failure" || scenario == "legacy_http_failure"
			oldDB, oldLog := model.DB, model.LOG_DB
			t.Cleanup(func() { model.DB, model.LOG_DB = oldDB, oldLog })
			setupRelayRouterTestDB(t)
			// All request producers below finish before this deferred barrier.
			// gopool v0.1.3 decrements WorkerCount only after the task callback
			// returns and its queue is empty. Drain before t.Cleanup restores
			// RedisEnabled/DB/config that asynchronous metrics and refunds read.
			defer func() {
				require.Eventually(t, func() bool { return gopool.WorkerCount() == 0 }, 5*time.Second, time.Millisecond, "asynchronous relay work did not drain before fixture cleanup")
			}()
			require.NoError(t, model.DB.AutoMigrate(&model.Channel{}, &model.Log{}, &model.Option{}, &model.UserSubscription{}, &model.SubscriptionPlan{}, &model.SubscriptionPreConsumeRecord{}))
			cache, batch, consume := common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled
			retry, timeout, count, streamTimeout := common.RetryTimes, common.RelayTimeout, constant.CountToken, constant.StreamingTimeout
			common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled = false, false, true
			common.RetryTimes, common.RelayTimeout, constant.CountToken, constant.StreamingTimeout = 1, 1, false, 1
			errorLogs := constant.ErrorLogEnabled
			constant.ErrorLogEnabled = true
			t.Cleanup(func() { constant.ErrorLogEnabled = errorLogs })
			t.Cleanup(func() {
				common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled = cache, batch, consume
				common.RetryTimes, common.RelayTimeout, constant.CountToken, constant.StreamingTimeout = retry, timeout, count, streamTimeout
				service.InitHttpClient()
			})
			service.InitHttpClient()
			prices := ratio_setting.ModelPrice2JSONString()
			require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"qwen3.7-flash-2026-07-15":0.002}`))
			t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(prices)) })
			initial := 1000000
			if scenario == "insufficient" {
				initial = 0
			}
			user := model.User{Username: "qwen3.7-flash-2026-07-15", Role: common.RoleCommonUser, Status: common.UserStatusEnabled, Group: "default", Quota: initial}
			require.NoError(t, model.DB.Create(&user).Error)
			token := model.Token{UserId: user.Id, Key: "syntheticpilotclient", Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: 1000000}
			require.NoError(t, model.DB.Create(&token).Error)
			expectedKey := "syntheticpilotsupplier"
			if scenario == "replaced" {
				expectedKey = "syntheticreplacedsupplier"
			}
			errorType := "server_error"
			if legacyFailure {
				errorType += "_" + expectedKey
			}
			failurePayload, err := common.Marshal(map[string]any{"error": map[string]any{
				"type": errorType, "message": "synthetic failure echo " + expectedKey,
				"param": expectedKey, "code": "synthetic_echo_" + expectedKey,
				"metadata": map[string]any{"echo": expectedKey},
			}})
			require.NoError(t, err)
			var calls atomic.Int32
			release := make(chan struct{})
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				n := calls.Add(1)
				if r.Header.Get("Authorization") != "Bearer "+expectedKey {
					w.WriteHeader(401)
					return
				}
				if scenario == "timeout" {
					select {
					case <-r.Context().Done():
					case <-release:
					}
					return
				}
				if scenario == "failure" || legacyFailure || (scenario == "retry" && n == 1) {
					if scenario != "legacy_failure" {
						w.WriteHeader(500)
					}
					_, _ = w.Write(failurePayload)
					return
				}
				if scenario == "stream" || scenario == "interrupted" {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "data: {\"id\":\"mock\",\"model\":\"qwen3.7-flash-2026-07-15\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"}}]}\n\n")
					if scenario == "interrupted" {
						w.(http.Flusher).Flush()
						select {
						case <-r.Context().Done():
						case <-release:
						}
						return
					}
					_, _ = io.WriteString(w, "data: {\"id\":\"mock\",\"model\":\"qwen3.7-flash-2026-07-15\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":11,\"completion_tokens\":3,\"total_tokens\":14}}\n\ndata: [DONE]\n\n")
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"id":"mock","model":"qwen3.7-flash-2026-07-15","choices":[{"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":11,"completion_tokens":3,"total_tokens":14}}`)
			}))
			defer upstream.Close()
			defer close(release)
			upstreamURL := upstream.URL
			url := upstreamURL
			dir := filepath.Join(t.TempDir(), "keys")
			require.NoError(t, credentialcrypto.InitializeLocalDirectory(dir))
			path := filepath.Join(dir, "ring")
			require.NoError(t, credentialcrypto.InitializeLocalFile(path))
			provider, err := credentialcrypto.NewLocalFileKeyProvider(path)
			require.NoError(t, err)
			store := &credentials.Store{DB: model.DB, Environment: "test", ProviderID: "local-test", Provider: provider}
			require.NoError(t, store.MigrateSchema())
			owner := credentials.Principal{TenantID: "default", UserID: "synthetic-admin", PlatformOperator: true}
			supplier := "openai"
			if bailian {
				supplier = "bailian"
			}
			head, err := store.Create(context.Background(), owner, true, supplier, "api_key", "relay", []byte("syntheticpilotsupplier"))
			require.NoError(t, err)
			previous := service.SetChannelCredentialResolver(&credentials.Resolver{Environment: "test", Repository: store, Providers: map[string]credentialcrypto.KeyProvider{"local-test": provider}, Audit: store})
			t.Cleanup(func() { service.SetChannelCredentialResolver(previous) })
			channel := model.Channel{Type: constant.ChannelTypeOpenAI, CredentialRef: head.ID, Name: "pilot", Status: common.ChannelStatusEnabled, BaseURL: &url, Models: "qwen3.7-flash-2026-07-15", Group: "default"}
			if legacyFailure {
				// Exercise the legacy plaintext path without a managed request lease.
				channel.CredentialRef, channel.Key = "", expectedKey
			}
			if bailian {
				channel.Type = constant.ChannelTypeAli
				official := "https://dashscope.aliyuncs.com"
				channel.BaseURL = &official
				target, err := urlpkg.Parse(upstreamURL)
				require.NoError(t, err)
				client := service.GetHttpClient()
				transport := client.Transport
				client.Transport = pilotTransport(func(req *http.Request) (*http.Response, error) {
					if req.URL.String() != "https://dashscope.aliyuncs.com/compatible-mode/v1/chat/completions" {
						return nil, errors.New("unexpected synthetic upstream destination")
					}
					copied := req.Clone(req.Context())
					address := *req.URL
					address.Scheme, address.Host = target.Scheme, target.Host
					copied.URL = &address
					return transport.RoundTrip(copied)
				})
			}
			require.NoError(t, model.DB.Create(&channel).Error)
			require.NoError(t, model.DB.Create(&model.Ability{Group: "default", Model: "qwen3.7-flash-2026-07-15", ChannelId: channel.Id, Enabled: true}).Error)
			if scenario == "disabled" {
				_, err := model.SetChannelOverallStatus([]int{channel.Id}, common.ChannelStatusManuallyDisabled, "test")
				require.NoError(t, err)
			}
			if scenario == "replaced" {
				_, err := store.Replace(context.Background(), owner, head.ID, 1, []byte(expectedKey))
				require.NoError(t, err)
			}
			if scenario == "revoked" {
				require.NoError(t, store.SetStatus(context.Background(), owner, head.ID, 1, "revoked"))
			}
			engine := gin.New()
			engine.Use(middleware.RequestId())
			SetRelayRouter(engine)
			stream := scenario == "stream" || scenario == "interrupted"
			body := `{"model":"qwen3.7-flash-2026-07-15","messages":[{"role":"user","content":"hi"}],"max_tokens":16}`
			if stream {
				body = strings.TrimSuffix(body, "}") + `,"stream":true,"stream_options":{"include_usage":true}}`
			}
			r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Authorization", "Bearer syntheticpilotclient")
			if scenario == "invalid_token" {
				r.Header.Set("Authorization", "Bearer invalid")
			}
			w := httptest.NewRecorder()
			if scenario == "concurrent" {
				responses := make(chan *httptest.ResponseRecorder, 4)
				requestCtx, cancelRequests := context.WithCancel(context.Background())
				pending := 4
				defer func() {
					cancelRequests()
					deadline := time.NewTimer(5 * time.Second)
					defer deadline.Stop()
					for pending > 0 {
						select {
						case <-responses:
							pending--
						case <-deadline.C:
							t.Error("concurrent request producers did not finish before fixture cleanup")
							return
						}
					}
				}()
				for range 4 {
					go func() {
						req := httptest.NewRequestWithContext(requestCtx, http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
						req.Header = r.Header.Clone()
						rec := httptest.NewRecorder()
						engine.ServeHTTP(rec, req)
						responses <- rec
					}()
				}
				for range 4 {
					select {
					case rec := <-responses:
						pending--
						if bailian {
							require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
						} else {
							require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
						}
						w = rec
					case <-time.After(5 * time.Second):
						t.Fatal("concurrent request did not finish")
					}
				}
			} else {
				engine.ServeHTTP(w, r)
			}
			if bailian || scenario == "failure" || legacyFailure || scenario == "timeout" {
				require.Eventually(t, func() bool {
					var u model.User
					var tok model.Token
					return model.DB.First(&u, user.Id).Error == nil && model.DB.First(&tok, token.Id).Error == nil && u.Quota == initial && tok.RemainQuota == 1000000
				}, 3*time.Second, 10*time.Millisecond, "wait for production asynchronous refund")
			}
			var after model.User
			require.NoError(t, model.DB.First(&after, user.Id).Error)
			var logs []model.Log
			require.NoError(t, model.LOG_DB.Where("type = ?", model.LogTypeConsume).Find(&logs).Error)
			var afterToken model.Token
			require.NoError(t, model.DB.First(&afterToken, token.Id).Error)
			charged := 0
			for _, log := range logs {
				charged += log.Quota
				require.NotEmpty(t, log.RequestId)
				require.NotContains(t, log.Other+log.Content, "syntheticpilotsupplier")
				require.NotContains(t, log.Other+log.Content, expectedKey)
				require.NotContains(t, log.Other+log.Content, "syntheticpilotclient")
			}
			require.Equal(t, charged, initial-after.Quota, w.Body.String())
			require.Equal(t, charged, 1000000-afterToken.RemainQuota)
			if bailian {
				// The managed pilot is now closed until supplier cost admission is
				// supported. Exercise every real HTTP scenario, including parallel
				// and SSE requests, with no dispatch and no retained user charge.
				require.GreaterOrEqual(t, w.Code, http.StatusBadRequest, w.Body.String())
				require.Zero(t, calls.Load())
				require.Empty(t, logs)
				require.Zero(t, charged)
				assert.NotContains(t, w.Body.String(), "syntheticpilotsupplier")
				assert.NotContains(t, w.Body.String(), expectedKey)
				if scenario == "ordinary" || scenario == "stream" || scenario == "concurrent" || scenario == "replaced" {
					require.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
				}
				return
			}
			expectedRequests := 1
			if scenario == "concurrent" {
				expectedRequests = 4
				require.Equal(t, int32(4), calls.Load())
				require.Len(t, logs, 4)
			}
			require.LessOrEqual(t, len(logs), expectedRequests, "retries and stream termination must not settle twice")
			if legacyFailure {
				require.Positive(t, calls.Load(), "the synthetic upstream must actually receive the request")
				require.Contains(t, w.Body.String(), "synthetic failure echo", "retain the diagnostic message")
				var errorLogs []model.Log
				require.NoError(t, model.LOG_DB.Where("type = ?", model.LogTypeError).Find(&errorLogs).Error)
				require.NotEmpty(t, errorLogs)
				for _, entry := range errorLogs {
					assert.NotContains(t, entry.Content+entry.Other, expectedKey)
				}
			}
			assert.NotContains(t, w.Body.String(), "syntheticpilotsupplier")
			assert.NotContains(t, w.Body.String(), expectedKey)
			if scenario == "ordinary" || scenario == "replaced" || scenario == "stream" || (scenario == "retry" && !bailian) {
				require.Equal(t, 200, w.Code, w.Body.String())
				require.Len(t, logs, 1)
				require.Positive(t, charged)
				require.Equal(t, 11, logs[0].PromptTokens)
				require.Equal(t, 3, logs[0].CompletionTokens)
				require.Equal(t, channel.Id, logs[0].ChannelId)
				require.Contains(t, w.Body.String(), "hello")
			} else if scenario == "legacy_failure" {
				require.Equal(t, http.StatusOK, w.Code, "preserve the existing upstream status contract")
				require.Contains(t, w.Body.String(), `"error"`)
				require.Zero(t, charged)
			} else if scenario != "interrupted" && scenario != "concurrent" {
				require.GreaterOrEqual(t, w.Code, 400, w.Body.String())
				require.Zero(t, charged)
			}
			if scenario == "invalid_token" || scenario == "insufficient" || scenario == "disabled" || scenario == "revoked" {
				require.Zero(t, calls.Load())
			}
			if scenario == "retry" {
				if bailian {
					require.Equal(t, int32(1), calls.Load())
				} else {
					require.Equal(t, int32(2), calls.Load())
				}
			}
			if scenario == "interrupted" {
				require.Equal(t, int32(1), calls.Load(), "never replay a stream after output")
				require.Len(t, logs, 1)
				require.Contains(t, logs[0].Other, `"status":"error"`)
			}

		})
	}
}

// Default JSON emitted by the channel editor for a Bailian channel.
const bailianFormSetting = `{"force_format":false,"thinking_to_content":false,"proxy":"","pass_through_body_enabled":false,"responses_websocket_enabled":false,"system_prompt":"","system_prompt_override":false}`
const bailianFormSettings = `{"disable_task_polling_sleep":false,"upstream_model_update_check_enabled":false,"upstream_model_update_auto_sync_enabled":false,"upstream_model_update_ignored_models":[],"upstream_model_update_last_detected_models":[],"upstream_model_update_last_check_time":0}`

func TestManagedBailianAuthenticatedBudgetSettlement(t *testing.T) {
	testManagedBailianAuthenticatedBudgetSettlement(t, "", 1000, 0, 0, 7)
}

func TestManagedBailianCacheWriteAuthenticatedSettlement(t *testing.T) {
	// Independent fixture rates: retail normal/read/write/output = 2/1/6/4
	// quota per token; synthetic supplier cost = 1/0.5/4/2 micros per token.
	// With 11 input and 3 output, ordinary usage is 34 quota / 17 micros;
	// with 2 read and 3 written, 6 input are ordinary and costs are
	// 6*2+2*1+3*6+3*4 = 44 quota and 6+1+12+6 = 25 micros.
	for _, tc := range []struct {
		name, details            string
		quota, read, write, cost int
	}{
		{"ordinary", `{}`, 34, 0, 0, 17},
		{"cache_read", `{"cached_tokens":2}`, 32, 2, 0, 16},
		{"cache_write", `{"cached_tokens":2,"cache_creation_input_tokens":3}`, 44, 2, 3, 25},
		{"alias_deduplication", `{"cached_tokens":2,"cache_creation_input_tokens":3,"cache_write_tokens":3}`, 44, 2, 3, 25},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testManagedBailianAuthenticatedBudgetSettlement(t, tc.details, tc.quota, tc.read, tc.write, tc.cost)
		})
	}
}

func testManagedBailianAuthenticatedBudgetSettlement(t *testing.T, details string, wantQuota, wantRead, wantWrite, wantSyntheticCost int) {
	oldDB, oldLog := model.DB, model.LOG_DB
	t.Cleanup(func() { model.DB, model.LOG_DB = oldDB, oldLog })
	setupRelayRouterTestDB(t)
	require.NoError(t, i18n.Init())
	require.NoError(t, model.DB.AutoMigrate(&model.Channel{}, &model.Log{}, &model.Option{}, &model.UserSession{}, &model.UserAccessToken{}, &model.AuditLog{}, &model.CasbinRule{}, &model.AuthzRole{}, &model.UpstreamBudget{}, &model.UpstreamCostReservation{}, &model.SupplierCostStatement{}, &model.Ability{}, &model.Token{}, &model.User{}, &model.UserSubscription{}, &model.SubscriptionPlan{}, &model.SubscriptionPreConsumeRecord{}))
	require.NoError(t, authz.Init(model.DB))

	master, sessionSecret := common.IsMasterNode, common.SessionSecret
	common.IsMasterNode, common.SessionSecret = true, "synthetic-bailian-budget-session"
	t.Cleanup(func() { common.IsMasterNode, common.SessionSecret = master, sessionSecret })
	register, passwordRegister, passwordLogin := common.RegisterEnabled, common.PasswordRegisterEnabled, common.PasswordLoginEnabled
	memory, batch, consume, retries, relayTimeout := common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled, common.RetryTimes, common.RelayTimeout
	common.RegisterEnabled, common.PasswordRegisterEnabled, common.PasswordLoginEnabled = false, false, false
	common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled, common.RetryTimes, common.RelayTimeout = false, false, true, 3, 1
	t.Cleanup(func() {
		common.RegisterEnabled, common.PasswordRegisterEnabled, common.PasswordLoginEnabled = register, passwordRegister, passwordLogin
		common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled, common.RetryTimes, common.RelayTimeout = memory, batch, consume, retries, relayTimeout
		service.InitHttpClient()
	})
	defer func() {
		require.Eventually(t, func() bool { return gopool.WorkerCount() == 0 }, 5*time.Second, time.Millisecond, "asynchronous relay work did not drain")
	}()

	baseURL := "https://ws-abcdefghijklmnop.cn-beijing.maas.aliyuncs.com/compatible-mode/v1"
	if details == "" {
		t.Setenv("BAILIAN_BASE_URL", "https://dashscope.aliyuncs.com")
	} else {
		t.Setenv("BAILIAN_BASE_URL", baseURL)
	}
	t.Setenv("BAILIAN_ALLOWED_MODELS", "qwen4-max")
	previousPrices := ratio_setting.ModelPrice2JSONString()
	t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(previousPrices)) })
	if details == "" {
		require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"qwen4-max":0.002}`))
	} else {
		for _, fixture := range []struct {
			before, value string
			update        func(string) error
		}{
			{ratio_setting.ModelPrice2JSONString(), `{}`, ratio_setting.UpdateModelPriceByJSONString},
			{ratio_setting.ModelRatio2JSONString(), `{"qwen4-max":2}`, ratio_setting.UpdateModelRatioByJSONString},
			{ratio_setting.CacheRatio2JSONString(), `{"qwen4-max":0.5}`, ratio_setting.UpdateCacheRatioByJSONString},
			{ratio_setting.CreateCacheRatio2JSONString(), `{"qwen4-max":3}`, ratio_setting.UpdateCreateCacheRatioByJSONString},
			{ratio_setting.CompletionRatio2JSONString(), `{"qwen4-max":2}`, ratio_setting.UpdateCompletionRatioByJSONString},
		} {
			t.Cleanup(func() { require.NoError(t, fixture.update(fixture.before)) })
			require.NoError(t, fixture.update(fixture.value))
		}
	}
	previousGroups := ratio_setting.GroupRatio2JSONString()
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1,"vip":1,"svip":1,"bailian-pilot":1}`))
	t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(previousGroups)) })

	provider, err := newSyntheticBudgetKeyProvider()
	require.NoError(t, err)
	t.Cleanup(func() { clear(provider.key) })
	store := &credentials.Store{DB: model.DB, Environment: "test", ProviderID: "local-test", Provider: provider}
	require.NoError(t, store.MigrateSchema())
	previousResolver := service.SetChannelCredentialResolver(&credentials.Resolver{Environment: "test", Repository: store, Providers: map[string]credentialcrypto.KeyProvider{"local-test": provider}, Audit: store})
	t.Cleanup(func() { service.SetChannelCredentialResolver(previousResolver) })

	admin := model.User{Username: "synthetic-bailian-admin", Role: common.RoleRootUser, Status: common.UserStatusEnabled, Group: "default", AffCode: "synthetic-bailian-admin"}
	require.NoError(t, model.DB.Create(&admin).Error)
	adminSession, err := service.CreateLoginSession(admin.Id, "synthetic", "127.0.0.1", "synthetic-test")
	require.NoError(t, err)
	user := model.User{Username: "synthetic-bailian-user", Role: common.RoleCommonUser, Status: common.UserStatusEnabled, Group: "bailian-pilot", Quota: 1000000, AffCode: "synthetic-bailian-user"}
	require.NoError(t, model.DB.Create(&user).Error)
	userSession, err := service.CreateLoginSession(user.Id, "synthetic", "127.0.0.1", "synthetic-test")
	require.NoError(t, err)

	engine := gin.New()
	engine.Use(middleware.RequestId())
	SetApiRouter(engine)
	SetRelayRouter(engine)
	api := func(method, path, bearer string, payload any) *httptest.ResponseRecorder {
		body, marshalErr := common.Marshal(payload)
		require.NoError(t, marshalErr)
		req := httptest.NewRequest(method, path, strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		return rec
	}

	createdToken := api(http.MethodPost, "/api/token/", userSession.AccessToken, map[string]any{"name": "synthetic-bailian-client", "remain_quota": 1000000, "expired_time": -1, "group": "bailian-pilot", "model_limits_enabled": true, "model_limits": "qwen4-max"})
	require.Equal(t, http.StatusOK, createdToken.Code, createdToken.Body.String())
	var token model.Token
	require.NoError(t, model.DB.Where("user_id = ?", user.Id).First(&token).Error)
	generatedKey := api(http.MethodPost, fmt.Sprintf("/api/token/%d/key", token.Id), userSession.AccessToken, map[string]any{})
	require.Equal(t, http.StatusOK, generatedKey.Code, generatedKey.Body.String())
	var generatedKeyResponse struct {
		Success bool           `json:"success"`
		Data    map[string]any `json:"data"`
	}
	require.NoError(t, common.Unmarshal(generatedKey.Body.Bytes(), &generatedKeyResponse))
	require.True(t, generatedKeyResponse.Success)
	clientKey, ok := generatedKeyResponse.Data["key"].(string)
	require.True(t, ok)
	require.NotEmpty(t, clientKey)

	prepare := api(http.MethodPost, "/api/channel/bailian-integration", adminSession.AccessToken, map[string]any{"name": "synthetic-bailian", "model": "qwen4-max", "key": "synthetic-bailian-upstream-key"})
	require.Equal(t, http.StatusOK, prepare.Code, prepare.Body.String())
	var prepared struct {
		Data struct {
			ID int `json:"id"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(prepare.Body.Bytes(), &prepared))
	channelID := prepared.Data.ID
	require.Positive(t, channelID)
	var channelRow model.Channel
	require.NoError(t, model.DB.First(&channelRow, channelID).Error)
	require.Equal(t, "", channelRow.Key)
	require.NotEmpty(t, channelRow.CredentialRef)
	require.Equal(t, common.ChannelStatusManuallyDisabled, channelRow.Status)
	var encryptedCredential credentials.StoredVersion
	require.NoError(t, model.DB.First(&encryptedCredential, "credential_id = ? AND version = ?", channelRow.CredentialRef, 1).Error)
	require.NotEmpty(t, encryptedCredential.Envelope)
	require.NotContains(t, encryptedCredential.Envelope, "synthetic-bailian-upstream-key")

	if details == "" {
		other := model.Channel{Name: "synthetic-other", Type: constant.ChannelTypeAli, Status: common.ChannelStatusManuallyDisabled}
		require.NoError(t, model.DB.Create(&other).Error)
		var before model.Channel
		require.NoError(t, model.DB.First(&before, other.Id).Error)
		edit := api(http.MethodPut, "/api/channel/", adminSession.AccessToken, map[string]any{
			"id": channelID, "type": constant.ChannelTypeAli, "name": channelRow.Name,
			"models": "qwen4-max", "group": "bailian-pilot", "base_url": baseURL,
			"setting": bailianFormSetting, "settings": bailianFormSettings,
			"param_override": "", "header_override": "", "model_mapping": "", "other": "",
		})
		require.Equal(t, http.StatusOK, edit.Code)
		require.Contains(t, edit.Body.String(), `"success":true`)
		var saved, after model.Channel
		require.NoError(t, model.DB.First(&saved, channelID).Error)
		require.NoError(t, model.DB.First(&after, other.Id).Error)
		require.Equal(t, before, after)
		require.Equal(t, channelRow.CredentialRef, saved.CredentialRef)
		require.Equal(t, common.ChannelStatusManuallyDisabled, saved.Status)
		require.Equal(t, baseURL, saved.GetBaseURL())
		require.Equal(t, common.GetPointer(bailianFormSetting), saved.Setting)
		require.Equal(t, bailianFormSettings, saved.OtherSettings)

		for _, tc := range []struct{ name, field, value string }{
			{"unknown", "setting", `{"future_flag":false}`},
			{"invalid", "settings", `{"unfinished":`},
			{"null", "setting", "null"},
			{"wrong_type", "setting", `{"proxy":false}`},
			{"duplicate", "setting", `{"proxy":"nonempty","proxy":""}`},
			{"proxy", "setting", `{"proxy":"https://proxy.example"}`},
			{"passthrough", "setting", `{"pass_through_body_enabled":true}`},
			{"sync", "settings", `{"upstream_model_update_auto_sync_enabled":true}`},
			{"ignored_models", "settings", `{"upstream_model_update_ignored_models":["model"]}`},
			{"misplaced", "settings", `{"force_format":false}`},
			{"headers", "header_override", `{"X-Example":"value"}`},
			{"params", "param_override", `{"temperature":1}`},
			{"mapping", "model_mapping", `{"qwen4-max":"other"}`},
			{"workspace_root", "base_url", strings.TrimSuffix(baseURL, "/compatible-mode/v1")},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ch := saved
				switch tc.field {
				case "setting":
					ch.Setting = &tc.value
				case "settings":
					ch.OtherSettings = tc.value
				case "base_url":
					ch.BaseURL = &tc.value
				case "param_override":
					ch.ParamOverride = &tc.value
				case "header_override":
					ch.HeaderOverride = &tc.value
				case "model_mapping":
					ch.ModelMapping = &tc.value
				}
				assert.False(t, service.IsSupportedUpstreamBudgetChannel(&ch))
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
				defer service.ReleaseChannelCredentialRequest(c)
				_, err := service.BindChannelCredentialRequest(c, &ch, user.Id)
				assert.Error(t, err)
			})
		}
	}

	budgetBody := map[string]any{
		"enabled": true, "expected_revision": 0, "limit_micros": 1000,
		"attempt_ceiling_micros": 100, "model": "qwen4-max", "max_request_bytes": 4096,
		"max_output_tokens": 16, "valid_until": time.Now().Unix() + 3600,
		"ceiling_confirmed": true, "cost_basis": "synthetic reviewed ceiling basis",
	}
	configured := api(http.MethodPut, fmt.Sprintf("/api/channel/%d/upstream-budget", channelID), adminSession.AccessToken, budgetBody)
	require.Equal(t, http.StatusOK, configured.Code, configured.Body.String())
	var configuredResponse struct {
		Success bool `json:"success"`
	}
	require.NoError(t, common.Unmarshal(configured.Body.Bytes(), &configuredResponse))
	require.True(t, configuredResponse.Success)
	var budgetBefore model.UpstreamBudget
	require.NoError(t, model.DB.First(&budgetBefore, "channel_id = ?", channelID).Error)
	require.Equal(t, service.UpstreamBudgetProviderBailian, budgetBefore.Provider)
	require.True(t, budgetBefore.Enabled)

	enabled := api(http.MethodPost, fmt.Sprintf("/api/channel/%d/status", channelID), adminSession.AccessToken, map[string]any{"status": common.ChannelStatusEnabled})
	require.Equal(t, http.StatusOK, enabled.Code, enabled.Body.String())
	require.False(t, common.TLSInsecureSkipVerify)
	require.False(t, common.DebugEnabled)
	var channelStatus model.Channel
	require.NoError(t, model.DB.First(&channelStatus, channelID).Error)
	require.Equal(t, common.ChannelStatusEnabled, channelStatus.Status)

	service.InitHttpClient()
	client := service.GetHttpClient()
	originalTransport := client.Transport
	t.Cleanup(func() { client.Transport = originalTransport })
	var calls atomic.Int32
	var responseMode atomic.Int32
	cancelDispatch := make(chan struct{}, 1)
	client.Transport = pilotTransport(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		require.Equal(t, "https", req.URL.Scheme)
		require.Equal(t, "ws-abcdefghijklmnop.cn-beijing.maas.aliyuncs.com", req.URL.Host)
		require.Equal(t, baseURL+"/chat/completions", req.URL.String())
		require.Equal(t, req.URL.Host, req.Host)
		require.Equal(t, "Bearer synthetic-bailian-upstream-key", req.Header.Get("Authorization"))
		body, readErr := io.ReadAll(req.Body)
		require.NoError(t, readErr)
		var request map[string]any
		require.NoError(t, common.Unmarshal(body, &request))
		require.Equal(t, "qwen4-max", request["model"])
		require.Equal(t, false, request["stream"])
		require.Equal(t, false, request["enable_thinking"])
		require.Equal(t, float64(16), request["max_tokens"])
		switch responseMode.Load() {
		case 1:
			return &http.Response{StatusCode: http.StatusTooManyRequests, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":{"message":"synthetic rate limit"}}`))}, nil
		case 2:
			return &http.Response{StatusCode: http.StatusInternalServerError, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":{"message":"synthetic server failure"}}`))}, nil
		case 3:
			<-req.Context().Done()
			return nil, req.Context().Err()
		case 4:
			cancelDispatch <- struct{}{}
			<-req.Context().Done()
			return nil, req.Context().Err()
		default:
			var activeBudget model.UpstreamBudget
			require.NoError(t, model.DB.First(&activeBudget, "channel_id = ?", channelID).Error)
			require.EqualValues(t, 100, activeBudget.HeldMicros, "supplier ceiling is reserved before dispatch")
			require.Zero(t, activeBudget.ChargedMicros)
			usage := `{"prompt_tokens":11,"completion_tokens":3,"total_tokens":14}`
			if details != "" {
				usage = `{"prompt_tokens":11,"completion_tokens":3,"total_tokens":14,"prompt_tokens_details":` + details + `}`
			}
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"id":"synthetic-bailian-response","model":"qwen4-max","choices":[{"index":0,"message":{"role":"assistant","content":"synthetic answer"},"finish_reason":"stop"}],"usage":` + usage + `}`))}, nil
		}
	})

	modelsResponse := api(http.MethodGet, "/v1/models", clientKey, nil)
	require.Equal(t, http.StatusOK, modelsResponse.Code, modelsResponse.Body.String())
	require.Contains(t, modelsResponse.Body.String(), "qwen4-max")
	requestBody := `{"model":"qwen4-max","messages":[{"role":"user","content":"synthetic prompt"}],"max_tokens":16,"stream":false,"enable_thinking":false}`
	invokeContext := func(ctx context.Context, bearer string) *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", strings.NewReader(requestBody))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+bearer)
		engine.ServeHTTP(response, req)
		return response
	}
	invoke := func(bearer string) *httptest.ResponseRecorder {
		return invokeContext(context.Background(), bearer)
	}
	// The exact client payload exercises the production authenticated relay DTO.
	response := invoke(clientKey)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), "synthetic answer")
	require.EqualValues(t, 1, calls.Load(), "managed Bailian relay must dispatch exactly once even when global retry is nonzero")
	require.Eventually(t, func() bool { return gopool.WorkerCount() == 0 }, 5*time.Second, time.Millisecond)

	var userAfter model.User
	require.NoError(t, model.DB.First(&userAfter, user.Id).Error)
	var tokenAfter model.Token
	require.NoError(t, model.DB.First(&tokenAfter, token.Id).Error)
	var consumeLogs []model.Log
	require.NoError(t, model.LOG_DB.Where("user_id = ? AND type = ?", user.Id, model.LogTypeConsume).Find(&consumeLogs).Error)
	require.Len(t, consumeLogs, 1)
	consumeLog := consumeLogs[0]
	require.Equal(t, 11, consumeLog.PromptTokens)
	require.Equal(t, 3, consumeLog.CompletionTokens)
	require.NotContains(t, consumeLog.Content+consumeLog.Other, "synthetic-bailian-upstream-key")
	require.NotContains(t, consumeLog.Content+consumeLog.Other, clientKey)
	require.Equal(t, 14, consumeLog.PromptTokens+consumeLog.CompletionTokens)
	userCharge := consumeLog.Quota
	require.Equal(t, wantQuota, userCharge)
	var tokenClasses struct {
		Read  int `json:"cache_tokens"`
		Write int `json:"cache_creation_tokens"`
	}
	require.NoError(t, common.UnmarshalJsonStr(consumeLog.Other, &tokenClasses))
	require.Equal(t, wantRead, tokenClasses.Read)
	require.Equal(t, wantWrite, tokenClasses.Write)
	require.Equal(t, 1000000-userCharge, userAfter.Quota)
	require.Equal(t, userCharge, userAfter.UsedQuota)
	require.Equal(t, 1000000-userCharge, tokenAfter.RemainQuota)
	require.Equal(t, userCharge, tokenAfter.UsedQuota)

	var reservation model.UpstreamCostReservation
	require.NoError(t, model.DB.Where("channel_id = ?", channelID).First(&reservation).Error)
	require.Equal(t, "ceiling_charged", reservation.State)
	require.EqualValues(t, 100, reservation.CeilingMicros)
	require.Equal(t, reservation.CeilingMicros, reservation.SettledMicros)
	var budgetAfter model.UpstreamBudget
	require.NoError(t, model.DB.First(&budgetAfter, "channel_id = ?", channelID).Error)
	require.Zero(t, budgetAfter.HeldMicros)
	require.Equal(t, int64(100), budgetAfter.ChargedMicros)

	estimated := int64(100)
	statementPayload := map[string]any{"account": "synthetic-account", "bill": "synthetic-bill-1", "line": "synthetic-line-1", "currency": "USD", "reservation_id": reservation.ID, "actual_micros": wantSyntheticCost, "estimated_micros": estimated, "evidence": "synthetic structured bill evidence", "confirmed_final_bill": true}
	statement := api(http.MethodPost, fmt.Sprintf("/api/channel/%d/upstream-budget/statements", channelID), adminSession.AccessToken, statementPayload)
	require.Equal(t, http.StatusOK, statement.Code, statement.Body.String())
	var statementResult struct {
		Success bool                        `json:"success"`
		Data    model.SupplierCostStatement `json:"data"`
	}
	require.NoError(t, common.Unmarshal(statement.Body.Bytes(), &statementResult))
	require.True(t, statementResult.Success)
	require.Equal(t, "settled", statementResult.Data.State)
	require.EqualValues(t, wantSyntheticCost, statementResult.Data.ActualMicros, "synthetic bill amount is a mock reconciliation datum, not a supplier invoice")
	require.EqualValues(t, 100, statementResult.Data.CeilingMicros)
	var reconciled model.UpstreamBudget
	require.NoError(t, model.DB.First(&reconciled, "channel_id = ?", channelID).Error)
	require.Zero(t, reconciled.HeldMicros)
	require.EqualValues(t, wantSyntheticCost, reconciled.ChargedMicros)
	require.EqualValues(t, 1, calls.Load(), "reconciliation must not dispatch another upstream request")
	if details != "" {
		t.Logf("wallet=%d used=%d key_remaining=%d key_used=%d logs=%d quota=%d prompt=%d read=%d write=%d completion=%d held_before=%d held_after=%d synthetic_cost_micros=%d calls=%d", userAfter.Quota, userAfter.UsedQuota, tokenAfter.RemainQuota, tokenAfter.UsedQuota, len(consumeLogs), userCharge, consumeLog.PromptTokens, tokenClasses.Read, tokenClasses.Write, consumeLog.CompletionTokens, reservation.CeilingMicros, reconciled.HeldMicros, reconciled.ChargedMicros, calls.Load())
		return
	}

	// Authentication and channel/budget denial paths remain inside the same
	// production router and must stop before the mock transport.
	beforeCalls := calls.Load()
	invalidToken := invoke("invalid-synthetic-token")
	require.Equal(t, http.StatusUnauthorized, invalidToken.Code, invalidToken.Body.String())
	require.Equal(t, beforeCalls, calls.Load())
	var reservationCount int64
	require.NoError(t, model.DB.Model(&model.UpstreamCostReservation{}).Where("channel_id = ?", channelID).Count(&reservationCount).Error)
	require.EqualValues(t, 1, reservationCount)

	// Disabled channel is rejected by the live channel-selection path.
	disabled := api(http.MethodPost, fmt.Sprintf("/api/channel/%d/status", channelID), adminSession.AccessToken, map[string]any{"status": common.ChannelStatusManuallyDisabled})
	require.Equal(t, http.StatusOK, disabled.Code, disabled.Body.String())
	beforeCalls = calls.Load()
	require.GreaterOrEqual(t, invoke(clientKey).Code, 400)
	require.Equal(t, beforeCalls, calls.Load())
	enabled = api(http.MethodPost, fmt.Sprintf("/api/channel/%d/status", channelID), adminSession.AccessToken, map[string]any{"status": common.ChannelStatusEnabled})
	require.Equal(t, http.StatusOK, enabled.Code, enabled.Body.String())

	// A valid authenticated request with a missing budget is denied before
	// transport and does not create a reservation or alter held/charged totals.
	beforeBudget := reconciled
	require.NoError(t, model.DB.Model(&model.UpstreamBudget{}).Where("channel_id = ?", channelID).Update("enabled", false).Error)
	beforeCalls = calls.Load()
	require.GreaterOrEqual(t, invoke(clientKey).Code, 400)
	require.Equal(t, beforeCalls, calls.Load())
	var deniedReservations int64
	require.NoError(t, model.DB.Model(&model.UpstreamCostReservation{}).Where("channel_id = ?", channelID).Count(&deniedReservations).Error)
	require.EqualValues(t, 1, deniedReservations)
	var disabledBudget model.UpstreamBudget
	require.NoError(t, model.DB.First(&disabledBudget, "channel_id = ?", channelID).Error)
	require.Equal(t, beforeBudget.HeldMicros, disabledBudget.HeldMicros)
	require.Equal(t, beforeBudget.ChargedMicros, disabledBudget.ChargedMicros)
	require.NoError(t, model.DB.Model(&model.UpstreamBudget{}).Where("channel_id = ?", channelID).Update("enabled", true).Error)

	// Exhaustion is a separate fail-closed path: the authenticated request is
	// rejected without a new reservation or transport dispatch.
	require.NoError(t, model.DB.Model(&model.UpstreamBudget{}).Where("channel_id = ?", channelID).Update("limit_micros", reconciled.ChargedMicros).Error)
	beforeCalls = calls.Load()
	require.GreaterOrEqual(t, invoke(clientKey).Code, 400)
	require.Equal(t, beforeCalls, calls.Load())
	require.NoError(t, model.DB.Model(&model.UpstreamCostReservation{}).Where("channel_id = ?", channelID).Count(&deniedReservations).Error)
	require.EqualValues(t, 1, deniedReservations)
	require.NoError(t, model.DB.Model(&model.UpstreamBudget{}).Where("channel_id = ?", channelID).Update("limit_micros", 1000).Error)

	// Budget denials refund their pre-consumed wallet and token quota asynchronously.
	// Wait for both to return to the post-settlement snapshot before making the
	// balance-zero assertion, so a pending refund cannot race that assertion.
	require.Eventually(t, func() bool {
		if gopool.WorkerCount() != 0 {
			return false
		}
		var userAfterRefunds model.User
		if err := model.DB.First(&userAfterRefunds, user.Id).Error; err != nil {
			return false
		}
		var tokenAfterRefunds model.Token
		if err := model.DB.First(&tokenAfterRefunds, token.Id).Error; err != nil {
			return false
		}
		return userAfterRefunds.Quota == userAfter.Quota && userAfterRefunds.UsedQuota == userAfter.UsedQuota &&
			tokenAfterRefunds.RemainQuota == tokenAfter.RemainQuota && tokenAfterRefunds.UsedQuota == tokenAfter.UsedQuota
	}, 5*time.Second, 10*time.Millisecond, "budget denials did not restore wallet and token quota")

	// A zero wallet blocks the request before dispatch and leaves the upstream
	// budget unchanged. Restore the synthetic test balance after the request.
	require.NoError(t, model.DeltaUpdateUserQuota(user.Id, -userAfter.Quota))
	beforeCalls = calls.Load()
	require.GreaterOrEqual(t, invoke(clientKey).Code, 400)
	require.Equal(t, beforeCalls, calls.Load())
	var userWithoutQuota model.User
	require.NoError(t, model.DB.First(&userWithoutQuota, user.Id).Error)
	require.Zero(t, userWithoutQuota.Quota)
	require.NoError(t, model.DeltaUpdateUserQuota(user.Id, userAfter.Quota))
	require.NoError(t, model.DB.Model(&model.UpstreamCostReservation{}).Where("channel_id = ?", channelID).Count(&deniedReservations).Error)
	require.EqualValues(t, 1, deniedReservations)

	// Credential disablement is evaluated by the request-lifetime lease resolver;
	// reactivation then proves this check did not damage the managed record.
	credentialActor := credentials.Principal{TenantID: "default", UserID: fmt.Sprint(admin.Id), PlatformOperator: true}
	credentialHead, err := store.Metadata(context.Background(), credentialActor, channelRow.CredentialRef)
	require.NoError(t, err)
	require.NoError(t, store.SetStatus(context.Background(), credentialActor, credentialHead.ID, credentialHead.Revision, "disabled"))
	beforeCalls = calls.Load()
	require.GreaterOrEqual(t, invoke(clientKey).Code, 400)
	require.Equal(t, beforeCalls, calls.Load())
	require.NoError(t, store.SetStatus(context.Background(), credentialActor, credentialHead.ID, credentialHead.Revision+1, "active"))

	// Upstream HTTP failures and a timed out attempt are sent exactly once.
	// User quota is refunded while the conservative upstream ceiling remains
	// charged because each request may have reached the supplier.
	for index, failureMode := range []int32{1, 2, 3} {
		responseMode.Store(failureMode)
		beforeCalls = calls.Load()
		failureResponse := invoke(clientKey)
		require.GreaterOrEqual(t, failureResponse.Code, 400, failureResponse.Body.String())
		require.EqualValues(t, beforeCalls+1, calls.Load(), "managed request must not retry HTTP or timeout failures")
		require.Eventually(t, func() bool { return gopool.WorkerCount() == 0 }, 5*time.Second, time.Millisecond)
		var userAfterFailure model.User
		require.NoError(t, model.DB.First(&userAfterFailure, user.Id).Error)
		require.Equal(t, userAfter.Quota, userAfterFailure.Quota, "failed client requests must refund user quota")
		var budgetAfterFailure model.UpstreamBudget
		require.NoError(t, model.DB.First(&budgetAfterFailure, "channel_id = ?", channelID).Error)
		require.Zero(t, budgetAfterFailure.HeldMicros)
		require.Equal(t, beforeBudget.ChargedMicros+int64(index+1)*100, budgetAfterFailure.ChargedMicros)
	}

	responseMode.Store(4)
	beforeCalls = calls.Load()
	requestContext, cancelRequest := context.WithCancel(context.Background())
	defer cancelRequest()
	cancelledResponse := make(chan *httptest.ResponseRecorder, 1)
	go func() { cancelledResponse <- invokeContext(requestContext, clientKey) }()
	select {
	case <-cancelDispatch:
	case <-time.After(5 * time.Second):
		t.Fatal("mock upstream was not reached for cancellation case")
	}
	cancelRequest()
	select {
	case rec := <-cancelledResponse:
		require.GreaterOrEqual(t, rec.Code, 400, rec.Body.String())
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled relay request did not finish")
	}
	require.EqualValues(t, beforeCalls+1, calls.Load(), "client cancellation must not replay the outbound request")
	require.Eventually(t, func() bool { return gopool.WorkerCount() == 0 }, 5*time.Second, time.Millisecond)
	var userAfterCancellation model.User
	require.NoError(t, model.DB.First(&userAfterCancellation, user.Id).Error)
	require.Equal(t, userAfter.Quota, userAfterCancellation.Quota, "cancelled client request must refund the user reservation")
	require.Equal(t, userAfter.UsedQuota, userAfterCancellation.UsedQuota)
	var tokenAfterFailures model.Token
	require.NoError(t, model.DB.First(&tokenAfterFailures, token.Id).Error)
	require.Equal(t, tokenAfter.RemainQuota, tokenAfterFailures.RemainQuota)
	require.Equal(t, tokenAfter.UsedQuota, tokenAfterFailures.UsedQuota)
	var consumeCount int64
	require.NoError(t, model.LOG_DB.Model(&model.Log{}).Where("user_id = ? AND type = ?", user.Id, model.LogTypeConsume).Count(&consumeCount).Error)
	require.EqualValues(t, 1, consumeCount, "only the successful synthetic request may remain charged to the user")
	var accessEventCount int64
	require.NoError(t, model.DB.Model(&credentials.AccessEvent{}).Where("credential_id = ? AND outcome = ?", channelRow.CredentialRef, "authorized").Count(&accessEventCount).Error)
	require.Positive(t, accessEventCount, "the channel's exact CredentialRef must be leased and audited before dispatch")
	var finalReservations int64
	require.NoError(t, model.DB.Model(&model.UpstreamCostReservation{}).Where("channel_id = ?", channelID).Count(&finalReservations).Error)
	require.EqualValues(t, 5, finalReservations, "one successful request plus four possibly-dispatched failures")
	var allLogs []model.Log
	require.NoError(t, model.LOG_DB.Where("user_id = ?", user.Id).Find(&allLogs).Error)
	for _, entry := range allLogs {
		require.NotContains(t, entry.Content+entry.Other, "synthetic-bailian-upstream-key")
		require.NotContains(t, entry.Content+entry.Other, clientKey)
	}
	var budgetAfterCancellation model.UpstreamBudget
	require.NoError(t, model.DB.First(&budgetAfterCancellation, "channel_id = ?", channelID).Error)
	require.Zero(t, budgetAfterCancellation.HeldMicros)
	require.Equal(t, int64(407), budgetAfterCancellation.ChargedMicros, "the mock bill reconciled the successful reservation to 7 micro-units; four possibly-dispatched failures retain 100 each")
}

// TestClosedCustomerLoop uses the production management and relay routes. Only
// the isolated fixture's registration window and synthetic quota grant differ
// from a closed deployment. No payment endpoint or external provider is used.
func TestClaudePartialFailureAuthenticatedSettlement(t *testing.T) {
	for _, delivered := range []bool{false, true} {
		name := "before_output"
		if delivered {
			name = "after_output"
		}
		t.Run(name, func(t *testing.T) {
			oldDB, oldLog := model.DB, model.LOG_DB
			t.Cleanup(func() { model.DB, model.LOG_DB = oldDB, oldLog })
			setupRelayRouterTestDB(t)
			require.NoError(t, i18n.Init())
			require.NoError(t, model.DB.AutoMigrate(&model.Channel{}, &model.Log{}, &model.Option{}, &model.UserSubscription{}, &model.SubscriptionPlan{}, &model.SubscriptionPreConsumeRecord{}))
			defer func() {
				require.Eventually(t, func() bool { return gopool.WorkerCount() == 0 }, 5*time.Second, time.Millisecond)
			}()
			cache, batch, consume, retries := common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled, common.RetryTimes
			count, streamTimeout := constant.CountToken, constant.StreamingTimeout
			quotaSettings := operation_setting.GetQuotaSetting()
			oldQuota := *quotaSettings
			common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled, common.RetryTimes = false, false, true, 1
			constant.CountToken, constant.StreamingTimeout = true, 5
			quotaSettings.TrustQuotaUSD, quotaSettings.PreConsumeMultiplier = 0, 1
			t.Cleanup(func() {
				common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled, common.RetryTimes = cache, batch, consume, retries
				constant.CountToken, constant.StreamingTimeout = count, streamTimeout
				*quotaSettings = oldQuota
				service.InitHttpClient()
			})
			prices, ratios, groups := ratio_setting.ModelPrice2JSONString(), ratio_setting.ModelRatio2JSONString(), ratio_setting.GroupRatio2JSONString()
			t.Cleanup(func() {
				require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(prices))
				require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(ratios))
				require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(groups))
			})
			require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{}`))
			require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"claude-opus-4-8":2}`))
			require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1}`))

			const initial = 1000000
			user := model.User{Username: "synthetic-claude", Role: common.RoleCommonUser, Status: common.UserStatusEnabled, Group: "default", Quota: initial}
			require.NoError(t, model.DB.Create(&user).Error)
			key := model.Token{UserId: user.Id, Key: "syntheticclaudeclient", Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: initial}
			require.NoError(t, model.DB.Create(&key).Error)
			var channelIDs []int
			for i, host := range []string{"https://primary.invalid", "https://backup.invalid"} {
				priority := int64(2 - i)
				channel := model.Channel{Type: constant.ChannelTypeAnthropic, Key: "synthetic-claude-server", Name: host, Status: common.ChannelStatusEnabled, Group: "default", Models: "claude-opus-4-8", BaseURL: &host, Priority: &priority}
				require.NoError(t, model.DB.Create(&channel).Error)
				require.NoError(t, channel.AddAbilities(nil))
				channelIDs = append(channelIDs, channel.Id)
			}

			service.InitHttpClient()
			var attempts []string
			var held int
			service.GetHttpClient().Transport = pilotTransport(func(req *http.Request) (*http.Response, error) {
				require.Contains(t, []string{"primary.invalid", "backup.invalid"}, req.URL.Host)
				require.Equal(t, "/v1/messages", req.URL.Path)
				attempts = append(attempts, req.URL.Host)
				var during model.User
				var keyDuring model.Token
				require.NoError(t, model.DB.First(&during, user.Id).Error)
				require.NoError(t, model.DB.First(&keyDuring, key.Id).Error)
				if len(attempts) == 1 {
					held = initial - during.Quota
					require.Positive(t, held, "wallet is actually debited before upstream")
				}
				require.Equal(t, held, initial-during.Quota, "retry must not pre-debit again")
				require.Equal(t, held, initial-keyDuring.RemainQuota)
				var body strings.Builder
				if delivered && req.URL.Host == "primary.invalid" {
					body.WriteString("data: " + `{"type":"message_start","message":{"id":"msg_1","model":"claude-opus-4-8","usage":{"input_tokens":1000,"output_tokens":1}}}` + "\n\n")
					body.WriteString("data: " + `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"hello"}}` + "\n\n")
				}
				body.WriteString("data: " + `{"type":"error","error":{"type":"overloaded_error","message":"synthetic overload"}}` + "\n\n")
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body.String()))}, nil
			})
			engine := gin.New()
			engine.Use(middleware.RequestId())
			SetRelayRouter(engine)
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-opus-4-8","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Api-Key", "syntheticclaudeclient")
			response := httptest.NewRecorder()
			engine.ServeHTTP(response, req)
			require.Eventually(t, func() bool { return gopool.WorkerCount() == 0 }, 5*time.Second, time.Millisecond)
			var wallet model.User
			var afterKey model.Token
			var logs []model.Log
			require.NoError(t, model.DB.First(&wallet, user.Id).Error)
			require.NoError(t, model.DB.First(&afterKey, key.Id).Error)
			require.NoError(t, model.LOG_DB.Where("user_id = ? AND type = ?", user.Id, model.LogTypeConsume).Find(&logs).Error)
			want := 0
			if delivered {
				// Trusted 1000 input plus two accounted output tokens, at 2/10 quota.
				want = 2020
				require.Equal(t, http.StatusOK, response.Code, response.Body.String())
				require.Contains(t, response.Body.String(), `"thinking":"hello"`)
				require.Equal(t, 1, strings.Count(response.Body.String(), "event: error"))
				require.Equal(t, []string{"primary.invalid"}, attempts)
				require.Len(t, logs, 1)
				require.Equal(t, want, logs[0].Quota)
				require.Equal(t, channelIDs[0], logs[0].ChannelId)
				require.Equal(t, 1000, logs[0].PromptTokens)
				require.Equal(t, 2, logs[0].CompletionTokens)
			} else {
				require.Contains(t, response.Body.String(), "overloaded_error")
				require.Equal(t, []string{"primary.invalid", "backup.invalid"}, attempts)
				require.Empty(t, logs)
			}
			require.Equal(t, initial-want, wallet.Quota)
			require.Equal(t, want, wallet.UsedQuota)
			require.Equal(t, initial-want, afterKey.RemainQuota)
			require.Equal(t, want, afterKey.UsedQuota)
			t.Logf("attempts=%v predebit=%d net=%d refund=%d additional_debit=%d wallet=%d key_remaining=%d key_used=%d consume_logs=%d", attempts, held, want, max(held-want, 0), max(want-held, 0), wallet.Quota, afterKey.RemainQuota, afterKey.UsedQuota, len(logs))
		})
	}
}

func TestClosedCustomerLoop(t *testing.T) {
	oldDB, oldLog := model.DB, model.LOG_DB
	t.Cleanup(func() { model.DB, model.LOG_DB = oldDB, oldLog })
	setupRelayRouterTestDB(t)
	require.NoError(t, i18n.Init())
	require.NoError(t, model.DB.AutoMigrate(&model.Channel{}, &model.Log{}, &model.Option{}, &model.UserSession{}, &model.TwoFA{}, &model.PasskeyCredential{}, &model.AuthFlow{}, &model.UserOAuthBinding{}, &model.UserAccessToken{}, &model.AuditLog{}, &model.UserSubscription{}, &model.SubscriptionPlan{}, &model.SubscriptionPreConsumeRecord{}, &model.UpstreamBudget{}, &model.UpstreamCostReservation{}))
	sessionSecret := common.SessionSecret
	common.SessionSecret = "synthetic-c1-session-only"
	t.Cleanup(func() { common.SessionSecret = sessionSecret })
	register, passwordRegister, login, encrypted, email, turnstile := common.RegisterEnabled, common.PasswordRegisterEnabled, common.PasswordLoginEnabled, common.PasswordLoginEncryptionEnabled, common.EmailVerificationEnabled, common.TurnstileCheckEnabled
	critical, global, memory, batch, consume := common.CriticalRateLimitEnable, common.GlobalApiRateLimitEnable, common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled
	bonus, retry, count, defaultToken := common.QuotaForNewUser, common.RetryTimes, constant.CountToken, constant.GenerateDefaultToken
	rateEnabled, rateMinutes, rateTotal, rateSuccess := setting.ModelRequestRateLimitEnabled, setting.ModelRequestRateLimitDurationMinutes, setting.ModelRequestRateLimitCount, setting.ModelRequestRateLimitSuccessCount
	rateGroups := setting.ModelRequestRateLimitGroup
	t.Cleanup(func() {
		common.RegisterEnabled, common.PasswordRegisterEnabled, common.PasswordLoginEnabled, common.PasswordLoginEncryptionEnabled, common.EmailVerificationEnabled, common.TurnstileCheckEnabled = register, passwordRegister, login, encrypted, email, turnstile
		common.CriticalRateLimitEnable, common.GlobalApiRateLimitEnable, common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled = critical, global, memory, batch, consume
		common.QuotaForNewUser, common.RetryTimes, constant.CountToken, constant.GenerateDefaultToken = bonus, retry, count, defaultToken
		setting.ModelRequestRateLimitEnabled, setting.ModelRequestRateLimitDurationMinutes, setting.ModelRequestRateLimitCount, setting.ModelRequestRateLimitSuccessCount = rateEnabled, rateMinutes, rateTotal, rateSuccess
		setting.ModelRequestRateLimitGroup = rateGroups
		service.InitHttpClient()
	})
	common.RegisterEnabled, common.PasswordRegisterEnabled, common.PasswordLoginEnabled, common.PasswordLoginEncryptionEnabled = true, true, true, true
	common.EmailVerificationEnabled, common.TurnstileCheckEnabled, common.CriticalRateLimitEnable, common.GlobalApiRateLimitEnable = false, false, false, false
	common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled = false, false, true
	common.QuotaForNewUser, common.RetryTimes, constant.CountToken, constant.GenerateDefaultToken = 0, 0, false, false
	defer func() {
		require.Eventually(t, func() bool { return gopool.WorkerCount() == 0 }, 5*time.Second, time.Millisecond)
	}()
	// A synthetic fixed-price model is confined to this fixture and restored.
	prices := ratio_setting.ModelPrice2JSONString()
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"qwen3.7-flash-2026-07-15":0.002}`))
	t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(prices)) })
	service.InitHttpClient()
	var fail atomic.Bool
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		require.Equal(t, "/v1/chat/completions", r.URL.Path)
		if fail.Load() {
			w.WriteHeader(500)
			_, _ = io.WriteString(w, `{"error":{"type":"server_error","message":"synthetic failure"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"synthetic","model":"qwen3.7-flash-2026-07-15","choices":[{"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":11,"completion_tokens":3,"total_tokens":14}}`)
	}))
	defer upstream.Close()
	// Reuse the encrypted credential repository rather than a plaintext channel.
	dir := filepath.Join(t.TempDir(), "keys")
	require.NoError(t, credentialcrypto.InitializeLocalDirectory(dir))
	path := filepath.Join(dir, "ring")
	require.NoError(t, credentialcrypto.InitializeLocalFile(path))
	provider, err := credentialcrypto.NewLocalFileKeyProvider(path)
	require.NoError(t, err)
	store := &credentials.Store{DB: model.DB, Environment: "test", ProviderID: "local-test", Provider: provider}
	require.NoError(t, store.MigrateSchema())
	head, err := store.Create(context.Background(), credentials.Principal{TenantID: "default", UserID: "synthetic-admin", PlatformOperator: true}, true, "openai", "api_key", "relay", []byte("synthetic-c1-supplier"))
	require.NoError(t, err)
	previous := service.SetChannelCredentialResolver(&credentials.Resolver{Environment: "test", Repository: store, Providers: map[string]credentialcrypto.KeyProvider{"local-test": provider}, Audit: store})
	t.Cleanup(func() { service.SetChannelCredentialResolver(previous) })
	channel := model.Channel{Type: constant.ChannelTypeOpenAI, CredentialRef: head.ID, Name: "synthetic-c1", Status: 1, BaseURL: &upstream.URL, Models: "qwen3.7-flash-2026-07-15", Group: "default"}
	require.NoError(t, model.DB.Create(&channel).Error)
	require.NoError(t, channel.AddAbilities(nil))
	engine := gin.New()
	engine.Use(middleware.RequestId())
	SetApiRouter(engine)
	SetRelayRouter(engine)
	// Exercise the assembled handlers over a real loopback HTTP server; each account receives its own login token.
	localServer := httptest.NewServer(engine)
	t.Cleanup(localServer.Close)
	send := func(rec *httptest.ResponseRecorder, req *http.Request) {
		localRequest, err := http.NewRequestWithContext(req.Context(), req.Method, localServer.URL+req.URL.RequestURI(), req.Body)
		require.NoError(t, err)
		localRequest.Header = req.Header.Clone()
		response, err := localServer.Client().Do(localRequest)
		require.NoError(t, err)
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		rec.Code = response.StatusCode
		_, err = rec.Body.Write(body)
		require.NoError(t, err)
	}
	api := func(method, path, access string, body any) map[string]any {
		raw, err := common.Marshal(body)
		require.NoError(t, err)
		req := httptest.NewRequest(method, path, strings.NewReader(string(raw)))
		req.Header.Set("Content-Type", "application/json")
		if access != "" {
			req.Header.Set("Authorization", "Bearer "+access)
		}
		rec := httptest.NewRecorder()
		send(rec, req)
		require.Equal(t, 200, rec.Code, "path=%s", path)
		var result map[string]any
		require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &result))
		return result
	}
	type customer struct {
		user        model.User
		access, key string
		tokenID     int
	}
	customers := make([]customer, 2)
	for i := range customers {
		name := fmt.Sprintf("c1-synthetic-%d", i)
		result := api("POST", "/api/user/register", "", map[string]any{"username": name, "password": "Synthetic-C1-Only!2026"})
		require.Equal(t, true, result["success"], "registration failed")
		require.NoError(t, model.DB.Where("username = ?", name).First(&customers[i].user).Error)
		require.Zero(t, customers[i].user.Quota)
		require.Equal(t, common.RoleCommonUser, customers[i].user.Role)
		// Keep password encryption enabled: initialize only the synthetic test process key.
		if kid, _ := common.PasswordEncryptionPublicKey(); kid == "" {
			private, err := common.GeneratePasswordEncryptionPrivateKey()
			require.NoError(t, err)
			require.NoError(t, common.LoadPasswordEncryptionPrivateKey(private))
		}
		enc := api("GET", "/api/user/login/encryption-key", "", nil)["data"].(map[string]any)
		require.Equal(t, true, enc["enabled"])
		block, _ := pem.Decode([]byte(enc["public_key"].(string)))
		require.NotNil(t, block)
		parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
		require.NoError(t, err)
		ciphertext, err := rsa.EncryptOAEP(sha256.New(), rand.Reader, parsed.(*rsa.PublicKey), []byte("Synthetic-C1-Only!2026"), nil)
		require.NoError(t, err)
		result = api("POST", "/api/user/login", "", map[string]any{"username": name, "password_encrypted": base64.StdEncoding.EncodeToString(ciphertext), "encryption_key_id": enc["kid"]})
		require.Equal(t, true, result["success"], "encrypted login failed")
		customers[i].access = result["data"].(map[string]any)["access_token"].(string)
		self := api("GET", "/api/user/self", customers[i].access, nil)
		require.Equal(t, true, self["success"])
		require.EqualValues(t, 0, self["data"].(map[string]any)["quota"])
		require.Equal(t, true, api("POST", "/api/token/", customers[i].access, map[string]any{"name": "synthetic-c1-client", "remain_quota": 1000000, "expired_time": -1})["success"])
		var token model.Token
		require.NoError(t, model.DB.Where("user_id = ?", customers[i].user.Id).First(&token).Error)
		customers[i].tokenID = token.Id
		result = api("POST", fmt.Sprintf("/api/token/%d/key", token.Id), customers[i].access, nil)
		require.Equal(t, true, result["success"])
		customers[i].key = result["data"].(map[string]any)["key"].(string)
		t.Logf("customer=%d registration/encrypted-login/zero-wallet/key-create passed", i)
	}
	invoke := func(i int) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"qwen3.7-flash-2026-07-15","messages":[{"role":"user","content":"synthetic"}],"max_tokens":16}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+customers[i].key)
		rec := httptest.NewRecorder()
		send(rec, req)
		return rec
	}
	require.GreaterOrEqual(t, invoke(0).Code, 400)
	require.Zero(t, calls.Load())
	// Explicit synthetic grant through the existing quota service, no payment.
	require.NoError(t, model.IncreaseUserQuota(customers[0].user.Id, 1000000, true))
	require.EqualValues(t, 1000000, api("GET", "/api/user/self", customers[0].access, nil)["data"].(map[string]any)["quota"])
	success := invoke(0)
	require.Equal(t, 200, success.Code)
	require.Contains(t, success.Body.String(), "hello")
	require.Eventually(t, func() bool {
		var settledUser model.User
		var settledToken model.Token
		if model.DB.First(&settledUser, customers[0].user.Id).Error != nil || model.DB.First(&settledToken, customers[0].tokenID).Error != nil {
			return false
		}
		return settledUser.Quota == 999000 && settledUser.UsedQuota == 1000 && settledToken.RemainQuota == 999000
	}, 5*time.Second, time.Millisecond, "wait for asynchronous settlement before checking the wallet and API key")
	var after model.User
	require.NoError(t, model.DB.First(&after, customers[0].user.Id).Error)
	require.Equal(t, 999000, after.Quota)
	require.Equal(t, 1000, after.UsedQuota)
	var token model.Token
	require.NoError(t, model.DB.First(&token, customers[0].tokenID).Error)
	require.Equal(t, 999000, token.RemainQuota)
	fail.Store(true)
	require.GreaterOrEqual(t, invoke(0).Code, 400)
	require.Eventually(t, func() bool {
		var u model.User
		return model.DB.First(&u, after.Id).Error == nil && u.Quota == 999000 && gopool.WorkerCount() == 0
	}, 5*time.Second, time.Millisecond)
	require.NoError(t, model.DB.First(&token, customers[0].tokenID).Error)
	require.Equal(t, 999000, token.RemainQuota)
	require.Equal(t, 1000, token.UsedQuota)
	before := calls.Load()
	require.GreaterOrEqual(t, invoke(1).Code, 400)
	require.Equal(t, before, calls.Load())
	require.EqualValues(t, 0, api("GET", "/api/user/self", customers[1].access, nil)["data"].(map[string]any)["quota"])
	logs := api("GET", fmt.Sprintf("/api/log/self?type=%d", model.LogTypeConsume), customers[0].access, nil)
	require.Equal(t, true, logs["success"])
	items := logs["data"].(map[string]any)["items"].([]any)
	require.Len(t, items, 1)
	entry := items[0].(map[string]any)
	require.EqualValues(t, 1000, entry["quota"])
	require.EqualValues(t, 11, entry["prompt_tokens"])
	require.EqualValues(t, 3, entry["completion_tokens"])
	other := api("GET", fmt.Sprintf("/api/log/self?type=%d&user_id=%d", model.LogTypeConsume, after.Id), customers[1].access, nil)
	require.Equal(t, true, other["success"])
	require.Empty(t, other["data"].(map[string]any)["items"])
	other = api("GET", fmt.Sprintf("/api/log/self?type=%d&user_id=%d", model.LogTypeConsume, customers[1].user.Id), customers[0].access, nil)
	require.Equal(t, true, other["success"])
	for _, item := range other["data"].(map[string]any)["items"].([]any) {
		require.EqualValues(t, customers[0].user.Id, item.(map[string]any)["user_id"], "self-log endpoint must scope records to the authenticated account")
	}
	for owner := range customers {
		ownToken := api("GET", fmt.Sprintf("/api/token/%d", customers[owner].tokenID), customers[owner].access, nil)
		require.Equal(t, true, ownToken["success"], "owner=%d can read own token", owner)
		attacker := 1 - owner
		crossToken := api("GET", fmt.Sprintf("/api/token/%d", customers[owner].tokenID), customers[attacker].access, nil)
		require.Equal(t, false, crossToken["success"], "attacker=%d cannot read owner=%d token", attacker, owner)
		beforeCrossMutation := model.Token{}
		require.NoError(t, model.DB.First(&beforeCrossMutation, customers[owner].tokenID).Error)
		beforeOwner := model.User{}
		require.NoError(t, model.DB.First(&beforeOwner, customers[owner].user.Id).Error)
		crossKey := api("POST", fmt.Sprintf("/api/token/%d/key", customers[owner].tokenID), customers[attacker].access, nil)
		require.Equal(t, false, crossKey["success"])
		crossUpdate := api("PUT", "/api/token/", customers[attacker].access, map[string]any{"id": customers[owner].tokenID, "name": "cross-account-attempt", "status": common.TokenStatusDisabled, "remain_quota": 1, "expired_time": -1})
		require.Equal(t, false, crossUpdate["success"])
		crossRevoke := api("DELETE", fmt.Sprintf("/api/token/%d", customers[owner].tokenID), customers[attacker].access, nil)
		require.Equal(t, false, crossRevoke["success"])
		afterCrossMutation := model.Token{}
		require.NoError(t, model.DB.First(&afterCrossMutation, customers[owner].tokenID).Error)
		require.Equal(t, beforeCrossMutation.Status, afterCrossMutation.Status)
		require.Equal(t, beforeCrossMutation.Name, afterCrossMutation.Name)
		require.Equal(t, beforeCrossMutation.RemainQuota, afterCrossMutation.RemainQuota)
		afterOwner := model.User{}
		require.NoError(t, model.DB.First(&afterOwner, customers[owner].user.Id).Error)
		require.Equal(t, beforeOwner.Quota, afterOwner.Quota)
		require.Equal(t, beforeOwner.UsedQuota, afterOwner.UsedQuota)
	}
	credentialRequest := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/channel/credentials/channel/%d", channel.Id), nil)
	credentialRequest.Header.Set("Authorization", "Bearer "+customers[0].access)
	credentialResponse := httptest.NewRecorder()
	send(credentialResponse, credentialRequest)
	require.Equal(t, http.StatusForbidden, credentialResponse.Code, credentialResponse.Body.String())
	require.NotContains(t, credentialResponse.Body.String(), "synthetic-c1-supplier")
	require.NotContains(t, credentialResponse.Body.String(), `"key"`)
	denied := api("POST", fmt.Sprintf("/api/token/%d/key", customers[0].tokenID), customers[1].access, nil)
	require.Equal(t, false, denied["success"])
	fail.Store(false)
	budgetURL := "https://api.openai.com"
	budgetChannel := model.Channel{}
	var budgetCalls atomic.Int32
	require.NoError(t, model.DB.First(&budgetChannel, channel.Id).Error)
	require.NoError(t, model.DB.Model(&budgetChannel).Update("status", common.ChannelStatusManuallyDisabled).Error)
	policy := model.UpstreamBudget{ChannelID: channel.Id, Provider: "openai", Enabled: true, LimitMicros: 100, AttemptCeilingMicros: 10, Model: "qwen3.7-flash-2026-07-15", MaxRequestBytes: 4096, MaxOutputTokens: 16, ValidUntil: time.Now().Unix() + 3600, CeilingConfirmed: true, CostBasisHash: strings.Repeat("a", 64)}
	require.NoError(t, model.ConfigureUpstreamBudget(context.Background(), model.DB, policy, 0))
	require.NoError(t, model.DB.Model(&budgetChannel).Updates(map[string]any{"status": common.ChannelStatusEnabled, "base_url": budgetURL}).Error)
	service.GetHttpClient().Transport = pilotTransport(func(req *http.Request) (*http.Response, error) {
		budgetCalls.Add(1)
		require.Equal(t, "https://api.openai.com/v1/chat/completions", req.URL.String())
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"id":"synthetic","model":"qwen3.7-flash-2026-07-15","choices":[{"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":11,"completion_tokens":3,"total_tokens":14}}`))}, nil
	})

	playgroundBody := `{"model":"qwen3.7-flash-2026-07-15","messages":[{"role":"user","content":"synthetic playground request"}],"max_tokens":16}`
	playground := httptest.NewRequest(http.MethodPost, "/pg/chat/completions", strings.NewReader(playgroundBody))
	playground.Header.Set("Content-Type", "application/json")
	playground.Header.Set("Authorization", "Bearer "+customers[0].access)
	playgroundResponse := httptest.NewRecorder()
	send(playgroundResponse, playground)
	require.Equal(t, http.StatusOK, playgroundResponse.Code, playgroundResponse.Body.String())
	require.Contains(t, playgroundResponse.Body.String(), "hello")
	require.Eventually(t, func() bool { return gopool.WorkerCount() == 0 }, 5*time.Second, time.Millisecond)
	var afterPlayground model.User
	require.NoError(t, model.DB.First(&afterPlayground, customers[0].user.Id).Error)
	require.Equal(t, after.Quota-1000, afterPlayground.Quota, "Playground request charges the wallet without requiring a client API key")
	var playgroundLog map[string]any
	require.Eventually(t, func() bool {
		playgroundLogs := api("GET", fmt.Sprintf("/api/log/self?type=%d", model.LogTypeConsume), customers[0].access, nil)
		items := playgroundLogs["data"].(map[string]any)["items"].([]any)
		for _, raw := range items {
			item := raw.(map[string]any)
			if item["token_id"] == float64(0) && strings.Contains(item["other"].(string), "/pg/chat/completions") {
				playgroundLog = item
				return true
			}
		}
		return false
	}, 5*time.Second, time.Millisecond)
	require.EqualValues(t, 1000, playgroundLog["quota"], "%#v", playgroundLog)
	require.EqualValues(t, 11, playgroundLog["prompt_tokens"])
	require.EqualValues(t, 3, playgroundLog["completion_tokens"])
	var firstPlaygroundBudget model.UpstreamBudget
	require.NoError(t, model.DB.First(&firstPlaygroundBudget, "channel_id = ?", channel.Id).Error)
	require.EqualValues(t, 10, firstPlaygroundBudget.ChargedMicros)
	require.Zero(t, firstPlaygroundBudget.HeldMicros)
	require.EqualValues(t, 1, budgetCalls.Load())
	var firstPlaygroundReservation model.UpstreamCostReservation
	require.NoError(t, model.DB.Where("channel_id = ?", channel.Id).First(&firstPlaygroundReservation).Error)
	require.Equal(t, "ceiling_charged", firstPlaygroundReservation.State)
	// The authenticated user's default group is "default", but Playground may
	// select another authorized group. Give that selection its own channel
	// ability and distinct rate policy so the actual middleware ordering is covered.
	require.NoError(t, model.DB.Create(&model.Ability{Group: "vip", Model: "qwen3.7-flash-2026-07-15", ChannelId: channel.Id, Enabled: true}).Error)
	setting.ModelRequestRateLimitEnabled, setting.ModelRequestRateLimitDurationMinutes = true, 1
	setting.ModelRequestRateLimitCount, setting.ModelRequestRateLimitSuccessCount = 0, 100
	setting.ModelRequestRateLimitGroup = map[string][2]int{"default": {0, 3}, "vip": {0, 1}}
	seedLimitedPlayground := httptest.NewRequest(http.MethodPost, "/pg/chat/completions", strings.NewReader(playgroundBody))
	seedLimitedPlayground.Header.Set("Content-Type", "application/json")
	seedLimitedPlayground.Header.Set("Authorization", "Bearer "+customers[0].access)
	seedLimitedResponse := httptest.NewRecorder()
	send(seedLimitedResponse, seedLimitedPlayground)
	require.Equal(t, http.StatusOK, seedLimitedResponse.Code, seedLimitedResponse.Body.String())
	require.Eventually(t, func() bool { return gopool.WorkerCount() == 0 }, 5*time.Second, time.Millisecond)
	var secondPlaygroundBudget model.UpstreamBudget
	require.NoError(t, model.DB.First(&secondPlaygroundBudget, "channel_id = ?", channel.Id).Error)
	require.EqualValues(t, 20, secondPlaygroundBudget.ChargedMicros)
	require.EqualValues(t, 2, budgetCalls.Load())
	playgroundVIPBody := strings.Replace(playgroundBody, `"model":`, `"group":"vip","model":`, 1)
	beforeVIPRequests := budgetCalls.Load()
	vipRequest := httptest.NewRequest(http.MethodPost, "/pg/chat/completions", strings.NewReader(playgroundVIPBody))
	vipRequest.Header.Set("Content-Type", "application/json")
	vipRequest.Header.Set("Authorization", "Bearer "+customers[0].access)
	vipResponse := httptest.NewRecorder()
	send(vipResponse, vipRequest)
	require.Equal(t, http.StatusOK, vipResponse.Code, vipResponse.Body.String())
	require.Eventually(t, func() bool { return gopool.WorkerCount() == 0 }, 5*time.Second, time.Millisecond)
	limitedVIP := httptest.NewRequest(http.MethodPost, "/pg/chat/completions", strings.NewReader(playgroundVIPBody))
	limitedVIP.Header.Set("Content-Type", "application/json")
	limitedVIP.Header.Set("Authorization", "Bearer "+customers[0].access)
	limitedVIPResponse := httptest.NewRecorder()
	send(limitedVIPResponse, limitedVIP)
	require.Equal(t, http.StatusTooManyRequests, limitedVIPResponse.Code)
	require.Equal(t, beforeVIPRequests+1, budgetCalls.Load(), "selected VIP group limit rejects before Mock upstream dispatch")
	unauthorizedGroup := strings.Replace(playgroundBody, `"model":`, `"group":"not-authorized","model":`, 1)
	beforeUnauthorizedGroup := budgetCalls.Load()
	unauthorizedRequest := httptest.NewRequest(http.MethodPost, "/pg/chat/completions", strings.NewReader(unauthorizedGroup))
	unauthorizedRequest.Header.Set("Content-Type", "application/json")
	unauthorizedRequest.Header.Set("Authorization", "Bearer "+customers[0].access)
	unauthorizedResponse := httptest.NewRecorder()
	send(unauthorizedResponse, unauthorizedRequest)
	require.Equal(t, http.StatusForbidden, unauthorizedResponse.Code)
	require.Equal(t, beforeUnauthorizedGroup, budgetCalls.Load(), "unauthorized group rejects before Mock upstream dispatch")
	// The ordinary API key continues to use its token's default group policy.
	for range 2 {
		defaultAPIRequest := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(playgroundBody))
		defaultAPIRequest.Header.Set("Content-Type", "application/json")
		defaultAPIRequest.Header.Set("Authorization", "Bearer "+customers[0].key)
		defaultAPIResponse := httptest.NewRecorder()
		send(defaultAPIResponse, defaultAPIRequest)
		require.Equal(t, http.StatusOK, defaultAPIResponse.Code, defaultAPIResponse.Body.String())
	}
	limitedDefaultAPI := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(playgroundBody))
	limitedDefaultAPI.Header.Set("Content-Type", "application/json")
	limitedDefaultAPI.Header.Set("Authorization", "Bearer "+customers[0].key)
	limitedDefaultAPIResponse := httptest.NewRecorder()
	send(limitedDefaultAPIResponse, limitedDefaultAPI)
	require.Equal(t, http.StatusTooManyRequests, limitedDefaultAPIResponse.Code)
	require.Equal(t, beforeUnauthorizedGroup+2, budgetCalls.Load(), "default API key policy remains separate from the selected Playground VIP policy")
	beforeLimitedPlayground := budgetCalls.Load()
	limitedBody := httptest.NewRequest(http.MethodPost, "/pg/chat/completions", strings.NewReader(playgroundBody))
	limitedBody.Header.Set("Content-Type", "application/json")
	limitedBody.Header.Set("Authorization", "Bearer "+customers[0].access)
	limitedResponse := httptest.NewRecorder()
	send(limitedResponse, limitedBody)
	require.Equal(t, http.StatusTooManyRequests, limitedResponse.Code)
	require.Equal(t, beforeLimitedPlayground, budgetCalls.Load(), "group success-rate limit denies before upstream dispatch")
	setting.ModelRequestRateLimitEnabled = false
	budgetBeforeDenial := model.UpstreamBudget{}
	require.NoError(t, model.DB.First(&budgetBeforeDenial, "channel_id = ?", channel.Id).Error)
	budgetBeforeDenial.LimitMicros = budgetBeforeDenial.ChargedMicros
	require.NoError(t, model.ConfigureUpstreamBudget(context.Background(), model.DB, budgetBeforeDenial, budgetBeforeDenial.Revision))
	beforeBudgetDenied := budgetCalls.Load()
	var userBeforeBudgetDenied model.User
	require.NoError(t, model.DB.First(&userBeforeBudgetDenied, customers[0].user.Id).Error)
	deniedPlayground := httptest.NewRequest(http.MethodPost, "/pg/chat/completions", strings.NewReader(playgroundBody))
	deniedPlayground.Header.Set("Content-Type", "application/json")
	deniedPlayground.Header.Set("Authorization", "Bearer "+customers[0].access)
	deniedResponse := httptest.NewRecorder()
	send(deniedResponse, deniedPlayground)
	require.GreaterOrEqual(t, deniedResponse.Code, http.StatusBadRequest)
	require.Equal(t, beforeBudgetDenied, budgetCalls.Load(), "exhausted upstream budget denies before the OpenAI mock")
	require.Eventually(t, func() bool { return gopool.WorkerCount() == 0 }, 5*time.Second, time.Millisecond)
	var afterBudgetDenied model.User
	require.NoError(t, model.DB.First(&afterBudgetDenied, customers[0].user.Id).Error)
	require.Equal(t, userBeforeBudgetDenied.Quota, afterBudgetDenied.Quota, "denied Playground pre-consumption is refunded")
	budgetBeforeDenial.LimitMicros = 100
	require.NoError(t, model.ConfigureUpstreamBudget(context.Background(), model.DB, budgetBeforeDenial, budgetBeforeDenial.Revision+1))
	require.NoError(t, store.SetStatus(context.Background(), credentials.Principal{TenantID: "default", UserID: "synthetic-admin", PlatformOperator: true}, head.ID, head.Revision, "revoked"))
	beforeRevoked := budgetCalls.Load()
	revokedPlayground := httptest.NewRequest(http.MethodPost, "/pg/chat/completions", strings.NewReader(playgroundBody))
	revokedPlayground.Header.Set("Content-Type", "application/json")
	revokedPlayground.Header.Set("Authorization", "Bearer "+customers[0].access)
	revokedResponse := httptest.NewRecorder()
	send(revokedResponse, revokedPlayground)
	require.GreaterOrEqual(t, revokedResponse.Code, http.StatusBadRequest)
	require.Equal(t, beforeRevoked, budgetCalls.Load(), "revoked credentials deny before the OpenAI mock")
	// Close the fixture's registration window and prove rejection before return.
	common.RegisterEnabled, common.PasswordRegisterEnabled = false, false
	require.Equal(t, false, api("POST", "/api/user/register", "", map[string]any{"username": "c1-closed", "password": "Synthetic-C1-Only!2026"})["success"])
	t.Log("success charge/refund; zero-wallet blocked before upstream; cross-user token/log/wallet isolation; supplier credential API denied; Playground wallet charge and user/group rate limit passed; registration closed")
}
