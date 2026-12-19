// Copyright (c) QuantumNous and contributors.
package router

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/service/authz"
	"github.com/QuantumNous/new-api/service/credentials"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/bytedance/gopkg/util/gopool"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestChannelKeySecurityDatabaseMatrix(t *testing.T) {
	for _, kind := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(kind, func(t *testing.T) {
			db := setupUpstreamBudgetDB(t, kind)
			require.NoError(t, db.AutoMigrate(&model.Ability{}, &model.User{}, &model.UserSession{}, &model.UserAccessToken{}, &model.AuditLog{}, &model.CasbinRule{}, &model.AuthzRole{}))
			if kind == "postgres" {
				// Initialize host column quoting as real PostgreSQL startup does.
				// setupUpstreamBudgetDB replaces a SQLite fixture's connection, so
				// changing only its dialect flags leaves the old quoted key name.
				t.Setenv("SQL_DSN", "postgres://postgres:synthetic-test-only@127.0.0.1:25436/credential_test?sslmode=disable")
				require.NoError(t, model.OpenPreparedDB())
				connection, err := model.DB.DB()
				require.NoError(t, err)
				require.NoError(t, connection.Close())
				model.DB = db
			}
			require.NoError(t, authz.Init(db))
			oldMaster, oldSecret, oldMemory := common.IsMasterNode, common.SessionSecret, common.MemoryCacheEnabled
			common.IsMasterNode, common.SessionSecret, common.MemoryCacheEnabled = true, "synthetic-key-security-session", true
			t.Cleanup(func() {
				common.IsMasterNode, common.SessionSecret, common.MemoryCacheEnabled = oldMaster, oldSecret, oldMemory
			})
			tokens := map[int]string{}
			for _, role := range []int{1, 10, 100} {
				u := model.User{Username: fmt.Sprintf("key-security-%d", role), Role: role, Status: 1, AuthVersion: 1, Group: "default", AffCode: fmt.Sprintf("keys-%d", role)}
				require.NoError(t, db.Create(&u).Error)
				t.Cleanup(func() { db.Delete(&u) })
				login, err := service.CreateLoginSession(u.Id, "synthetic", "127.0.0.1", "synthetic")
				require.NoError(t, err)
				tokens[role] = login.AccessToken
			}
			installBudgetTestCredential(t, db, 123)
			api := gin.New()
			registerChannelRoutes(api.Group("/api"))
			request := func(role int, method, path string, body any) *httptest.ResponseRecorder {
				data, err := common.Marshal(body)
				require.NoError(t, err)
				r := httptest.NewRequest(method, path, strings.NewReader(string(data)))
				r.Header.Set("Content-Type", "application/json")
				if role != 0 {
					r.Header.Set("Authorization", "Bearer "+tokens[role])
				}
				w := httptest.NewRecorder()
				api.ServeHTTP(w, r)
				assert.NotContains(t, w.Body.String(), "synthetic-slot-one")
				assert.NotContains(t, w.Body.String(), "synthetic-slot-two")
				assert.NotContains(t, w.Body.String(), "synthetic-rotated-one")
				assert.NotContains(t, w.Body.String(), "synthetic-rotated-two")
				return w
			}
			t.Run("managed supplier catalog", func(t *testing.T) {
				testManagedSupplierCatalog(t, db, request)
			})
			input := map[string]any{"mode": "multi_to_single", "multi_key_mode": "polling", "channel": map[string]any{"name": "key-security-channel", "type": 1, "key": "synthetic-slot-one\nsynthetic-slot-two", "models": "synthetic-model", "group": "default", "status": 1}}
			for _, role := range []int{0, 1, 10} {
				w := request(role, "POST", "/api/channel/", input)
				want := 403
				if role == 0 {
					want = 401
				}
				assert.Equal(t, want, w.Code)
			}
			w := request(100, "POST", "/api/channel/", input)
			require.Equal(t, 200, w.Code, w.Body.String())
			require.Contains(t, w.Body.String(), `"success":true`)
			var ch model.Channel
			require.NoError(t, db.Where("name = ?", "key-security-channel").First(&ch).Error)
			t.Cleanup(func() {
				db.Where("channel_id = ?", ch.Id).Delete(&model.Ability{})
				db.Delete(&ch)
				model.InitChannelCache()
			})
			assert.Empty(t, ch.Key)
			assert.NotEmpty(t, ch.CredentialRef)
			assert.Equal(t, common.ChannelStatusManuallyDisabled, ch.Status)
			assert.Equal(t, 2, ch.ChannelInfo.MultiKeySize)
			for _, mode := range []string{"single", "batch"} {
				setting := `{"force_format":false,"thinking_to_content":false,"proxy":"","pass_through_body_enabled":false,"responses_websocket_enabled":false,"system_prompt":"","system_prompt_override":false}`
				settings := `{"allow_service_tier":false,"disable_store":false,"allow_safety_identifier":false,"allow_include_obfuscation":false,"allow_inference_geo":false,"disable_task_polling_sleep":false,"upstream_model_update_check_enabled":false,"upstream_model_update_auto_sync_enabled":false,"upstream_model_update_ignored_models":[],"upstream_model_update_last_detected_models":[],"upstream_model_update_last_check_time":0}`
				key := "synthetic-create-one"
				want := 1
				if mode == "batch" {
					key += "\nsynthetic-create-two"
					want = 2
				}
				body := map[string]any{"mode": mode, "channel": map[string]any{"name": "key-security-" + mode, "type": 1, "key": key, "models": "synthetic-other", "group": "default", "setting": setting, "settings": settings}}
				w := request(100, "POST", "/api/channel/", body)
				require.Equal(t, 200, w.Code, w.Body.String())
				require.Contains(t, w.Body.String(), `"success":true`)
				var created []model.Channel
				require.NoError(t, db.Where("name = ?", "key-security-"+mode).Find(&created).Error)
				require.Len(t, created, want)
				for _, item := range created {
					assert.Empty(t, item.Key)
					assert.NotEmpty(t, item.CredentialRef)
					assert.Equal(t, common.ChannelStatusManuallyDisabled, item.Status)
					t.Cleanup(func() { db.Where("channel_id = ?", item.Id).Delete(&model.Ability{}); db.Delete(&item) })
				}
			}
			for _, target := range []string{"http://example.invalid", "https://user:synthetic-password@example.invalid", "https://example.invalid?key=synthetic-query"} {
				w := request(100, "POST", "/api/channel/", map[string]any{"mode": "single", "channel": map[string]any{"name": "rejected-target", "type": 1, "key": "synthetic-only", "models": "synthetic-model", "base_url": target}})
				assert.Equal(t, 503, w.Code)
			}
			input["batch_add_set_key_prefix_2_name"] = true
			w = request(100, "POST", "/api/channel/", input)
			assert.Equal(t, 503, w.Code, "secret prefix naming must fail before persistence")
			delete(input, "batch_add_set_key_prefix_2_name")
			previousResolver := service.SetChannelCredentialResolver(nil)
			w = request(100, "POST", "/api/channel/", input)
			assert.Equal(t, 503, w.Code, "missing vault never falls back to plaintext")
			service.SetChannelCredentialResolver(previousResolver)
			for _, path := range []string{"", fmt.Sprint(ch.Id), "credentials/channel/" + fmt.Sprint(ch.Id)} {
				w := request(100, "GET", "/api/channel/"+path, nil)
				assert.Equal(t, 200, w.Code)
			}
			for _, path := range []string{fmt.Sprint(ch.Id) + "/key", "copy/" + fmt.Sprint(ch.Id)} {
				w := request(100, "POST", "/api/channel/"+path, map[string]any{})
				assert.NotContains(t, w.Body.String(), `"success":true`)
			}
			// The existing revision-fenced management endpoint rotates the whole
			// bundle; slot count and a revoked head cannot be bypassed.
			credentialPath := "/api/channel/credentials/" + ch.CredentialRef
			w = request(100, "PUT", credentialPath, map[string]any{"revision": 1, "key": "synthetic-wrong-slot-count"})
			assert.Equal(t, 503, w.Code)
			w = request(100, "PUT", credentialPath, map[string]any{"revision": 1, "key": "synthetic-rotated-one\nsynthetic-rotated-two"})
			require.Equal(t, 200, w.Code, w.Body.String())
			w = request(100, "PUT", credentialPath, map[string]any{"revision": 1, "key": "synthetic-slot-one\nsynthetic-slot-two"})
			assert.Equal(t, 409, w.Code)
			_, err := model.SetChannelOverallStatus([]int{ch.Id}, common.ChannelStatusEnabled, "synthetic test")
			require.NoError(t, err)
			for i, want := range []string{"synthetic-rotated-one", "synthetic-rotated-two", "synthetic-rotated-one"} {
				cached, err := model.CacheGetChannel(ch.Id)
				require.NoError(t, err)
				assert.Empty(t, cached.Key)
				assert.Empty(t, cached.Keys)
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
				resolved, err := service.BindChannelCredentialRequest(c, cached, 123)
				require.NoError(t, err)
				key, index, apiErr := resolved.GetNextEnabledKey()
				require.Nil(t, apiErr)
				assert.Equal(t, want, key)
				assert.Equal(t, i%2, index)
				service.ReleaseChannelCredentialRequest(c)
			}
			// Exercise the actual token-authenticated relay and a loopback HTTP
			// server, not just resolver helpers. No external target is contacted.
			var calls atomic.Int64
			var fail atomic.Bool
			mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				assert.Contains(t, []string{"Bearer synthetic-rotated-one", "Bearer synthetic-rotated-two", "Bearer synthetic-create-one"}, r.Header.Get("Authorization"))
				w.Header().Set("Content-Type", "application/json")
				if fail.Load() && strings.Contains(r.Header.Get("Authorization"), "synthetic-rotated-") {
					key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
					w.WriteHeader(500)
					data, _ := common.Marshal(map[string]any{"error": map[string]any{"message": "mock echoed " + key, "type": "upstream_error", "code": key, "metadata": map[string]any{"key": key}}})
					_, _ = w.Write(data)
					return
				}
				_, _ = w.Write([]byte(`{"id":"synthetic","object":"chat.completion","model":"synthetic-model","choices":[{"index":0,"message":{"role":"assistant","content":"mock"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`))
			}))
			t.Cleanup(mock.Close)
			require.NoError(t, db.Model(&ch).Update("base_url", mock.URL).Error)
			require.NoError(t, model.InitChannelCache())
			require.NoError(t, db.AutoMigrate(&model.Token{}, &model.Log{}, &model.UserSubscription{}, &model.SubscriptionPlan{}, &model.SubscriptionPreConsumeRecord{}, &model.Option{}))
			client := model.User{Username: "synthetic-key-relay", Role: 1, Status: 1, Group: "default", Quota: 1000000, AffCode: "key-relay"}
			require.NoError(t, db.Create(&client).Error)
			t.Cleanup(func() { db.Delete(&client) })
			token := model.Token{UserId: client.Id, Key: "synthetickeyrelay", Status: 1, ExpiredTime: -1, RemainQuota: 1000000}
			require.NoError(t, db.Create(&token).Error)
			t.Cleanup(func() { db.Delete(&token) })
			previousPrices, previousBatch := ratio_setting.ModelPrice2JSONString(), common.BatchUpdateEnabled
			require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"synthetic-model":0.002}`))
			common.BatchUpdateEnabled = false
			t.Cleanup(func() {
				ratio_setting.UpdateModelPriceByJSONString(previousPrices)
				common.BatchUpdateEnabled = previousBatch
			})
			service.InitHttpClient()
			SetRelayRouter(api)
			t.Cleanup(func() {
				require.Eventually(t, func() bool { return gopool.WorkerCount() == 0 }, 5*time.Second, time.Millisecond)
			})
			relay := func() *httptest.ResponseRecorder {
				r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"synthetic-model","messages":[{"role":"user","content":"mock"}],"max_tokens":8}`))
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("Authorization", "Bearer "+token.Key)
				w := httptest.NewRecorder()
				api.ServeHTTP(w, r)
				return w
			}
			for range 2 {
				w := relay()
				require.Equal(t, 200, w.Code, w.Body.String())
			}
			assert.EqualValues(t, 2, calls.Load())
			require.Error(t, model.DisableManagedChannelSlot(ch.Id, ch.CredentialRef, 1, 0), "an old credential failure cannot disable a replacement")
			require.NoError(t, model.DisableManagedChannelSlot(ch.Id, ch.CredentialRef, 2, 0))
			w = relay()
			require.Equal(t, 200, w.Code, w.Body.String())
			assert.EqualValues(t, 3, calls.Load())
			previousRetries, previousDisable := common.RetryTimes, common.AutomaticDisableChannelEnabled
			t.Cleanup(func() { common.RetryTimes, common.AutomaticDisableChannelEnabled = previousRetries, previousDisable })
			common.RetryTimes, common.AutomaticDisableChannelEnabled = 0, false
			fail.Store(true)
			w = relay()
			assert.Equal(t, 500, w.Code, w.Body.String())
			assert.NotContains(t, w.Body.String(), "synthetic-rotated-two")
			require.Eventually(t, func() bool { return gopool.WorkerCount() == 0 }, 5*time.Second, time.Millisecond)
			var logs []model.Log
			require.NoError(t, db.Where("channel_id = ?", ch.Id).Find(&logs).Error)
			for _, log := range logs {
				data, err := common.Marshal(log)
				require.NoError(t, err)
				assert.NotContains(t, string(data), "synthetic-rotated-two")
			}
			var fallback model.Channel
			require.NoError(t, db.Where("name = ?", "key-security-single").First(&fallback).Error)
			fallback.Models, fallback.Status, fallback.BaseURL = "synthetic-model", common.ChannelStatusEnabled, &mock.URL
			require.NoError(t, db.Model(&fallback).Updates(map[string]any{"models": fallback.Models, "status": fallback.Status, "base_url": mock.URL}).Error)
			require.NoError(t, fallback.UpdateAbilities(db))
			require.NoError(t, db.Model(&ch).Update("priority", 10).Error)
			require.NoError(t, model.InitChannelCache())
			common.RetryTimes = 1
			w = relay()
			require.Equal(t, 200, w.Code, w.Body.String())
			assert.EqualValues(t, 6, calls.Load(), "failed encrypted primary retries through the encrypted fallback")
			_, err = model.SetChannelOverallStatus([]int{fallback.Id}, common.ChannelStatusManuallyDisabled, "synthetic fallback done")
			require.NoError(t, err)
			common.RetryTimes, common.AutomaticDisableChannelEnabled = previousRetries, previousDisable
			fail.Store(false)
			_, err = model.SetChannelOverallStatus([]int{ch.Id}, common.ChannelStatusManuallyDisabled, "synthetic disable")
			require.NoError(t, err)
			w = relay()
			assert.Equal(t, 503, w.Code)
			assert.EqualValues(t, 6, calls.Load(), "disabled channel never reaches upstream")
			_, err = model.SetChannelOverallStatus([]int{ch.Id}, common.ChannelStatusEnabled, "synthetic enable")
			require.NoError(t, err)
			w = request(100, "POST", credentialPath+"/status", map[string]any{"revision": 2, "status": "revoked"})
			require.Equal(t, 200, w.Code)
			w = relay()
			assert.Equal(t, 503, w.Code, w.Body.String())
			assert.EqualValues(t, 6, calls.Load(), "revoked request never reaches the mock upstream")
			w = request(100, "PUT", credentialPath, map[string]any{"revision": 3, "key": "synthetic-slot-one\nsynthetic-slot-two"})
			assert.Equal(t, 503, w.Code)
			w = request(100, "POST", credentialPath+"/status", map[string]any{"revision": 3, "status": "active"})
			assert.Equal(t, 503, w.Code)
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
			_, err = service.BindChannelCredentialRequest(c, &ch, 123)
			assert.Error(t, err)
			// A failed encrypted write leaves no channel or plaintext fallback.
			require.NoError(t, db.Callback().Create().Before("gorm:create").Register("key-security-failure", func(tx *gorm.DB) {
				if tx.Statement.Table == "supplier_credential_access_events" {
					tx.AddError(errors.New("synthetic database failure"))
				}
			}))
			w = request(100, "POST", "/api/channel/", input)
			assert.Equal(t, 503, w.Code)
			require.NoError(t, db.Callback().Create().Remove("key-security-failure"))
			var count int64
			require.NoError(t, db.Model(&model.Channel{}).Where("name = ?", ch.Name).Count(&count).Error)
			assert.EqualValues(t, 1, count)
			var versions []credentials.StoredVersion
			require.NoError(t, db.Where("credential_id = ?", ch.CredentialRef).Find(&versions).Error)
			for _, version := range versions {
				assert.NotContains(t, version.Envelope, "synthetic-slot-one")
			}
			assert.Equal(t, constant.ChannelTypeOpenAI, ch.Type)
		})
	}
}

// TestChannelKeySecurityConfigReadDatabaseMatrix follows real management routes
// with synthetic historical configs; ChannelRead must not imply secret_view.
func TestChannelKeySecurityConfigReadDatabaseMatrix(t *testing.T) {
	for _, kind := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(kind, func(t *testing.T) {
			db := setupUpstreamBudgetDB(t, kind)
			require.NoError(t, db.AutoMigrate(&model.User{}, &model.UserSession{}, &model.UserAccessToken{}, &model.AuditLog{}, &model.Option{}, &model.Ability{}, &model.CasbinRule{}, &model.AuthzRole{}))
			if kind == "postgres" {
				t.Setenv("SQL_DSN", "postgres://postgres:synthetic-test-only@127.0.0.1:25436/credential_test?sslmode=disable")
				require.NoError(t, model.OpenPreparedDB())
				conn, err := model.DB.DB()
				require.NoError(t, err)
				require.NoError(t, conn.Close())
				model.DB = db
			}

			oldMaster, oldSecret, oldMemory := common.IsMasterNode, common.SessionSecret, common.MemoryCacheEnabled
			common.IsMasterNode, common.SessionSecret, common.MemoryCacheEnabled = true, "synthetic-config-read-session", false
			require.NoError(t, authz.Init(db))
			t.Cleanup(func() {
				common.IsMasterNode, common.SessionSecret, common.MemoryCacheEnabled = oldMaster, oldSecret, oldMemory
			})
			tokens := map[string]string{}
			users := map[string]model.User{}
			for _, name := range []string{"admin", "reader", "writer", "root", "user"} {
				role := common.RoleAdminUser
				if name == "root" {
					role = common.RoleRootUser
				}
				if name == "user" {
					role = common.RoleCommonUser
				}
				u := model.User{Username: "synthetic-config-" + name, Role: role, Status: 1, AuthVersion: 1, Group: "default", AffCode: "config-" + name}
				require.NoError(t, db.Create(&u).Error)
				t.Cleanup(func() { db.Delete(&u) })
				login, err := service.CreateLoginSession(u.Id, "synthetic", "127.0.0.1", "synthetic")
				require.NoError(t, err)
				users[name] = u
				tokens[name] = login.AccessToken
			}
			require.NoError(t, authz.SetUserPermissions(users["reader"].Id, authz.PermissionsMap{authz.ResourceChannel: {authz.ActionSecretView: true}}))
			require.NoError(t, authz.SetUserPermissions(users["writer"].Id, authz.PermissionsMap{authz.ResourceChannel: {authz.ActionSensitiveWrite: true, authz.ActionSecretView: false}}))
			engine := gin.New()
			registerChannelRoutes(engine.Group("/api"))
			request := func(actor, method, path string, body any) *httptest.ResponseRecorder {
				data, err := common.Marshal(body)
				require.NoError(t, err)
				r := httptest.NewRequest(method, path, strings.NewReader(string(data)))
				r.Header.Set("Content-Type", "application/json")
				if actor != "" {
					r.Header.Set("Authorization", "Bearer "+tokens[actor])
				}
				w := httptest.NewRecorder()
				engine.ServeHTTP(w, r)
				return w
			}
			for _, managed := range []bool{false, true} {
				label := fmt.Sprintf("historical-config-%t", managed)
				header := `{"X-Custom-Auth":"synthetic-config-header"}`
				setting := `{"proxy":"http://user:synthetic-proxy-password@proxy.invalid:8080","opaque":"synthetic-config-setting"}`
				param := `{"opaque":"synthetic-config-param"}`
				base := "https://provider.invalid/synthetic-base-credential"
				org := "synthetic-config-organization"
				tag := label
				ch := model.Channel{Name: label, Type: constant.ChannelTypeAnthropic, Key: "synthetic-config-key", Status: 1, Models: "synthetic-model", Group: "default", Tag: &tag, BaseURL: &base, OpenAIOrganization: &org, HeaderOverride: &header, ParamOverride: &param, Setting: &setting, Other: "synthetic-config-other", OtherSettings: `{"opaque":"synthetic-config-settings"}`, OtherInfo: `{"status_reason":"synthetic-config-diagnostic"}`}
				ch.ChannelInfo.MultiKeyDisabledReason = map[int]string{0: "synthetic-stale-slot-reason"}
				if managed {
					ch.CredentialRef = "synthetic-config-reference"
					ch.Key = ""
				}
				require.NoError(t, db.Create(&ch).Error)
				t.Cleanup(func() { db.Delete(&ch); db.Where("channel_id = ?", ch.Id).Delete(&model.Ability{}) })
				markers := []string{"synthetic-config-header", "synthetic-proxy-password", "synthetic-config-setting", "synthetic-config-param", "synthetic-base-credential", "synthetic-config-organization", "synthetic-config-other", "synthetic-config-diagnostic"}
				for _, actor := range []string{"admin", "writer", "reader", "root"} {
					for _, path := range []string{fmt.Sprintf("/api/channel/%d", ch.Id), "/api/channel/?page_size=100", "/api/channel/?tag_mode=true&page_size=100", "/api/channel/search?keyword=" + label, "/api/channel/search?tag_mode=true&keyword=" + label} {
						w := request(actor, "GET", path, nil)
						require.Equal(t, 200, w.Code, "actor=%s path=%s body=%s", actor, path, w.Body.String())
						var result map[string]any
						require.NoError(t, common.Unmarshal(w.Body.Bytes(), &result))
						require.Equal(t, true, result["success"], w.Body.String())
						require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
						assert.NotContains(t, w.Body.String(), "synthetic-stale-slot-reason")
						visible := actor == "reader" || actor == "root"
						leaked := 0
						for _, secret := range markers {
							if strings.Contains(w.Body.String(), secret) {
								leaked++
							}
							if visible {
								assert.Contains(t, w.Body.String(), secret)
							} else {
								assert.NotContains(t, w.Body.String(), secret)
							}
						}
						assert.NotContains(t, w.Body.String(), "synthetic-config-key")
						t.Logf("database=%s managed=%t actor=%s path=%s visible_sensitive_markers=%d authorized=%t", kind, managed, actor, path, leaked, visible)
					}
				}
				// A normal routing edit omits secret fields, and must leave their DB values intact.
				w := request("admin", "PUT", "/api/channel/", map[string]any{"id": ch.Id, "type": ch.Type, "name": label + "-renamed", "models": ch.Models, "group": ch.Group})
				var updated map[string]any
				require.NoError(t, common.Unmarshal(w.Body.Bytes(), &updated))
				require.Equal(t, http.StatusOK, w.Code, w.Body.String())
				require.Equal(t, true, updated["success"], w.Body.String())
				assert.NotContains(t, w.Body.String(), "synthetic-config-header")
				if managed {
					w = request("admin", "PUT", "/api/channel/", map[string]any{"id": ch.Id, "key": "synthetic-config-key-replacement"})
					require.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
					assert.Contains(t, w.Body.String(), "MANAGED_CREDENTIAL_OPERATION_UNSUPPORTED")
					assert.NotContains(t, w.Body.String(), "synthetic-config-key-replacement")
				}
				var after model.Channel
				require.NoError(t, db.First(&after, ch.Id).Error)
				assert.Equal(t, ch.HeaderOverride, after.HeaderOverride)
				assert.Equal(t, ch.Setting, after.Setting)
				assert.Equal(t, ch.OtherSettings, after.OtherSettings)
				assert.Equal(t, ch.Key, after.Key)
				if !managed {
					read := request("admin", "GET", fmt.Sprintf("/api/channel/%d", ch.Id), nil)
					var envelope struct {
						Data map[string]any `json:"data"`
					}
					require.NoError(t, common.Unmarshal(read.Body.Bytes(), &envelope))
					snapshot := envelope.Data
					delete(snapshot, "status")
					snapshot["name"] = label + "-snapshot"
					snapshot["setting"] = "{}"
					snapshot["header_override"] = "[redacted]"
					saved := request("root", "PUT", "/api/channel/", snapshot)
					var result map[string]any
					require.NoError(t, common.Unmarshal(saved.Body.Bytes(), &result))
					require.Equal(t, true, result["success"], saved.Body.String())
					require.NoError(t, db.First(&after, ch.Id).Error)
					assert.Equal(t, ch.HeaderOverride, after.HeaderOverride)
					assert.Equal(t, ch.Setting, after.Setting)
					assert.Equal(t, ch.BaseURL, after.BaseURL)
					replacement := `{"X-Custom-Auth":"synthetic-authorized-replacement"}`
					saved = request("root", "PUT", "/api/channel/", map[string]any{"id": ch.Id, "type": ch.Type, "header_override": replacement})
					require.NoError(t, common.Unmarshal(saved.Body.Bytes(), &result))
					require.Equal(t, true, result["success"], saved.Body.String())
					require.NoError(t, db.First(&after, ch.Id).Error)
					assert.Equal(t, replacement, *after.HeaderOverride)
					assert.Contains(t, saved.Body.String(), "synthetic-authorized-replacement")
				}

				for _, actor := range []string{"", "user"} {
					denied := request(actor, "GET", fmt.Sprintf("/api/channel/%d", ch.Id), nil)
					assert.Contains(t, []int{401, 403}, denied.Code)
					assert.NotContains(t, denied.Body.String(), "synthetic-config-header")
				}
			}
			// Exercise the exact no-type PATCH shape produced by the redacted form.
			source := `export const meta = {apiVersion:1,key:"pr48-patch-shape",name:"Patch fixture",version:"1.0.0",author:{name:"Test"},models:["doc"],fetchMode:"per_task"};
export function buildSubmitRequest(){return {};}
export function parseSubmitResponse(){return {};}
export function buildQueryRequest(){return {};}
export function parseTaskResult(){return {};}`
			_, err := jsplugin.DefaultRegistry.Register(source, jsplugin.Options{})
			require.NoError(t, err)
			t.Cleanup(func() { jsplugin.DefaultRegistry.Unregister("pr48-patch-shape") })
			require.NoError(t, authz.SetUserPermissions(users["writer"].Id, authz.PermissionsMap{authz.ResourceTaskPlugin: {authz.ActionBind: true}}))
			for _, kindType := range []int{constant.ChannelTypeAnthropic, constant.ChannelTypeNewAPI, constant.ChannelTypeTaskPlugin} {
				t.Run(fmt.Sprintf("no-type-%d", kindType), func(t *testing.T) {
					base := "https://synthetic.invalid/private-route"
					header := `{"X-Custom-Auth":"synthetic-patch-header"}`
					setting := `{"opaque":"synthetic-patch-setting"}`
					if kindType == constant.ChannelTypeTaskPlugin {
						setting = `{"task_plugin_key":"pr48-patch-shape","opaque":"synthetic-patch-setting"}`
					}
					original := model.Channel{Type: kindType, Name: "before-patch", Models: "doc", Group: "default", Key: "synthetic-patch-key", BaseURL: &base, HeaderOverride: &header, Setting: &setting, Status: 1}
					require.NoError(t, db.Create(&original).Error)
					t.Cleanup(func() { db.Delete(&original); db.Where("channel_id = ?", original.Id).Delete(&model.Ability{}) })
					for _, actor := range []string{"root", "writer"} {
						for _, flag := range []string{"true", "false", "omitted"} {
							body := map[string]any{"id": original.Id, "name": "updated-" + actor + "-" + flag, "models": "doc,doc-v2"}
							if flag != "omitted" {
								body["sensitive_fields_redacted"] = flag == "true"
							}
							w := request(actor, "PUT", "/api/channel/", body)
							var result map[string]any
							require.NoError(t, common.Unmarshal(w.Body.Bytes(), &result))
							assert.Equal(t, true, result["success"], "type=%d actor=%s flag=%s body=%s", kindType, actor, flag, w.Body.String())
							if actor == "writer" {
								assert.NotContains(t, w.Body.String(), "synthetic-patch-key")
								assert.NotContains(t, w.Body.String(), "synthetic-patch-header")
								assert.NotContains(t, w.Body.String(), "synthetic-patch-setting")
							}
							var after model.Channel
							require.NoError(t, db.First(&after, original.Id).Error)
							assert.Equal(t, body["name"], after.Name)
							assert.Equal(t, "doc,doc-v2", after.Models)
							assert.Equal(t, original.Type, after.Type)
							assert.Equal(t, original.Key, after.Key)
							assert.Equal(t, original.HeaderOverride, after.HeaderOverride)
							assert.Equal(t, original.Setting, after.Setting)
							assert.Equal(t, original.BaseURL, after.BaseURL)
						}
					}
					for _, flag := range []string{"true", "false", "omitted"} {
						body := map[string]any{"id": original.Id, "header_override": "{}", "setting": "{}", "base_url": "https://untrusted.invalid/replaced", "key": "synthetic-replacement"}
						if flag != "omitted" {
							body["sensitive_fields_redacted"] = flag == "true"
						}
						// Mixed-case JSON names must not bypass server-side filtering either.
						for _, field := range []string{"key", "header_override", "setting", "base_url"} {
							body[strings.ToUpper(field)] = body[field]
						}
						body["TYPE"] = constant.ChannelTypeAnthropic
						_ = request("writer", "PUT", "/api/channel/", body)
						var after model.Channel
						require.NoError(t, db.First(&after, original.Id).Error)
						assert.Equal(t, original.Type, after.Type, "flag=%s", flag)
						assert.Equal(t, original.Key, after.Key, "flag=%s", flag)
						assert.Equal(t, original.HeaderOverride, after.HeaderOverride, "flag=%s", flag)
						assert.Equal(t, original.Setting, after.Setting, "flag=%s", flag)
						assert.Equal(t, original.BaseURL, after.BaseURL, "flag=%s", flag)
						// Keep cases independent when the old candidate fails this assertion.
						require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", original.Id).Updates(map[string]any{"key": original.Key, "header_override": original.HeaderOverride, "setting": original.Setting, "base_url": original.BaseURL}).Error)
						read := request("writer", "GET", fmt.Sprintf("/api/channel/%d?sensitive_fields_redacted=%s", original.Id, flag), nil)
						assert.NotContains(t, read.Body.String(), "synthetic-patch-key")
						assert.NotContains(t, read.Body.String(), "synthetic-patch-header")
						assert.NotContains(t, read.Body.String(), "synthetic-patch-setting")
					}
					if kindType == constant.ChannelTypeTaskPlugin {
						w := request("admin", "PUT", "/api/channel/", map[string]any{"id": original.Id, "name": "must-not-bind-bypass", "sensitive_fields_redacted": true})
						var result map[string]any
						require.NoError(t, common.Unmarshal(w.Body.Bytes(), &result))
						assert.Equal(t, false, result["success"], "omitting type must not bypass task_plugin.bind")
					}
					if kindType != constant.ChannelTypeAnthropic {
						body := map[string]any{"id": original.Id}
						if kindType == constant.ChannelTypeTaskPlugin {
							body["setting"] = "{}"
						} else {
							body["base_url"] = ""
						}
						w := request("root", "PUT", "/api/channel/", body)
						var result map[string]any
						require.NoError(t, common.Unmarshal(w.Body.Bytes(), &result))
						assert.Equal(t, false, result["success"], "omitting type must not bypass real type validation")
						var after model.Channel
						require.NoError(t, db.First(&after, original.Id).Error)
						assert.Equal(t, original.Setting, after.Setting)
						assert.Equal(t, original.BaseURL, after.BaseURL)
					}
				})
			}
			// Permissions are checked again even when the same login token is reused.
			require.NoError(t, authz.SetUserPermissions(users["reader"].Id, authz.PermissionsMap{authz.ResourceChannel: {authz.ActionSecretView: false}}))
			w := request("reader", "GET", "/api/channel/?page_size=100", nil)
			assert.NotContains(t, w.Body.String(), "synthetic-config-header")
		})
	}
}

func testManagedSupplierCatalog(t *testing.T, db *gorm.DB, request func(int, string, string, any) *httptest.ResponseRecorder) {
	t.Helper()
	const origin = "https://catalog.invalid"
	const preview = "/api/channel/fetch_models"
	t.Setenv("MANAGED_RESPONSES_ORIGIN", origin)
	service.InitHttpClient()
	client := service.GetSSRFProtectedHTTPClient()
	oldTransport := client.Transport
	t.Cleanup(func() { client.Transport = oldTransport })
	calls := 0
	status := http.StatusOK
	const catalog = `{"data":[{"id":"model-a"},{"id":"model-b"},{"id":"model-b"},{"id":"model-c"},{"id":"unpriced"},{"id":"unreviewed"}]}`
	body := catalog
	client.Transport = pilotTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		require.Equal(t, http.MethodGet, req.Method)
		require.Equal(t, origin+"/v1/models", req.URL.String())
		require.True(t, req.Header.Get("Authorization") == "Bearer synthetic-catalog-key")
		require.Nil(t, req.Body)
		return &http.Response{StatusCode: status, Header: http.Header{"Location": {"https://wrong.invalid/"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	data := map[string]any{"base_url": origin, "type": constant.ChannelTypeOpenAI, "key": "synthetic-catalog-key"}
	for _, role := range []int{0, 1, 10} {
		w := request(role, http.MethodPost, preview, data)
		require.Contains(t, []int{401, 403}, w.Code)
	}
	for k, v := range map[string]any{"channel_id": 1, "header_override": "{}", "proxy": "https://wrong.invalid", "advanced_custom": "{}"} {
		data[k] = v
		w := request(100, http.MethodPost, preview, data)
		assert.NotContains(t, w.Body.String(), `"success":true`)
		delete(data, k)
	}
	data["base_url"] = "https://wrong.invalid"
	require.NotContains(t, request(100, http.MethodPost, preview, data).Body.String(), `"success":true`)
	data["base_url"] = origin
	require.Zero(t, calls)
	w := request(100, http.MethodPost, preview, data)
	require.JSONEq(t, `{"success":true,"message":"","data":["model-a","model-b","model-c","unpriced","unreviewed"]}`, w.Body.String())
	require.Equal(t, 1, calls)
	data["name"], data["models"], data["group"] = "synthetic-catalog", "model-a", "default"
	data["settings"] = `{"upstream_model_update_check_enabled":true,"upstream_model_update_auto_sync_enabled":true}`
	w = request(100, http.MethodPost, "/api/channel/", map[string]any{"mode": "single", "channel": data})
	require.Contains(t, w.Body.String(), `"success":true`)
	var ch model.Channel
	require.NoError(t, db.Where("name = ?", data["name"]).First(&ch).Error)
	require.Empty(t, ch.Key)
	require.NotEmpty(t, ch.CredentialRef)
	require.Equal(t, common.ChannelStatusManuallyDisabled, ch.Status)
	require.NoError(t, db.AutoMigrate(&model.UpstreamBudget{}, &model.UpstreamCostReservation{}))
	t.Cleanup(func() {
		require.NoError(t, db.Where("channel_id = ?", ch.Id).Delete(&model.Ability{}).Error)
		require.NoError(t, db.Where("channel_id = ?", ch.Id).Delete(&model.UpstreamBudget{}).Error)
		require.NoError(t, db.Delete(&ch).Error)
	})
	path := fmt.Sprintf("%s/%d", preview, ch.Id)
	for _, role := range []int{0, 1} {
		require.Contains(t, []int{401, 403}, request(role, http.MethodGet, path, nil).Code)
	}
	require.Equal(t, 1, calls)
	w = request(100, http.MethodGet, path, nil)
	require.Contains(t, w.Body.String(), `"model-b"`)
	require.NotContains(t, w.Body.String(), "synthetic-catalog-key")
	for _, bad := range []struct {
		code int
		data string
	}{
		{302, catalog}, {500, "synthetic-catalog-key"}, {200, `{"data":[]}`}, {200, `{"data":[{"id":"a,b"}]}`},
		{200, `{"data":[{"id":"synthetic-catalog-key"}]}`}, {200, catalog + strings.Repeat(" ", 1<<20)},
	} {
		status, body = bad.code, bad.data
		before := calls
		w = request(100, http.MethodGet, path, nil)
		assert.NotContains(t, w.Body.String(), `"success":true`)
		assert.NotContains(t, w.Body.String(), "synthetic-catalog-key")
		require.Equal(t, before+1, calls)
	}
	status, body = http.StatusOK, catalog
	const updates = "/api/channel/upstream_updates/"
	selection := map[string]any{"id": ch.Id, "add_models": []string{"model-b", "model-c", "unpriced", "unreviewed"}}
	w = request(100, http.MethodPost, updates+"detect", selection)
	require.Contains(t, w.Body.String(), `"success":true`)
	w = request(100, http.MethodPost, updates+"apply", selection)
	require.Contains(t, w.Body.String(), `"models":"model-a"`)
	p := map[string]any{"model": "model-a", "provider": model.ResponsesBudgetProvider, "expected_revision": 0, "enabled": true, "ceiling_confirmed": true, "cost_basis": "synthetic cost basis for all models", "limit_micros": 100, "attempt_ceiling_micros": 10, "max_request_bytes": 4096, "max_output_tokens": 64, "valid_until": time.Now().Unix() + 3600, "additional_model_ceilings": map[string]int{"model-b": 20, "model-c": 30, "unpriced": 40}}
	w = request(100, http.MethodPut, fmt.Sprintf("/api/channel/%d/upstream-budget", ch.Id), p)
	require.Equal(t, 200, w.Code, w.Body.String())
	prices := ratio_setting.ModelPrice2JSONString()
	t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(prices)) })
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"model-b":1,"model-c":1,"unreviewed":1}`))
	w = request(100, http.MethodPost, updates+"apply", selection)
	require.Contains(t, w.Body.String(), `"added_models":["model-b","model-c"]`)
	require.Contains(t, w.Body.String(), `"remaining_models":["unpriced","unreviewed"]`)
	require.NoError(t, db.First(&ch, ch.Id).Error)
	assert.Equal(t, "model-a,model-b,model-c", ch.Models)
	assert.Equal(t, "default", ch.Group)
	var routed []string
	require.NoError(t, db.Model(&model.Ability{}).Where("channel_id = ? AND enabled = ?", ch.Id, false).Pluck("model", &routed).Error)
	require.ElementsMatch(t, ch.GetModels(), routed)
	before := calls
	t.Setenv("MANAGED_RESPONSES_ORIGIN", "https://wrong.invalid")
	for _, route := range []string{"/v1/chat/completions", "/pg/chat/completions"} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, route, nil)
		_, err := service.BindChannelCredentialRequest(c, &ch, 1)
		require.Error(t, err, "a revoked origin must not fall back to Chat")
	}
	require.NotContains(t, request(100, http.MethodGet, path, nil).Body.String(), `"success":true`)
	t.Setenv("MANAGED_RESPONSES_ORIGIN", "")
	bindings := filepath.Join(t.TempDir(), "bindings")
	t.Setenv("MANAGED_RESPONSES_BINDINGS_FILE", bindings)
	require.NoError(t, os.WriteFile(bindings, []byte(fmt.Sprintf("%d %s %s", ch.Id+1, ch.CredentialRef, origin)), 0600))
	require.NotContains(t, request(100, http.MethodGet, path, nil).Body.String(), `"success":true`)
	require.Equal(t, before, calls)
	require.NoError(t, os.WriteFile(bindings, []byte(fmt.Sprintf("%d %s %s", ch.Id, ch.CredentialRef, origin)), 0600))
	require.Contains(t, request(100, http.MethodGet, path, nil).Body.String(), `"success":true`)
	require.Equal(t, before+1, calls)
	before = calls
	require.NoError(t, service.ConfiguredCredentialStore().SetStatus(t.Context(), credentials.Principal{TenantID: "default", UserID: "1", PlatformOperator: true}, ch.CredentialRef, 1, "revoked"))
	require.NotContains(t, request(100, http.MethodGet, path, nil).Body.String(), `"success":true`)
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"unpriced":1}`))
	require.NotContains(t, request(100, http.MethodPost, updates+"apply", selection).Body.String(), `"success":true`)
	require.NoError(t, db.First(&ch, ch.Id).Error)
	assert.Equal(t, "model-a,model-b,model-c", ch.Models)
	require.Equal(t, before, calls)
}
