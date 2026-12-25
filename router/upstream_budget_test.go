package router

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/controller"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/internal/testchannel"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/credentialcrypto"
	"github.com/QuantumNous/new-api/relay/channel"
	alichannel "github.com/QuantumNous/new-api/relay/channel/ali"
	"github.com/QuantumNous/new-api/relay/channel/openai"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/service/authz"
	"github.com/QuantumNous/new-api/service/credentials"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/bytedance/gopkg/util/gopool"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func setupUpstreamBudgetDB(t *testing.T, kind string) *gorm.DB {
	t.Helper()
	require.NoError(t, i18n.Init())
	setupRelayRouterTestDB(t) // initialize host column quoting without real state
	var dialect gorm.Dialector = sqlite.Open(filepath.Join(t.TempDir(), "budget.sqlite"))
	typeID := common.DatabaseTypeSQLite
	if kind != "sqlite" {
		if os.Getenv("SUANJIE_TEST_DATABASES") != "local-synthetic" {
			t.Skip("isolated synthetic database not configured")
		}
		if kind == "mysql" {
			typeID = common.DatabaseTypeMySQL
			dialect = mysql.Open("root:synthetic-test-only@tcp(127.0.0.1:23316)/credential_test?parseTime=true")
		} else {
			typeID = common.DatabaseTypePostgreSQL
			dialect = postgres.Open("host=127.0.0.1 port=25436 user=postgres password=synthetic-test-only dbname=credential_test sslmode=disable")
		}
	}
	db, err := gorm.Open(dialect, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	conn, err := db.DB()
	require.NoError(t, err)
	conn.SetMaxOpenConns(4)
	if kind == "sqlite" {
		conn.SetMaxOpenConns(1)
		require.NoError(t, db.Exec("PRAGMA busy_timeout=5000").Error)
	}
	var version string
	versionSQL := "SELECT VERSION()"
	if kind == "sqlite" {
		versionSQL = "SELECT sqlite_version()"
	}
	require.NoError(t, db.Raw(versionSQL).Scan(&version).Error)
	t.Logf("budget database=%s engine=%s", kind, version)
	oldDB, oldLog := model.DB, model.LOG_DB
	oldMain, oldLogType := common.MainDatabaseType(), common.LogDatabaseType()
	model.DB, model.LOG_DB = db, db
	common.SetDatabaseTypes(typeID, typeID)
	t.Cleanup(func() {
		model.DB, model.LOG_DB = oldDB, oldLog
		common.SetDatabaseTypes(oldMain, oldLogType)
		require.NoError(t, conn.Close())
	})
	require.NoError(t, db.AutoMigrate(&model.Channel{}))
	return db
}

func prepareUpstreamBudgetDatabase(t *testing.T, db *gorm.DB) model.Channel {
	t.Helper()
	require.NoError(t, db.AutoMigrate(&model.UpstreamBudget{}, &model.UpstreamCostReservation{}))
	suffix := fmt.Sprintf("%x", sha256.Sum256([]byte(t.Name())))[:16]
	legacyChannel := model.Channel{
		Type:          constant.ChannelTypeOpenAI,
		CredentialRef: "synthetic-legacy-openai-reference",
		Name:          "synthetic-legacy-openai-budget-" + suffix,
		Status:        common.ChannelStatusEnabled,
	}
	require.NoError(t, db.Create(&legacyChannel).Error)
	legacyBudget := model.UpstreamBudget{
		ChannelID:            legacyChannel.Id,
		Enabled:              false,
		Revision:             3,
		LimitMicros:          100,
		HeldMicros:           20,
		ChargedMicros:        7,
		AttemptCeilingMicros: 10,
		Model:                "legacy-openai-model",
		MaxRequestBytes:      4096,
		MaxOutputTokens:      16,
		ValidUntil:           time.Now().Unix() + 3600,
	}
	require.NoError(t, db.Create(&legacyBudget).Error)
	legacyReservation := model.UpstreamCostReservation{
		ID:             "synthetic-legacy-reservation-" + suffix,
		ChannelID:      legacyChannel.Id,
		PolicyRevision: legacyBudget.Revision,
		CeilingMicros:  10,
		SettledMicros:  0,
		State:          "held",
		CreatedAt:      time.Now().Unix(),
		RequestID:      "synthetic-legacy-request-" + suffix,
	}
	require.NoError(t, db.Create(&legacyReservation).Error)
	t.Cleanup(func() {
		require.NoError(t, db.Where("id = ?", legacyReservation.ID).Delete(&model.UpstreamCostReservation{}).Error)
		require.NoError(t, db.Where("channel_id = ?", legacyChannel.Id).Delete(&model.UpstreamBudget{}).Error)
		require.NoError(t, db.Delete(&legacyChannel).Error)
	})

	require.NoError(t, db.Migrator().DropColumn(&model.UpstreamBudget{}, "provider"))
	for range 2 {
		require.NoError(t, db.AutoMigrate(&model.UpstreamBudget{}, &model.UpstreamCostReservation{}))
	}
	reconnected := reopenUpstreamBudgetDB(t, db)
	var preservedBudget model.UpstreamBudget
	require.NoError(t, reconnected.First(&preservedBudget, "channel_id = ?", legacyChannel.Id).Error)
	require.Equal(t, legacyBudget.ChannelID, preservedBudget.ChannelID)
	require.Equal(t, legacyBudget.Revision, preservedBudget.Revision)
	require.Equal(t, legacyBudget.HeldMicros, preservedBudget.HeldMicros)
	require.Equal(t, legacyBudget.ChargedMicros, preservedBudget.ChargedMicros)
	require.Empty(t, preservedBudget.Provider, "legacy OpenAI budget rows retain an empty provider after migration")
	var preservedReservation model.UpstreamCostReservation
	require.NoError(t, reconnected.First(&preservedReservation, "id = ?", legacyReservation.ID).Error)
	require.Equal(t, legacyReservation, preservedReservation)
	return legacyChannel
}

func reopenUpstreamBudgetDB(t *testing.T, db *gorm.DB) *gorm.DB {
	t.Helper()
	reconnected, err := gorm.Open(db.Dialector, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	conn, err := reconnected.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	require.NoError(t, conn.Ping())
	return reconnected
}

func TestSupplierCostReadOnlyFiltersDatabaseMatrix(t *testing.T) {
	for _, kind := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(kind, func(t *testing.T) {
			db := setupUpstreamBudgetDB(t, kind)
			require.NoError(t, db.AutoMigrate(&model.UpstreamBudget{}, &model.UpstreamCostReservation{}, &model.SupplierCostStatement{}, &model.User{}, &model.UserSession{}, &model.UserAccessToken{}, &model.AuditLog{}, &model.CasbinRule{}, &model.AuthzRole{}))
			require.NoError(t, authz.Init(db))
			master, secret := common.IsMasterNode, common.SessionSecret
			common.IsMasterNode, common.SessionSecret = true, "synthetic-readonly-cost-session"
			t.Cleanup(func() { common.IsMasterNode, common.SessionSecret = master, secret })
			tokens := map[int]string{}
			for _, role := range []int{1, 10, 100} {
				u := model.User{Username: fmt.Sprintf("cost-readonly-%d", role), Role: role, Status: 1, AuthVersion: 1, Group: "default", AffCode: fmt.Sprintf("read-%d", role)}
				require.NoError(t, db.Create(&u).Error)
				t.Cleanup(func() { db.Delete(&u) })
				login, err := service.CreateLoginSession(u.Id, "synthetic", "127.0.0.1", "synthetic")
				require.NoError(t, err)
				tokens[role] = login.AccessToken
			}
			ch := model.Channel{Type: 1, Name: "synthetic-readonly-cost", Status: 2}
			legacyHeader := `{"Authorization":"synthetic-selector-header-secret"}`
			ch.Key, ch.HeaderOverride = "synthetic-selector-key-secret", &legacyHeader
			require.NoError(t, db.Create(&ch).Error)
			t.Cleanup(func() { db.Delete(&ch) })
			policy := model.UpstreamBudget{ChannelID: ch.Id, LimitMicros: 9000000, HeldMicros: 200000, ChargedMicros: 400000, Enabled: false, ReconciliationFrozen: true}
			require.NoError(t, db.Create(&policy).Error)
			t.Cleanup(func() { db.Delete(&policy) })
			for i, at := range []int64{99, 100, 199, 200} {
				row := model.SupplierCostStatement{ID: fmt.Sprintf("synthetic-readonly-%s-%d", kind, i), ChannelID: ch.Id, ActualMicros: int64(i), State: "settled", CreatedAt: at}
				if i == 2 {
					row.Alert = "conflicting_bill"
				}
				require.NoError(t, db.Create(&row).Error)
				t.Cleanup(func() { db.Delete(&row) })
			}
			api := gin.New()
			registerChannelRoutes(api.Group("/api"))
			selectorRequest := httptest.NewRequest("GET", "/api/channel/?view=cost_selector&id_sort=true", nil)
			selectorRequest.Header.Set("Authorization", "Bearer "+tokens[100])
			selector := httptest.NewRecorder()
			api.ServeHTTP(selector, selectorRequest)
			require.Equal(t, 200, selector.Code, selector.Body.String())
			require.NotContains(t, selector.Body.String(), "synthetic-selector-header-secret")
			require.NotContains(t, selector.Body.String(), "synthetic-selector-key-secret")
			require.NotContains(t, selector.Body.String(), "header_override")
			var options struct {
				Data struct {
					Items []map[string]any `json:"items"`
				} `json:"data"`
			}
			require.NoError(t, common.Unmarshal(selector.Body.Bytes(), &options))
			require.NotEmpty(t, options.Data.Items)
			for _, option := range options.Data.Items {
				require.Len(t, option, 2)
				require.Contains(t, option, "id")
				require.Contains(t, option, "name")
			}
			base := fmt.Sprintf("/api/channel/%d/upstream-budget", ch.Id)
			get := func(role int, suffix string) *httptest.ResponseRecorder {
				r := httptest.NewRequest("GET", base+suffix, nil)
				if role != 0 {
					r.Header.Set("Authorization", "Bearer "+tokens[role])
				}
				w := httptest.NewRecorder()
				api.ServeHTTP(w, r)
				return w
			}
			for _, role := range []int{0, 1, 10} {
				for _, suffix := range []string{"", "/statements?start=100&end=200"} {
					want := 403
					if role == 0 {
						want = 401
					}
					require.Equal(t, want, get(role, suffix).Code)
				}
			}
			for _, scenario := range []struct {
				query string
				total int64
				valid bool
			}{
				{"?start=100&end=200", 2, true}, {"?start=100&end=200&alerts_only=true&state=settled", 1, true},
				{"?state=in_flight", 0, true}, {"?page=2", 4, true},
				{"?start=200&end=100", 0, false}, {"?start=-1", 0, false}, {"?end=1.5", 0, false}, {"?state=unknown", 0, false}, {"?page=10001", 0, false},
			} {
				w := get(100, "/statements"+scenario.query)
				if !scenario.valid {
					require.Equal(t, 400, w.Code)
					continue
				}
				require.Equal(t, 200, w.Code, w.Body.String())
				var response struct {
					Total        int64                         `json:"total"`
					Data         []model.SupplierCostStatement `json:"data"`
					Verification string                        `json:"verification"`
				}
				require.NoError(t, common.Unmarshal(w.Body.Bytes(), &response))
				require.Equal(t, scenario.total, response.Total)
				require.Equal(t, "operator_attested_not_independently_verified", response.Verification)
				if scenario.query == "?page=2" {
					require.Empty(t, response.Data)
				}
			}
			require.Equal(t, 200, get(100, "").Code)
			var after model.UpstreamBudget
			require.NoError(t, db.First(&after, "channel_id = ?", ch.Id).Error)
			require.Equal(t, policy, after, "GET filters never change budget, reservations or freeze state")
			require.NoError(t, db.Callback().Query().Before("gorm:query").Register("readonly-budget-failure", func(tx *gorm.DB) {
				if tx.Statement.Table == "upstream_budgets" {
					tx.AddError(fmt.Errorf("synthetic database failure"))
				}
			}))
			require.Equal(t, 503, get(100, "").Code, "database outage is not reported as no configured budget")
			require.NoError(t, db.Callback().Query().Remove("readonly-budget-failure"))
		})
	}
}

func installBudgetTestCredential(t *testing.T, db *gorm.DB, userID int) string {
	t.Helper()
	keyDir := filepath.Join(t.TempDir(), "keys")
	require.NoError(t, credentialcrypto.InitializeLocalDirectory(keyDir))
	keyPath := filepath.Join(keyDir, "ring")
	require.NoError(t, credentialcrypto.InitializeLocalFile(keyPath))
	provider, err := credentialcrypto.NewLocalFileKeyProvider(keyPath)
	require.NoError(t, err)
	store := &credentials.Store{DB: db, Environment: "test", ProviderID: "local-test", Provider: provider}
	require.NoError(t, store.MigrateSchema())
	head, err := store.Create(context.Background(), credentials.Principal{TenantID: "default", UserID: fmt.Sprint(userID), PlatformOperator: true}, true, "openai", "api_key", "relay", []byte("synthetic-budget-supplier"))
	require.NoError(t, err)
	previous := service.SetChannelCredentialResolver(&credentials.Resolver{Environment: "test", Repository: store, Providers: map[string]credentialcrypto.KeyProvider{"local-test": provider}, Audit: store})
	t.Cleanup(func() { service.SetChannelCredentialResolver(previous) })
	return head.ID
}

func TestUpstreamBudgetAuthenticatedRetryStopsBeforeSecondSend(t *testing.T) {
	db := setupUpstreamBudgetDB(t, "sqlite")
	require.NoError(t, db.AutoMigrate(&model.UpstreamBudget{}, &model.UpstreamCostReservation{}, &model.User{}, &model.Token{}, &model.Ability{}, &model.Channel{}, &model.Option{}, &model.Log{}, &model.UserSubscription{}, &model.SubscriptionPlan{}, &model.SubscriptionPreConsumeRecord{}))
	require.NoError(t, db.AutoMigrate(&model.UserSession{}, &model.UserAccessToken{}, &model.AuditLog{}, &model.CasbinRule{}, &model.AuthzRole{}))
	require.NoError(t, authz.Init(db))
	master, sessionSecret := common.IsMasterNode, common.SessionSecret
	common.IsMasterNode, common.SessionSecret = true, "synthetic-budget-freeze-session"
	t.Cleanup(func() { common.IsMasterNode, common.SessionSecret = master, sessionSecret })
	root := model.User{Username: "synthetic-budget-root", Role: 100, Status: 1, Group: "default", AffCode: "budget-root"}
	require.NoError(t, db.Create(&root).Error)
	login, err := service.CreateLoginSession(root.Id, "synthetic", "127.0.0.1", "synthetic")
	require.NoError(t, err)
	ch, p := syntheticBudgetChannel(t, db)
	p.LimitMicros = 10
	require.NoError(t, model.ConfigureUpstreamBudget(context.Background(), db, p, 1))
	p.Revision = 2
	user := model.User{Username: "synthetic-budget-client", Role: 1, Status: 1, Group: "default", Quota: 1000000, AffCode: "budget-client"}
	require.NoError(t, db.Create(&user).Error)
	token := model.Token{UserId: user.Id, Key: "syntheticbudgetclient", Status: 1, ExpiredTime: -1, RemainQuota: 1000000}
	require.NoError(t, db.Create(&token).Error)
	credentialID := installBudgetTestCredential(t, db, user.Id)
	require.NoError(t, db.Model(&ch).Updates(map[string]any{"credential_ref": credentialID, "models": "synthetic-model", "group": "default"}).Error)
	require.NoError(t, db.Create(&model.Ability{ChannelId: ch.Id, Group: "default", Model: "synthetic-model", Enabled: true}).Error)
	previousPrices := ratio_setting.ModelPrice2JSONString()
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"synthetic-model":0.002}`))
	t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(previousPrices)) })
	oldRetries, oldMemory, oldBatch := common.RetryTimes, common.MemoryCacheEnabled, common.BatchUpdateEnabled
	common.RetryTimes, common.MemoryCacheEnabled, common.BatchUpdateEnabled = 2, false, false
	t.Cleanup(func() {
		common.RetryTimes, common.MemoryCacheEnabled, common.BatchUpdateEnabled = oldRetries, oldMemory, oldBatch
	})
	service.InitHttpClient()
	client := service.GetHttpClient()
	original := client.Transport
	t.Cleanup(func() { client.Transport = original })
	var calls atomic.Int64
	client.Transport = pilotTransport(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		require.Equal(t, "Bearer synthetic-budget-supplier", req.Header.Get("Authorization"))
		return &http.Response{StatusCode: 500, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":{"message":"synthetic failure"}}`))}, nil
	})
	// Refunds run in the existing worker pool. Drain even when an assertion
	// fails, before cleanup restores database and billing globals.
	t.Cleanup(func() {
		require.Eventually(t, func() bool { return gopool.WorkerCount() == 0 }, 5*time.Second, time.Millisecond)
	})
	engine := gin.New()
	engine.Use(func(c *gin.Context) { c.Set(common.RequestIdKey, "synthetic-budget-freeze"); c.Next() })
	registerChannelRoutes(engine.Group("/api"))
	SetRelayRouter(engine)
	for index := range 2 {
		req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"synthetic-model","messages":[{"role":"user","content":"hi"}],"max_tokens":16}`))
		req.Header.Set("Authorization", "Bearer syntheticbudgetclient")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		require.GreaterOrEqual(t, w.Code, 400, w.Body.String())
		require.NotContains(t, w.Body.String(), "synthetic-budget-supplier")
		if index == 0 {
			// Close the budget through the real authorized management route while
			// the channel remains enabled, then repeat the ordinary relay call.
			p.Enabled = false
			data, err := common.Marshal(p)
			require.NoError(t, err)
			var input map[string]any
			require.NoError(t, common.Unmarshal(data, &input))
			input["expected_revision"] = p.Revision
			data, err = common.Marshal(input)
			require.NoError(t, err)
			request := httptest.NewRequest("PUT", fmt.Sprintf("/api/channel/%d/upstream-budget", ch.Id), strings.NewReader(string(data)))
			request.Header.Set("Authorization", "Bearer "+login.AccessToken)
			request.Header.Set("Content-Type", "application/json")
			result := httptest.NewRecorder()
			engine.ServeHTTP(result, request)
			require.Equal(t, 200, result.Code, result.Body.String())
			require.Contains(t, result.Body.String(), `"protection":"retained"`)
			var frozen model.Channel
			require.NoError(t, db.First(&frozen, ch.Id).Error)
			require.Equal(t, common.ChannelStatusEnabled, frozen.Status)
			require.True(t, frozen.UpstreamBudgetEnabled)
			var audit model.AuditLog
			require.NoError(t, db.Where("action = ?", "upstream_budget.configure").First(&audit).Error)
			require.True(t, audit.Success)
			require.Equal(t, root.Id, audit.UserId)
			require.Equal(t, "synthetic-budget-freeze", audit.RequestId)
			encoded, err := common.Marshal(audit)
			require.NoError(t, err)
			require.Contains(t, string(encoded), "retained")
			require.NotContains(t, string(encoded), login.AccessToken)
			require.NotContains(t, string(encoded), "synthetic-budget-supplier")
		}
	}
	require.Eventually(t, func() bool { return gopool.WorkerCount() == 0 }, 5*time.Second, time.Millisecond)
	require.EqualValues(t, 1, calls.Load(), "budget denial skips retry and never submits a second payable attempt")
	var after model.UpstreamBudget
	require.NoError(t, db.First(&after, "channel_id = ?", ch.Id).Error)
	require.EqualValues(t, 10, after.ChargedMicros)
	require.Zero(t, after.HeldMicros)
	var wallet model.User
	require.NoError(t, db.First(&wallet, user.Id).Error)
	require.EqualValues(t, 1000000, wallet.Quota, "wallet refund does not release upstream liability")
}

func syntheticBudgetChannel(t *testing.T, db *gorm.DB) (model.Channel, model.UpstreamBudget) {
	t.Helper()
	ch := model.Channel{Type: constant.ChannelTypeOpenAI, CredentialRef: "synthetic-reference", Name: "synthetic-budget", Status: common.ChannelStatusManuallyDisabled}
	require.NoError(t, db.Create(&ch).Error)
	t.Cleanup(func() {
		if db.Migrator().HasTable(&model.SupplierCostStatement{}) {
			db.Where("channel_id = ?", ch.Id).Delete(&model.SupplierCostStatement{})
		}
		db.Where("channel_id = ?", ch.Id).Delete(&model.UpstreamCostReservation{})
		db.Where("channel_id = ?", ch.Id).Delete(&model.UpstreamBudget{})
		db.Delete(&ch)
	})
	p := model.UpstreamBudget{ChannelID: ch.Id, Enabled: true, LimitMicros: 100, AttemptCeilingMicros: 10, Model: "synthetic-model", MaxRequestBytes: 4096, MaxOutputTokens: 64, ValidUntil: time.Now().Unix() + 3600, CeilingConfirmed: true, CostBasisHash: strings.Repeat("a", 64)}
	require.NoError(t, model.ConfigureUpstreamBudget(context.Background(), db, p, 0))
	require.NoError(t, db.Model(&ch).Update("status", common.ChannelStatusEnabled).Error)
	p.Revision = 1
	return ch, p
}

func TestUpstreamBudgetDatabaseMatrix(t *testing.T) {
	for _, kind := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(kind, func(t *testing.T) {
			db := setupUpstreamBudgetDB(t, kind)
			// Reconstruct the prior channel schema, then perform the additive upgrade twice.
			legacy := model.Channel{Type: 1, Name: "legacy-preserved", Key: "synthetic-old-key"}
			require.NoError(t, db.Create(&legacy).Error)
			t.Cleanup(func() { db.Delete(&legacy) })
			require.NoError(t, db.Migrator().DropColumn(&model.Channel{}, "upstream_budget_enabled"))
			for range 2 {
				require.NoError(t, db.AutoMigrate(&model.Channel{}, &model.UpstreamBudget{}, &model.UpstreamCostReservation{}))
			}
			var old model.Channel
			require.NoError(t, db.First(&old, legacy.Id).Error)
			require.False(t, old.UpstreamBudgetEnabled)
			require.Equal(t, legacy.Key, old.Key)
			ch, p := syntheticBudgetChannel(t, db)
			ctx := context.Background()
			results := make(chan model.UpstreamCostReservation, 20)
			var wg sync.WaitGroup
			for range 20 {
				wg.Go(func() {
					r, err := model.ReserveUpstreamCost(ctx, db, p)
					if err == nil {
						results <- r
					}
				})
			}
			wg.Wait()
			close(results)
			var reserved []model.UpstreamCostReservation
			for r := range results {
				reserved = append(reserved, r)
			}
			require.Len(t, reserved, 10, "no concurrent oversubscription")
			var state model.UpstreamBudget
			require.NoError(t, db.First(&state, "channel_id = ?", ch.Id).Error)
			require.EqualValues(t, 100, state.HeldMicros)
			p.LimitMicros = 99
			require.Error(t, model.ConfigureUpstreamBudget(ctx, db, p, 1))
			p.LimitMicros = 100
			require.Error(t, model.ConfigureUpstreamBudget(ctx, db, p, 0))
			require.NoError(t, model.ChargeUpstreamCeiling(ctx, db, reserved[0].ID))
			require.NoError(t, model.ChargeUpstreamCeiling(ctx, db, reserved[0].ID))
			require.NoError(t, model.ReconcileUpstreamCost(ctx, db, reserved[0].ID, 4, "synthetic-invoice-one"))
			require.NoError(t, model.ReconcileUpstreamCost(ctx, db, reserved[0].ID, 4, "synthetic-invoice-one"))
			require.Error(t, model.ReconcileUpstreamCost(ctx, db, reserved[0].ID, 5, "synthetic-invoice-one"))
			require.NoError(t, db.First(&state, "channel_id = ?", ch.Id).Error)
			require.EqualValues(t, 90, state.HeldMicros)
			require.EqualValues(t, 4, state.ChargedMicros)
			_, err := model.ReserveUpstreamCost(ctx, db, p)
			require.Error(t, err)
			// An independent connection sees held liabilities; reopening never resets them.
			reopened, err := gorm.Open(db.Dialector, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
			require.NoError(t, err)
			connection, err := reopened.DB()
			require.NoError(t, err)
			defer connection.Close()
			var afterRestart model.UpstreamBudget
			require.NoError(t, reopened.First(&afterRestart, "channel_id = ?", ch.Id).Error)
			require.Equal(t, state.HeldMicros, afterRestart.HeldMicros)
			require.NoError(t, model.ReconcileUpstreamCost(ctx, db, reserved[1].ID, 0, "synthetic-zero-cost-proof"))
			// Failure between atomic reserve and ledger insert must roll everything back.
			require.NoError(t, db.Callback().Create().Before("gorm:create").Register("synthetic-budget-fail", func(tx *gorm.DB) {
				if tx.Statement.Table == "upstream_cost_reservations" {
					tx.AddError(errors.New("synthetic-ledger-failure"))
				}
			}))
			_, err = model.ReserveUpstreamCost(ctx, db, p)
			require.Error(t, err)
			require.NoError(t, db.Callback().Create().Remove("synthetic-budget-fail"))
			require.NoError(t, db.First(&state, "channel_id = ?", ch.Id).Error)
			require.EqualValues(t, 80, state.HeldMicros)
			bad := p
			bad.AttemptCeilingMicros = 1
			_, err = model.ReserveUpstreamCost(ctx, db, bad)
			require.Error(t, err)
			bad = p
			bad.LimitMicros = model.MaxUpstreamBudgetMicros + 1
			require.Error(t, model.ConfigureUpstreamBudget(ctx, db, bad, 1))
			bad = p
			bad.AttemptCeilingMicros = -1
			require.Error(t, model.ConfigureUpstreamBudget(ctx, db, bad, 1))
			bad = p
			bad.CeilingConfirmed = false
			require.Error(t, model.ConfigureUpstreamBudget(ctx, db, bad, 1))
			// A verified invoice above the declared ceiling is NOT clipped: freeze.
			require.NoError(t, model.ReconcileUpstreamCost(ctx, db, reserved[2].ID, 20, "synthetic-breached-declaration"))
			require.NoError(t, db.First(&state, "channel_id = ?", ch.Id).Error)
			require.False(t, state.Enabled)
			_, err = model.ReserveUpstreamCost(ctx, db, p)
			require.Error(t, err)
			var marker model.Channel
			require.NoError(t, db.First(&marker, ch.Id).Error)
			require.True(t, marker.UpstreamBudgetEnabled, "breach freezes admission, never opts out")
			// Closing a policy with outstanding liabilities keeps both counters
			// and the protected marker. This also models reconfiguring a restore freeze.
			p.Enabled = false
			require.NoError(t, model.ConfigureUpstreamBudget(ctx, db, p, 1))
			var frozen model.UpstreamBudget
			require.NoError(t, db.First(&frozen, "channel_id = ?", ch.Id).Error)
			require.False(t, frozen.Enabled)
			require.Equal(t, state.HeldMicros, frozen.HeldMicros)
			require.Equal(t, state.ChargedMicros, frozen.ChargedMicros)
			require.NoError(t, db.First(&marker, ch.Id).Error)
			require.True(t, marker.UpstreamBudgetEnabled)
			p.Revision = frozen.Revision
			_, err = model.ReserveUpstreamCost(ctx, db, p)
			require.Error(t, err)
			// Multiple above-ceiling invoices can exceed the configured budget.
			// Even then an outstanding attempt must never wrap its final charge.
			require.NoError(t, db.Model(&state).Update("charged_micros", int64(math.MaxInt64)).Error)
			require.Error(t, model.ChargeUpstreamCeiling(ctx, db, reserved[3].ID))
			var outstanding model.UpstreamCostReservation
			require.NoError(t, db.First(&outstanding, "id = ?", reserved[3].ID).Error)
			require.Equal(t, "held", outstanding.State, "overflow rolls back the ledger transition")
			require.NoError(t, db.First(&state, "channel_id = ?", ch.Id).Error)
			require.EqualValues(t, math.MaxInt64, state.ChargedMicros)
			require.EqualValues(t, 70, state.HeldMicros)
		})
	}
}

// TestUpstreamBudgetFinalChannelStatus retains a selected channel snapshot while
// the authoritative row changes, then exercises the real final HTTP boundary.
// Managed Bailian must not opt out of cost admission through a false budget
// marker. Synthetic prices/declared ceilings are not supplier billing evidence.
func TestUpstreamBudgetBailianAdmission(t *testing.T) {
	for _, kind := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(kind, func(t *testing.T) {
			db := setupUpstreamBudgetDB(t, kind)
			require.NoError(t, db.AutoMigrate(&model.UpstreamBudget{}, &model.UpstreamCostReservation{}))
			service.InitHttpClient()
			client := service.GetHttpClient()
			originalTransport := client.Transport
			t.Cleanup(func() { client.Transport = originalTransport })
			var calls atomic.Int64
			client.Transport = pilotTransport(func(req *http.Request) (*http.Response, error) {
				calls.Add(1)
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"usage":{"prompt_tokens":11,"completion_tokens":3}}`))}, nil
			})
			for _, tc := range []struct {
				name                    string
				marker, declared, allow bool
			}{
				{name: "managed_no_budget"},
				{name: "managed_declared_ceiling_without_marker", declared: true},
				{name: "managed_declared_ceiling_with_marker", declared: true, marker: true},
				{name: "legacy_unchanged", allow: true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					ch := model.Channel{Type: constant.ChannelTypeAli, Status: common.ChannelStatusEnabled, Name: "synthetic-bailian-admission", UpstreamBudgetEnabled: tc.marker}
					if !tc.allow {
						ch.CredentialRef = "synthetic-bailian-reference"
					}
					require.NoError(t, db.Create(&ch).Error)
					t.Cleanup(func() { db.Where("channel_id = ?", ch.Id).Delete(&model.UpstreamBudget{}); db.Delete(&ch) })
					if tc.declared {
						// Deliberately synthetic, unverified declaration, not an invoice.
						p := model.UpstreamBudget{ChannelID: ch.Id, Enabled: true, Revision: 1, LimitMicros: 100, AttemptCeilingMicros: 10, Model: "synthetic-qwen", MaxRequestBytes: 4096, MaxOutputTokens: 64, ValidUntil: time.Now().Unix() + 3600, CeilingConfirmed: true, CostBasisHash: strings.Repeat("a", 64)}
						require.NoError(t, db.Create(&p).Error)
					}
					const payload = `{"model":"synthetic-qwen","messages":[{"role":"user","content":"synthetic"}],"max_tokens":16}`
					c, _ := gin.CreateTestContext(httptest.NewRecorder())
					c.Request = httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(payload))
					out, err := http.NewRequest("POST", "https://dashscope.aliyuncs.com/compatible-mode/v1/chat/completions", strings.NewReader(payload))
					require.NoError(t, err)
					before := calls.Load()
					// A stale selection's type/marker must not authorize a managed row.
					info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelId: ch.Id, ChannelType: constant.ChannelTypeOpenAI}}
					resp, sendErr := channel.DoRequest(c, out, info)
					if resp != nil {
						require.NoError(t, resp.Body.Close())
					}
					actual := calls.Load() - before
					t.Logf("database=%s case=%s actual_outbound_requests=%d error=%v accounting=synthetic_not_invoice", kind, tc.name, actual, sendErr)
					if tc.allow {
						require.NoError(t, sendErr)
						assert.EqualValues(t, 1, actual)
					} else {
						assert.Error(t, sendErr)
						assert.Zero(t, actual)
					}
					var reservations int64
					require.NoError(t, db.Model(&model.UpstreamCostReservation{}).Where("channel_id = ?", ch.Id).Count(&reservations).Error)
					assert.Zero(t, reservations, "no fabricated supplier cost for unsupported admission")
				})
			}
		})
	}
}

func TestUpstreamBudgetFinalChannelStatus(t *testing.T) {
	for _, kind := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(kind, func(t *testing.T) {
			db := setupUpstreamBudgetDB(t, kind)
			require.NoError(t, db.AutoMigrate(&model.UpstreamBudget{}, &model.UpstreamCostReservation{}, &model.SupplierCostStatement{}))
			service.InitHttpClient()
			client := service.GetHttpClient()
			original := client.Transport
			t.Cleanup(func() { client.Transport = original })
			var calls atomic.Int64
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				_, _ = io.Copy(io.Discard, r.Body)
				_, _ = io.WriteString(w, `{}`)
			}))
			defer upstream.Close()
			target, err := url.Parse(upstream.URL)
			require.NoError(t, err)
			client.Transport = pilotTransport(func(req *http.Request) (*http.Response, error) {
				copied := req.Clone(req.Context())
				address := *req.URL
				address.Scheme, address.Host = target.Scheme, target.Host
				copied.URL = &address
				return original.RoundTrip(copied)
			})
			for _, tc := range []struct {
				name                  string
				marked, budget, allow bool
				mutation              string
			}{
				{name: "enabled_unmarked", allow: true},
				{name: "enabled_managed_budget_off", marked: true, allow: true},
				{name: "enabled_budget_on", marked: true, budget: true, allow: true},
				{name: "enabled_budget_on_stale_flags", budget: true, allow: true},
				{name: "missing_channel_id", mutation: "missing_id"},
				{name: "database_unavailable", mutation: "nil_database"},
				{name: "disabled_unmarked", mutation: "disabled"},
				{name: "disabled_managed_budget_off", marked: true, mutation: "disabled"},
				{name: "disabled_budget_on", marked: true, budget: true, mutation: "disabled"},
				{name: "deleted_unmarked", mutation: "deleted"},
				{name: "database_failure_unmarked", mutation: "database_failure"},
				{name: "concurrent_disable_after_selection", mutation: "concurrent_disable"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					ch, _ := syntheticBudgetChannel(t, db)
					if !tc.budget {
						require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", ch.Id).Update("upstream_budget_enabled", false).Error)
					}
					// This enabled snapshot deliberately survives the database mutation.
					selected := ch
					selected.Status = common.ChannelStatusEnabled
					if tc.mutation == "disabled" {
						require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", ch.Id).Update("status", common.ChannelStatusManuallyDisabled).Error)
					}
					if tc.mutation == "concurrent_disable" {
						done := make(chan error, 1)
						go func() {
							done <- db.Model(&model.Channel{}).Where("id = ?", ch.Id).Update("status", common.ChannelStatusManuallyDisabled).Error
						}()
						require.NoError(t, <-done)
					}
					if tc.mutation == "deleted" {
						require.NoError(t, db.Delete(&model.Channel{}, ch.Id).Error)
					}
					if tc.mutation == "database_failure" {
						name := "synthetic_final_channel_query_failure"
						require.NoError(t, db.Callback().Query().Before("gorm:query").Register(name, func(tx *gorm.DB) {
							if tx.Statement.Table == "channels" {
								tx.AddError(errors.New("synthetic database unavailable"))
							}
						}))
						defer db.Callback().Query().Remove(name)
					}
					c, _ := gin.CreateTestContext(httptest.NewRecorder())
					const body = `{"model":"synthetic-model","messages":[{"role":"user","content":"synthetic"}],"max_tokens":16}`
					c.Request = httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
					c.Set(service.UpstreamBudgetManagedKey, tc.marked)
					c.Set(service.UpstreamBudgetProtectedKey, tc.budget && tc.marked)
					out, err := http.NewRequest("POST", "https://api.openai.com/v1/chat/completions", strings.NewReader(body))
					require.NoError(t, err)
					if tc.mutation == "missing_id" {
						selected.Id = 0
					}
					if tc.mutation == "nil_database" {
						previous := model.DB
						model.DB = nil
						defer func() { model.DB = previous }()
					}
					before := calls.Load()
					resp, sendErr := channel.DoRequest(c, out, &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelId: selected.Id, ChannelType: constant.ChannelTypeOpenAI}})
					if resp != nil {
						require.NoError(t, resp.Body.Close())
					}
					count := calls.Load() - before
					t.Logf("database=%s case=%s selected_status=%d actual_outbound_requests=%d error=%v", kind, tc.name, selected.Status, count, sendErr)
					if tc.allow {
						require.NoError(t, sendErr)
						require.EqualValues(t, 1, count)
					} else {
						assert.Error(t, sendErr)
						assert.Zero(t, count)
					}
					var reservations int64
					require.NoError(t, db.Model(&model.UpstreamCostReservation{}).Where("channel_id = ?", ch.Id).Count(&reservations).Error)
					expected := int64(0)
					if tc.allow && tc.budget {
						expected = 1
					}
					require.Equal(t, expected, reservations, "rejected sends must not reserve upstream budget")
				})
			}
		})
	}
}

func TestUpstreamBudgetDisableWhileRequestInFlight(t *testing.T) {
	db := setupUpstreamBudgetDB(t, "sqlite")
	ch := model.Channel{Status: common.ChannelStatusEnabled, Name: "synthetic-inflight-status"}
	require.NoError(t, db.Create(&ch).Error)
	arrived, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(arrived)
			<-release
		}
		_, _ = io.WriteString(w, `{}`)
	}))
	defer upstream.Close()
	defer close(release)
	service.InitHttpClient()
	send := func() error {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{}`))
		out, err := http.NewRequest("POST", upstream.URL, strings.NewReader(`{}`))
		if err != nil {
			return err
		}
		resp, err := channel.DoRequest(c, out, &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelId: ch.Id}})
		if resp != nil {
			_ = resp.Body.Close()
		}
		return err
	}
	finished := make(chan error, 1)
	go func() { finished <- send() }()
	select {
	case <-arrived:
	case err := <-finished:
		t.Fatalf("enabled control failed before reaching the loopback upstream: %v", err)
	}
	require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", ch.Id).Update("status", common.ChannelStatusManuallyDisabled).Error)
	require.Error(t, send())
	require.EqualValues(t, 1, calls.Load(), "disable must block new sends while an admitted request is in flight")
	// Release is deferred so the already admitted request can finish even on failure.
	t.Cleanup(func() { require.NoError(t, <-finished) })
}

func TestUpstreamBudgetFinalWebSocketStatus(t *testing.T) {
	db := setupUpstreamBudgetDB(t, "sqlite")
	var calls atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); w.WriteHeader(http.StatusForbidden) }))
	defer upstream.Close()
	for _, tc := range []struct {
		name                     string
		disabled, managedBailian bool
	}{
		{name: "enabled"}, {name: "disabled", disabled: true}, {name: "managed_bailian", managedBailian: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ch := model.Channel{Status: common.ChannelStatusEnabled, Name: "synthetic-websocket-status"}
			if tc.managedBailian {
				ch.Type = constant.ChannelTypeAli
				ch.CredentialRef = "synthetic-bailian-reference"
			}
			require.NoError(t, db.Create(&ch).Error)
			t.Cleanup(func() { db.Delete(&ch) })
			selected := ch
			if tc.disabled {
				require.NoError(t, db.Model(&ch).Update("status", common.ChannelStatusManuallyDisabled).Error)
			}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest("GET", "/v1/realtime", nil)
			info := &relaycommon.RelayInfo{RequestURLPath: "/v1/realtime", ChannelMeta: &relaycommon.ChannelMeta{ChannelId: selected.Id, ChannelType: constant.ChannelTypeOpenAI, ChannelBaseUrl: upstream.URL}}
			before := calls.Load()
			_, err := channel.DoWssRequest(&openai.Adaptor{}, c, info, nil)
			require.Error(t, err) // Enabled control reaches the synthetic rejected handshake.
			expected := int64(1)
			if tc.disabled || tc.managedBailian {
				expected = 0
			}
			require.Equal(t, expected, calls.Load()-before)
			t.Logf("websocket case=%s actual_outbound_requests=%d", tc.name, calls.Load()-before)
		})
	}
}

func BenchmarkUpstreamBudgetFinalChannelRead(b *testing.B) {
	info := &relaycommon.RelayInfo{}
	testchannel.Bind(b, info)
	var queries atomic.Int64
	db := model.DB
	const callback = "synthetic_channel_status_query_count"
	require.NoError(b, db.Callback().Query().Before("gorm:query").Register(callback, func(*gorm.DB) { queries.Add(1) }))
	b.Cleanup(func() { db.Callback().Query().Remove(callback) })
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := service.ReadEnabledUpstreamChannel(context.Background(), info.ChannelId); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(queries.Load())/float64(b.N), "sql/op")
}

func TestUpstreamBudgetHTTPAttemptsAndPermissions(t *testing.T) {
	db := setupUpstreamBudgetDB(t, "sqlite")
	require.NoError(t, db.AutoMigrate(&model.UpstreamBudget{}, &model.UpstreamCostReservation{}, &model.SupplierCostStatement{}, &model.Log{}, &model.User{}, &model.UserSession{}, &model.UserAccessToken{}, &model.Option{}, &model.AuditLog{}, &model.CasbinRule{}, &model.AuthzRole{}))
	previousMaster, previousSecret := common.IsMasterNode, common.SessionSecret
	common.IsMasterNode = true
	common.SessionSecret = "synthetic-budget-session-secret"
	t.Cleanup(func() { common.IsMasterNode, common.SessionSecret = previousMaster, previousSecret })
	require.NoError(t, authz.Init(db))
	ch, p := syntheticBudgetChannel(t, db)
	tokens := map[int]string{}
	for _, role := range []int{1, 10, 100} {
		u := model.User{Username: fmt.Sprintf("budget-role-%d", role), Role: role, Status: 1, AuthVersion: 1, Quota: 123, AffCode: fmt.Sprint(role)}
		require.NoError(t, db.Create(&u).Error)
		bundle, err := service.CreateLoginSession(u.Id, "synthetic", "127.0.0.1", "synthetic")
		require.NoError(t, err)
		tokens[role] = bundle.AccessToken
	}
	api := gin.New()
	registerChannelRoutes(api.Group("/api"))
	for _, role := range []int{0, 1, 10, 100} {
		for _, operation := range []struct{ method, suffix string }{{"GET", ""}, {"PUT", ""}, {"POST", "/reconcile"}, {"GET", "/statements"}, {"POST", "/statements"}} {
			method := operation.method
			path := fmt.Sprintf("/api/channel/%d/upstream-budget%s", ch.Id, operation.suffix)
			req := httptest.NewRequest(method, path, strings.NewReader(`{}`))
			req.Header.Set("Content-Type", "application/json")
			if role > 0 {
				req.Header.Set("Authorization", "Bearer "+tokens[role])
			}
			w := httptest.NewRecorder()
			api.ServeHTTP(w, req)
			if role == 0 {
				require.Equal(t, 401, w.Code)
			} else if role < 100 {
				require.Equal(t, 403, w.Code)
			} else if method == "GET" {
				require.Equal(t, 200, w.Code)
			} else {
				require.NotEqual(t, 401, w.Code)
				require.NotEqual(t, 403, w.Code)
			}
		}
	}
	data, err := common.Marshal(p)
	require.NoError(t, err)
	var configuration map[string]any
	require.NoError(t, common.Unmarshal(data, &configuration))
	configuration["expected_revision"] = 1
	configuration["cost_basis"] = "synthetic-reviewed-upper-cost-contract"
	configuration["held_micros"] = 999
	configuration["allocated_liability_micros"] = 999
	data, err = common.Marshal(configuration)
	require.NoError(t, err)
	configureReq := httptest.NewRequest("PUT", fmt.Sprintf("/api/channel/%d/upstream-budget", ch.Id), strings.NewReader(string(data)))
	configureReq.Header.Set("Content-Type", "application/json")
	configureReq.Header.Set("Authorization", "Bearer "+tokens[100])
	configured := httptest.NewRecorder()
	api.ServeHTTP(configured, configureReq)
	require.Equal(t, 200, configured.Code, configured.Body.String())
	var configuredState model.UpstreamBudget
	require.NoError(t, db.First(&configuredState, "channel_id = ?", ch.Id).Error)
	require.Zero(t, configuredState.HeldMicros)
	require.Zero(t, configuredState.ChargedMicros, "client cannot overwrite financial counters")

	t.Run("responses requires an explicitly approved origin and a fresh budget", func(t *testing.T) {
		const origin = "https://supplier.invalid"
		fresh := model.Channel{Type: constant.ChannelTypeOpenAI, Name: "synthetic-opt-in", CredentialRef: "synthetic-reference", Models: p.Model, Group: "default", BaseURL: common.GetPointer(origin), Status: common.ChannelStatusManuallyDisabled}
		require.NoError(t, db.Create(&fresh).Error)
		configuration["provider"] = model.ResponsesBudgetProvider
		configuration["expected_revision"] = 0
		payload, err := common.Marshal(configuration)
		require.NoError(t, err)
		for _, tc := range []struct {
			approved string
			want     int
		}{{"", 400}, {"https://other.invalid", 400}, {origin, 200}, {origin, 409}} {
			t.Setenv("MANAGED_RESPONSES_ORIGIN", tc.approved)
			request := httptest.NewRequest(http.MethodPut, fmt.Sprintf("/api/channel/%d/upstream-budget", fresh.Id), strings.NewReader(string(payload)))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Authorization", "Bearer "+tokens[100])
			result := httptest.NewRecorder()
			api.ServeHTTP(result, request)
			require.Equal(t, tc.want, result.Code)
		}
		var saved model.UpstreamBudget
		require.NoError(t, db.First(&saved, "channel_id = ?", fresh.Id).Error)
		assert.Equal(t, model.ResponsesBudgetProvider, saved.Provider)
		assert.EqualValues(t, 1, saved.Revision)
	})
	p.Revision = 2
	service.InitHttpClient()
	client := service.GetHttpClient()
	original := client.Transport
	t.Cleanup(func() { client.Transport = original })
	var calls atomic.Int64
	fail := false
	client.Transport = pilotTransport(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		if fail {
			return nil, errors.New("synthetic-timeout")
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`data: synthetic\n\n`))}, nil
	})
	const body = `{"model":"synthetic-model","messages":[{"role":"user","content":"synthetic-prompt"}],"max_tokens":16,"stream":true}`
	send := func(payload string) (*http.Response, error) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(payload))
		c.Set(service.UpstreamBudgetManagedKey, true)
		out, err := http.NewRequest("POST", "https://api.openai.com/v1/chat/completions", strings.NewReader(payload))
		require.NoError(t, err)
		return channel.DoRequest(c, out, &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelId: ch.Id, ChannelType: constant.ChannelTypeOpenAI}})
	}
	for _, invalid := range []string{`{}`, strings.Replace(body, "synthetic-model", "unknown-model", 1), strings.Replace(body, `"max_tokens":16`, `"max_tokens":999`, 1), strings.Replace(body, `"stream":true`, `"tools":[]`, 1), strings.Replace(body, `"content":"synthetic-prompt"`, `"content":[{"type":"image_url"}]`, 1)} {
		_, err := send(invalid)
		require.Error(t, err)
		require.Zero(t, calls.Load())
	}
	resp, err := send(body)
	require.NoError(t, err)
	var state model.UpstreamBudget
	require.NoError(t, db.First(&state, "channel_id = ?", ch.Id).Error)
	require.EqualValues(t, 10, state.HeldMicros)
	// In-flight stream is reserved, even before the response is read or closed.
	fail = true
	_, err = send(body)
	require.Error(t, err)
	fail = false
	for range 8 {
		r, err := send(body)
		require.NoError(t, err)
		require.NoError(t, r.Body.Close())
	}
	_, err = send(body)
	require.Error(t, err)
	require.EqualValues(t, 10, calls.Load(), "over-budget attempt never reaches transport")
	require.NoError(t, resp.Body.Close())
	require.NoError(t, resp.Body.Close())
	state = model.UpstreamBudget{}
	require.NoError(t, db.First(&state, "channel_id = ?", ch.Id).Error)
	require.Zero(t, state.HeldMicros)
	require.EqualValues(t, 100, state.ChargedMicros)
	// User quota is independent; no automatic release on any wallet refund.
	var users []model.User
	require.NoError(t, db.Find(&users).Error)
	for _, u := range users {
		require.EqualValues(t, 123, u.Quota)
	}
	// Expiry rejects before dispatch and does not free old liabilities.
	require.NoError(t, db.Model(&model.UpstreamBudget{}).Where("channel_id = ?", ch.Id).Update("valid_until", time.Now().Unix()-1).Error)
	_, err = send(body)
	require.Error(t, err)
	require.EqualValues(t, 10, calls.Load())
	// Disabling a configured budget freezes dispatch; it never opts out.
	p.Enabled = false
	p.ValidUntil = time.Now().Unix() + 3600
	require.NoError(t, model.ConfigureUpstreamBudget(context.Background(), db, p, p.Revision))
	_, err = send(body)
	require.Error(t, err)
	require.EqualValues(t, 10, calls.Load(), "disabled budget must not dispatch an unreserved request")
	var frozen model.Channel
	require.NoError(t, db.First(&frozen, ch.Id).Error)
	require.True(t, frozen.UpstreamBudgetEnabled)
	state = model.UpstreamBudget{}
	require.NoError(t, db.First(&state, "channel_id = ?", ch.Id).Error)
	require.EqualValues(t, 100, state.ChargedMicros)
	// A final operator-attested bill differs from both wallet quota and the
	// reserved ceiling. It creates a persistent alert, never invented revenue.
	var paidAttempt model.UpstreamCostReservation
	require.NoError(t, db.Where("channel_id = ?", ch.Id).First(&paidAttempt).Error)
	estimate := int64(8)
	bill := model.SupplierCostInput{Account: "synthetic-private-account", Bill: "synthetic-private-invoice", Line: "one", Currency: "USD", ReservationID: paidAttempt.ID, ActualMicros: 11, EstimatedMicros: &estimate, Evidence: "synthetic-private-bill-proof", Confirmed: true}
	data, err = common.Marshal(bill)
	require.NoError(t, err)
	var missingAmount map[string]any
	require.NoError(t, common.Unmarshal(data, &missingAmount))
	delete(missingAmount, "actual_micros")
	missingData, err := common.Marshal(missingAmount)
	require.NoError(t, err)
	missingRequest := httptest.NewRequest("POST", fmt.Sprintf("/api/channel/%d/upstream-budget/statements", ch.Id), strings.NewReader(string(missingData)))
	missingRequest.Header.Set("Authorization", "Bearer "+tokens[100])
	missingRequest.Header.Set("Content-Type", "application/json")
	missingResponse := httptest.NewRecorder()
	api.ServeHTTP(missingResponse, missingRequest)
	require.Equal(t, 400, missingResponse.Code, "missing actual cost is not a free bill")
	importRequest := httptest.NewRequest("POST", fmt.Sprintf("/api/channel/%d/upstream-budget/statements", ch.Id), strings.NewReader(string(data)))
	importRequest.Header.Set("Authorization", "Bearer "+tokens[100])
	importRequest.Header.Set("Content-Type", "application/json")
	imported := httptest.NewRecorder()
	api.ServeHTTP(imported, importRequest)
	require.Equal(t, 200, imported.Code, imported.Body.String())
	require.Contains(t, imported.Body.String(), "above_reserved_ceiling")
	require.NoError(t, db.Create(&model.Log{RequestId: paidAttempt.RequestID, ChannelId: ch.Id, Type: model.LogTypeConsume, Quota: 123}).Error)
	view := httptest.NewRequest("GET", fmt.Sprintf("/api/channel/%d/upstream-budget/statements", ch.Id), nil)
	view.Header.Set("Authorization", "Bearer "+tokens[100])
	viewed := httptest.NewRecorder()
	api.ServeHTTP(viewed, view)
	require.Equal(t, 200, viewed.Code, viewed.Body.String())
	var financial map[string]any
	require.NoError(t, common.Unmarshal(viewed.Body.Bytes(), &financial))
	require.Nil(t, financial["platform_revenue_usd_micros"])
	require.Nil(t, financial["gross_profit_usd_micros"])
	require.Equal(t, "quota", financial["user_charge_unit"])
	require.Len(t, financial["user_charge_references"], 1)
	var audit model.AuditLog
	require.NoError(t, db.Where("action = ?", "upstream_budget.bill_review").First(&audit).Error)
	auditData, err := common.Marshal(audit)
	require.NoError(t, err)
	for _, sensitive := range []string{bill.Account, bill.Bill, bill.Evidence, tokens[100]} {
		require.NotContains(t, imported.Body.String()+viewed.Body.String()+string(auditData), sensitive)
	}
	bill.ActualMicros = 12
	conflictingData, err := common.Marshal(bill)
	require.NoError(t, err)
	conflictRequest := httptest.NewRequest("POST", fmt.Sprintf("/api/channel/%d/upstream-budget/statements", ch.Id), strings.NewReader(string(conflictingData)))
	conflictRequest.Header.Set("Authorization", "Bearer "+tokens[100])
	conflictRequest.Header.Set("Content-Type", "application/json")
	conflicted := httptest.NewRecorder()
	api.ServeHTTP(conflicted, conflictRequest)
	require.Equal(t, 409, conflicted.Code)
	var conflictAudit model.AuditLog
	require.NoError(t, db.Where("action = ?", "upstream_budget.bill_review").Order("id DESC").First(&conflictAudit).Error)
	require.Equal(t, 409, conflictAudit.Status)
	require.False(t, conflictAudit.Success, "a rejected bill cannot be audited as a successful operation")
	// Even a forced enabled bit cannot bypass the independent frozen gate.
	require.NoError(t, db.Model(&model.UpstreamBudget{}).Where("channel_id = ?", ch.Id).Update("enabled", true).Error)
	_, err = send(body)
	require.Error(t, err)
	require.EqualValues(t, 10, calls.Load())
}

func TestUpstreamBudgetWebSocketRoutes(t *testing.T) {
	db := setupUpstreamBudgetDB(t, "sqlite")
	require.NoError(t, db.AutoMigrate(&model.UpstreamBudget{}, &model.UpstreamCostReservation{}, &model.User{}, &model.Token{}, &model.Ability{}, &model.Option{}, &model.Log{}, &model.UserSubscription{}, &model.SubscriptionPlan{}, &model.SubscriptionPreConsumeRecord{}))
	ch, _ := syntheticBudgetChannel(t, db)
	user := model.User{Username: "synthetic-budget-ws", Role: 1, Status: 1, Group: "default", Quota: 1000000, AffCode: "budget-ws"}
	require.NoError(t, db.Create(&user).Error)
	token := model.Token{UserId: user.Id, Key: "syntheticbudgetws", Status: 1, ExpiredTime: -1, RemainQuota: 1000000}
	require.NoError(t, db.Create(&token).Error)
	credentialID := installBudgetTestCredential(t, db, user.Id)
	require.NoError(t, db.Model(&ch).Updates(map[string]any{"models": "synthetic-model", "group": "default"}).Error)
	require.NoError(t, db.Create(&model.Ability{ChannelId: ch.Id, Group: "default", Model: "synthetic-model", Enabled: true}).Error)
	prices := ratio_setting.ModelPrice2JSONString()
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"synthetic-model":0.002}`))
	t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(prices)) })
	retries, memory, batch := common.RetryTimes, common.MemoryCacheEnabled, common.BatchUpdateEnabled
	common.RetryTimes, common.MemoryCacheEnabled, common.BatchUpdateEnabled = 0, false, false
	t.Cleanup(func() {
		common.RetryTimes, common.MemoryCacheEnabled, common.BatchUpdateEnabled = retries, memory, batch
	})
	// Intercept the real upstream WebSocket dial, never resolve or connect to a supplier.
	previousDialer := websocket.DefaultDialer
	dialer := *previousDialer
	var upstreamDials atomic.Int64
	dialer.NetDialContext = func(context.Context, string, string) (net.Conn, error) {
		upstreamDials.Add(1)
		return nil, errors.New("synthetic-upstream-dial-intercepted")
	}
	websocket.DefaultDialer = &dialer
	t.Cleanup(func() { websocket.DefaultDialer = previousDialer })
	finished := make(chan struct{}, 1)
	engine := gin.New()
	engine.Use(func(c *gin.Context) { defer func() { finished <- struct{}{} }(); c.Next() })
	SetRelayRouter(engine)
	gateway := httptest.NewServer(engine)
	t.Cleanup(gateway.Close)
	// This also proves the instrumented route can reach DoWssRequest when no
	// protection is configured. A detached credential binding must not remove
	// an existing budget's final egress guard.
	for _, scenario := range []struct {
		name                        string
		managed, protected, enabled bool
	}{
		{"managed", true, true, true},
		{"protected_binding_detached", false, true, true},
		{"frozen_binding_detached", false, true, false},
		{"cost_review_frozen_binding_detached", false, true, true},
		{"unconfigured_legacy_control", false, false, false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ref := ""
			settings, err := common.Marshal(dto.ChannelSettings{ResponsesWebSocketEnabled: true})
			require.NoError(t, err)
			key := "synthetic-ws-supplier"
			if scenario.managed {
				ref, key, settings = credentialID, "", nil
			}
			require.NoError(t, db.Model(&ch).Updates(map[string]any{"credential_ref": ref, "key": key, "setting": string(settings), "upstream_budget_enabled": scenario.protected}).Error)
			require.NoError(t, db.Model(&model.UpstreamBudget{}).Where("channel_id = ?", ch.Id).Updates(map[string]any{"enabled": scenario.enabled, "reconciliation_frozen": scenario.name == "cost_review_frozen_binding_detached"}).Error)
			for _, protocol := range []string{"realtime?model=synthetic-model", "responses"} {
				t.Run(protocol, func(t *testing.T) {
					before := upstreamDials.Load()
					clientDialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second}
					client, response, err := clientDialer.Dial("ws"+strings.TrimPrefix(gateway.URL, "http")+"/v1/"+protocol, http.Header{"Authorization": {"Bearer syntheticbudgetws"}})
					t.Cleanup(func() {
						if client != nil {
							_ = client.Close()
						}
						select {
						case <-finished:
						case <-time.After(5 * time.Second):
							t.Error("WebSocket route did not finish")
						}
						require.Eventually(t, func() bool { return gopool.WorkerCount() == 0 }, 5*time.Second, time.Millisecond)
					})
					if err == nil {
						require.NoError(t, client.SetReadDeadline(time.Now().Add(5*time.Second)))
						if protocol == "responses" {
							require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","response":{"model":"synthetic-model","input":"hi","max_output_tokens":16}}`)))
						}
						_, payload, readErr := client.ReadMessage()
						require.NoError(t, readErr)
						require.Contains(t, string(payload), `"error"`)
						require.NotContains(t, string(payload), "synthetic-ws-supplier")
					} else {
						require.NotNil(t, response)
						require.GreaterOrEqual(t, response.StatusCode, 400)
						_ = response.Body.Close()
					}
					if scenario.protected {
						require.Equal(t, before, upstreamDials.Load(), "protected protocol must never dial upstream without reservation")
					} else {
						require.Equal(t, before+1, upstreamDials.Load(), "positive control must reach the intercepted upstream dial")
					}
					var count int64
					require.NoError(t, db.Model(&model.UpstreamCostReservation{}).Count(&count).Error)
					require.Zero(t, count)
				})
			}
		})
	}
}

func TestUpstreamBudgetManagedOpenAIPlaygroundHTTP(t *testing.T) {
	db := setupUpstreamBudgetDB(t, "sqlite")
	require.NoError(t, db.AutoMigrate(&model.UpstreamBudget{}, &model.UpstreamCostReservation{}))
	ch, _ := syntheticBudgetChannel(t, db)
	service.InitHttpClient()
	client := service.GetHttpClient()
	original := client.Transport
	t.Cleanup(func() { client.Transport = original })
	var calls atomic.Int64
	client.Transport = pilotTransport(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		require.Equal(t, "https://api.openai.com/v1/chat/completions", req.URL.String())
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("synthetic response"))}, nil
	})

	const payload = `{"model":"synthetic-model","messages":[{"role":"user","content":"synthetic-prompt"}],"max_tokens":16}`
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/pg/chat/completions", strings.NewReader(payload))
	c.Set(service.UpstreamBudgetManagedKey, true)
	out, err := http.NewRequest(http.MethodPost, "https://api.openai.com/v1/chat/completions", strings.NewReader(payload))
	require.NoError(t, err)
	resp, err := channel.DoRequest(c, out, &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelId: ch.Id, ChannelType: constant.ChannelTypeOpenAI}})
	require.NoError(t, err)
	require.EqualValues(t, 1, calls.Load())
	require.NoError(t, resp.Body.Close())

	var budget model.UpstreamBudget
	require.NoError(t, db.First(&budget, "channel_id = ?", ch.Id).Error)
	require.EqualValues(t, 10, budget.ChargedMicros)
	require.Zero(t, budget.HeldMicros)
	var reservations []model.UpstreamCostReservation
	require.NoError(t, db.Where("channel_id = ?", ch.Id).Find(&reservations).Error)
	require.Len(t, reservations, 1)
	require.Equal(t, "ceiling_charged", reservations[0].State)
}

func TestUpstreamBudgetCancellationAndUnsupportedProtocols(t *testing.T) {
	db := setupUpstreamBudgetDB(t, "sqlite")
	require.NoError(t, db.AutoMigrate(&model.UpstreamBudget{}, &model.UpstreamCostReservation{}))
	ch, _ := syntheticBudgetChannel(t, db)
	for _, path := range []string{"/v1/tasks/synthetic", "/v1/responses", "/v1/realtime", "/v1/images/generations"} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", path, strings.NewReader(`{}`))
		c.Set(service.UpstreamBudgetManagedKey, true)
		out, err := http.NewRequest("POST", "https://api.openai.com/v1/chat/completions", strings.NewReader(`{}`))
		require.NoError(t, err)
		_, err = service.BeginUpstreamBudget(c, out, ch.Id, constant.ChannelTypeOpenAI)
		require.Error(t, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil).WithContext(ctx)
	c.Set(service.UpstreamBudgetManagedKey, true)
	out, err := http.NewRequest("POST", "https://api.openai.com/v1/chat/completions", strings.NewReader(`{}`))
	require.NoError(t, err)
	_, err = service.BeginUpstreamBudget(c, out, ch.Id, constant.ChannelTypeOpenAI)
	require.Error(t, err)
	var count int64
	require.NoError(t, db.Model(&model.UpstreamCostReservation{}).Count(&count).Error)
	require.Zero(t, count)
}

func TestSupplierCostDatabaseMatrix(t *testing.T) {
	for _, kind := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(kind, func(t *testing.T) {
			db := setupUpstreamBudgetDB(t, kind)
			require.NoError(t, db.AutoMigrate(&model.UpstreamBudget{}, &model.UpstreamCostReservation{}, &model.SupplierCostStatement{}))
			ch, policy := syntheticBudgetChannel(t, db)
			// Representative F2 schema: the new gate did not exist. Repeated
			// startup preserves the old policy and nullable false admission.
			require.NoError(t, db.Migrator().DropColumn(&model.UpstreamBudget{}, "reconciliation_frozen"))
			for range 2 {
				require.NoError(t, db.AutoMigrate(&model.UpstreamBudget{}, &model.UpstreamCostReservation{}, &model.SupplierCostStatement{}))
			}
			ctx := context.Background()
			r, err := model.ReserveUpstreamCost(ctx, db, policy)
			require.NoError(t, err)
			require.NoError(t, model.ChargeUpstreamCeiling(ctx, db, r.ID))
			estimate := int64(5)
			input := model.SupplierCostInput{Account: "synthetic-account", Bill: "synthetic-invoice", Line: kind + "-concurrent", Currency: "USD", ReservationID: r.ID, ActualMicros: 4, EstimatedMicros: &estimate, Evidence: "synthetic-bill-evidence", Confirmed: true}
			var wg sync.WaitGroup
			failures := make(chan error, 8)
			for range 8 {
				wg.Go(func() {
					_, e := model.ImportSupplierCost(ctx, db, ch.Id, input)
					if e != nil {
						failures <- e
					}
				})
			}
			wg.Wait()
			close(failures)
			for e := range failures {
				require.NoError(t, e)
			}
			var count int64
			require.NoError(t, db.Model(&model.SupplierCostStatement{}).Where("channel_id = ?", ch.Id).Count(&count).Error)
			require.EqualValues(t, 1, count)
			var budget model.UpstreamBudget
			require.NoError(t, db.First(&budget, "channel_id = ?", ch.Id).Error)
			require.EqualValues(t, 4, budget.ChargedMicros)
			require.Zero(t, budget.HeldMicros)
			row, err := model.ImportSupplierCost(ctx, db, ch.Id, input)
			require.NoError(t, err)
			require.Equal(t, "settled", row.State)
			require.EqualValues(t, -1, *row.DeltaMicros)
			input.ActualMicros = 3
			_, err = model.ImportSupplierCost(ctx, db, ch.Id, input)
			require.ErrorIs(t, err, model.ErrSupplierCostConflict)
			require.NoError(t, db.First(&budget, "channel_id = ?", ch.Id).Error)
			require.True(t, budget.ReconciliationFrozen)
			require.False(t, budget.Enabled)
			require.EqualValues(t, 4, budget.ChargedMicros, "conflicting bill never overwrites booked cost")
			require.Error(t, model.ConfigureUpstreamBudget(ctx, db, policy, 1), "configuration cannot thaw a cost review")
			_, err = model.ReserveUpstreamCost(ctx, db, policy)
			require.Error(t, err)
			for _, scenario := range []string{"in_flight", "unmatched", "above_estimate", "above_ceiling", "missing_estimate", "rollback", "duplicate_attempt", "zero_actual"} {
				t.Run(scenario, func(t *testing.T) {
					channel, p := syntheticBudgetChannel(t, db)
					attempt, err := model.ReserveUpstreamCost(ctx, db, p)
					require.NoError(t, err)
					if scenario != "in_flight" {
						require.NoError(t, model.ChargeUpstreamCeiling(ctx, db, attempt.ID))
					}
					bill := input
					bill.Line, bill.ReservationID, bill.ActualMicros = kind+"-"+scenario, attempt.ID, 4
					switch scenario {
					case "unmatched":
						bill.ReservationID = strings.Repeat("e", 32)
					case "above_estimate":
						bill.ActualMicros = 8
					case "above_ceiling":
						bill.ActualMicros = 12
					case "missing_estimate":
						bill.EstimatedMicros = nil
					case "zero_actual":
						bill.ActualMicros = 0
					case "rollback":
						require.NoError(t, db.Callback().Update().Before("gorm:update").Register("synthetic-bill-write-failure", func(tx *gorm.DB) {
							if tx.Statement.Table == "supplier_cost_statements" {
								tx.AddError(errors.New("synthetic-bill-write-failure"))
							}
						}))
					case "duplicate_attempt":
						original := bill
						original.Line += "-original"
						_, err := model.ImportSupplierCost(ctx, db, channel.Id, original)
						require.NoError(t, err)
					}
					result, err := model.ImportSupplierCost(ctx, db, channel.Id, bill)
					if scenario == "rollback" {
						require.NoError(t, db.Callback().Update().Remove("synthetic-bill-write-failure"))
						require.Error(t, err)
						var saved model.UpstreamCostReservation
						require.NoError(t, db.First(&saved, "id = ?", attempt.ID).Error)
						require.Equal(t, "ceiling_charged", saved.State)
						return
					}
					require.NoError(t, err)
					var frozen model.UpstreamBudget
					require.NoError(t, db.First(&frozen, "channel_id = ?", channel.Id).Error)
					if scenario == "zero_actual" {
						require.Empty(t, result.Alert)
						require.Zero(t, frozen.ChargedMicros)
						require.Zero(t, frozen.HeldMicros)
						require.True(t, frozen.Enabled)
						return
					}
					require.NotEmpty(t, result.Alert)
					require.True(t, frozen.ReconciliationFrozen)
					require.False(t, frozen.Enabled)
					if scenario == "in_flight" {
						require.EqualValues(t, 10, frozen.HeldMicros, "a bill must not release a running attempt")
						require.NoError(t, model.ChargeUpstreamCeiling(ctx, db, attempt.ID))
						retry, err := model.ImportSupplierCost(ctx, db, channel.Id, bill)
						require.NoError(t, err)
						require.Equal(t, "settled", retry.State)
					}
				})
			}
			for _, invalid := range []string{"currency", "negative", "overflow", "unconfirmed"} {
				bad := input
				switch invalid {
				case "currency":
					bad.Currency = "CNY"
				case "negative":
					bad.ActualMicros = -1
				case "overflow":
					bad.ActualMicros = model.MaxUpstreamBudgetMicros + 1
				case "unconfirmed":
					bad.Confirmed = false
				}
				_, err := model.ImportSupplierCost(ctx, db, ch.Id, bad)
				require.Error(t, err)
			}
		})
	}
}

func TestUpstreamBudgetCNYOnceDatabaseMatrix(t *testing.T) {
	const ceiling = int64(10_000_000)
	for _, kind := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(kind, func(t *testing.T) {
			db := setupUpstreamBudgetDB(t, kind)
			require.NoError(t, db.AutoMigrate(&model.UpstreamBudget{}, &model.UpstreamCostReservation{}, &model.SupplierCostStatement{}))
			ch := model.Channel{Type: constant.ChannelTypeOpenAI, CredentialRef: "synthetic-cny-reference", Name: "synthetic-cny-one-shot", Status: common.ChannelStatusManuallyDisabled}
			require.NoError(t, db.Create(&ch).Error)
			t.Cleanup(func() {
				require.NoError(t, db.Where("channel_id = ?", ch.Id).Delete(&model.SupplierCostStatement{}).Error)
				require.NoError(t, db.Where("channel_id = ?", ch.Id).Delete(&model.UpstreamCostReservation{}).Error)
				require.NoError(t, db.Where("channel_id = ?", ch.Id).Delete(&model.UpstreamBudget{}).Error)
				require.NoError(t, db.Delete(&ch).Error)
			})
			ctx := t.Context()
			policy := model.UpstreamBudget{ChannelID: ch.Id, Provider: model.ResponsesBudgetProvider, Currency: "CNY", Enabled: true, LimitMicros: ceiling, AttemptCeilingMicros: ceiling, Model: "synthetic-cny-model", MaxRequestBytes: 1024, MaxOutputTokens: 128, ValidUntil: time.Now().Unix() + 1800, CeilingConfirmed: true, CostBasisHash: strings.Repeat("c", 64)}
			invalid := policy
			invalid.Provider = "openai"
			require.ErrorIs(t, model.ConfigureUpstreamBudget(ctx, db, invalid, 0), model.ErrUpstreamBudget)
			invalid = policy
			invalid.AdditionalModelCeilings = model.AdditionalModelCeilings{"another": ceiling}
			require.ErrorIs(t, model.ConfigureUpstreamBudget(ctx, db, invalid, 0), model.ErrUpstreamBudget)
			invalid = policy
			invalid.LimitMicros--
			require.ErrorIs(t, model.ConfigureUpstreamBudget(ctx, db, invalid, 0), model.ErrUpstreamBudget)
			require.NoError(t, model.ConfigureUpstreamBudget(ctx, db, policy, 0))
			require.NoError(t, db.First(&policy, "channel_id = ?", ch.Id).Error)
			require.True(t, policy.CanFundResponse(policy.Model))
			invalid = policy
			invalid.Currency = "USD"
			require.ErrorIs(t, model.ConfigureUpstreamBudget(ctx, db, invalid, policy.Revision), model.ErrUpstreamBudget)
			_, err := model.ReserveUpstreamModelCost(ctx, db, invalid, policy.Model)
			require.ErrorIs(t, err, model.ErrUpstreamBudget)

			// Simultaneous callers cannot both reserve or reach the supplier.
			type result struct {
				attempt model.UpstreamCostReservation
				err     error
			}
			results := make(chan result, 2)
			start := make(chan struct{})
			var wg sync.WaitGroup
			for range cap(results) {
				wg.Go(func() {
					<-start
					r, err := model.ReserveUpstreamModelCost(ctx, db, policy, policy.Model)
					results <- result{r, err}
				})
			}
			close(start)
			wg.Wait()
			close(results)
			var booked []model.UpstreamCostReservation
			for r := range results {
				if r.err != nil {
					require.ErrorIs(t, r.err, model.ErrUpstreamBudget)
				} else {
					booked = append(booked, r.attempt)
				}
			}
			require.Len(t, booked, 1)
			attempt := booked[0]
			assert.Equal(t, "CNY", attempt.Currency)
			assert.Equal(t, ceiling, attempt.CeilingMicros)
			var saved model.UpstreamBudget
			require.NoError(t, db.First(&saved, "channel_id = ?", ch.Id).Error)
			assert.False(t, saved.CanFundResponse(policy.Model))
			assert.Equal(t, ceiling, saved.HeldMicros)
			assert.Zero(t, saved.ChargedMicros)
			require.NoError(t, model.ChargeUpstreamCeiling(ctx, db, attempt.ID))
			require.NoError(t, db.First(&saved, "channel_id = ?", ch.Id).Error)
			assert.Equal(t, ceiling, saved.ChargedMicros, "without an invoice the entire ceiling is retained")
			assert.Zero(t, saved.HeldMicros)
			require.ErrorIs(t, model.ReconcileUpstreamCost(ctx, db, attempt.ID, 0, "synthetic-not-a-final-bill"), model.ErrUpstreamBudget)
			input := model.SupplierCostInput{Account: "synthetic-cny-account", Bill: "synthetic-cny-bill", Line: kind, Currency: "USD", ReservationID: attempt.ID, ActualMicros: 125001, EstimatedMicros: common.GetPointer(int64(150000)), Evidence: "synthetic-cny-observed-invoice", Confirmed: true}
			_, err = model.ImportSupplierCost(ctx, db, ch.Id, input)
			require.ErrorIs(t, err, model.ErrSupplierCost)
			input.Currency = "CNY"
			statement, err := model.ImportSupplierCost(ctx, db, ch.Id, input)
			require.NoError(t, err)
			assert.Equal(t, "settled", statement.State)
			assert.Equal(t, "CNY", statement.Currency)
			assert.Equal(t, attempt.RequestID, statement.RequestID)
			replayed, err := model.ImportSupplierCost(ctx, db, ch.Id, input)
			require.NoError(t, err)
			assert.Equal(t, statement.ID, replayed.ID)
			require.NoError(t, db.First(&saved, "channel_id = ?", ch.Id).Error)
			assert.Equal(t, input.ActualMicros, saved.ChargedMicros)
			assert.False(t, saved.Enabled)
			assert.False(t, saved.ReconciliationFrozen, "a valid bill is not a reconciliation anomaly")
			require.ErrorIs(t, model.ConfigureUpstreamBudget(ctx, db, policy, saved.Revision), model.ErrUpstreamBudget, "editing the exhausted pilot must not rearm it")
			_, err = model.ReserveUpstreamModelCost(ctx, db, policy, policy.Model)
			require.ErrorIs(t, err, model.ErrUpstreamBudget)

			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodGet, "/statements", nil)
			c.Params = gin.Params{{Key: "id", Value: fmt.Sprint(ch.Id)}}
			controller.ListSupplierCosts(c)
			require.Equal(t, http.StatusOK, w.Code)
			assert.Contains(t, w.Body.String(), `"currency":"CNY"`)
			assert.Contains(t, w.Body.String(), `"observed_supplier_cost_micros":125001`)
			assert.NotContains(t, w.Body.String(), `"observed_supplier_cost_usd_micros"`)
		})
	}
}

func TestSupplierCostLegacyReconcileRoutes(t *testing.T) {
	for _, kind := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(kind, func(t *testing.T) {
			db := setupUpstreamBudgetDB(t, kind)
			require.NoError(t, db.AutoMigrate(&model.UpstreamBudget{}, &model.UpstreamCostReservation{}, &model.SupplierCostStatement{}, &model.User{}, &model.UserSession{}, &model.UserAccessToken{}, &model.AuditLog{}, &model.Option{}, &model.CasbinRule{}, &model.AuthzRole{}))
			require.NoError(t, authz.Init(db))
			master, secret := common.IsMasterNode, common.SessionSecret
			common.IsMasterNode, common.SessionSecret = true, "synthetic-legacy-review-session"
			t.Cleanup(func() { common.IsMasterNode, common.SessionSecret = master, secret })
			tokens := map[int]string{}
			fixtureID := rand.Text()[:8]
			for _, role := range []int{1, 10, 100} {
				user := model.User{Username: fmt.Sprintf("legacy-review-%s-%d-%s", kind, role, fixtureID), Role: role, Status: 1, AuthVersion: 1, Group: "default", AffCode: fmt.Sprintf("legacy-%s-%d-%s", kind, role, fixtureID)}
				require.NoError(t, db.Create(&user).Error)
				login, err := service.CreateLoginSession(user.Id, "synthetic", "127.0.0.1", "synthetic")
				require.NoError(t, err)
				tokens[role] = login.AccessToken
			}
			engine := gin.New()
			engine.Use(func(c *gin.Context) { c.Set(common.RequestIdKey, "synthetic-legacy-review"); c.Next() })
			registerChannelRoutes(engine.Group("/api"))
			for _, scenario := range []string{"no_bill", "missing_evidence", "in_flight", "over_ceiling", "already_frozen", "conflicting_bill", "new_then_old", "new_over_ceiling", "concurrent_new_and_old", "historical"} {
				t.Run(scenario, func(t *testing.T) {
					ch, policy := syntheticBudgetChannel(t, db)
					ctx := context.Background()
					attempt, err := model.ReserveUpstreamCost(ctx, db, policy)
					require.NoError(t, err)
					if scenario != "in_flight" {
						require.NoError(t, model.ChargeUpstreamCeiling(ctx, db, attempt.ID))
					}
					base := fmt.Sprintf("/api/channel/%d/upstream-budget", ch.Id)
					// Requests use the public management router and real signed sessions.
					send := func(method, suffix string, input any, role int) *httptest.ResponseRecorder {
						data, err := common.Marshal(input)
						require.NoError(t, err)
						request := httptest.NewRequest(method, base+suffix, strings.NewReader(string(data)))
						request.Header.Set("Content-Type", "application/json")
						if role != 0 {
							request.Header.Set("Authorization", "Bearer "+tokens[role])
						}
						response := httptest.NewRecorder()
						engine.ServeHTTP(response, request)
						return response
					}
					estimate := int64(5)
					bill := model.SupplierCostInput{Account: "synthetic-private-legacy-account", Bill: kind + "-" + scenario, Line: "one", Currency: "USD", ReservationID: attempt.ID, ActualMicros: 4, EstimatedMicros: &estimate, Evidence: "synthetic-private-legacy-evidence", Confirmed: true}
					if scenario == "conflicting_bill" || scenario == "new_then_old" || scenario == "new_over_ceiling" {
						// Keep a second obligation to prove that a conflict on one bill
						// cannot be bypassed by settling another attempt via the old API.
						var peer model.UpstreamCostReservation
						if scenario == "conflicting_bill" {
							peer, err = model.ReserveUpstreamCost(ctx, db, policy)
							require.NoError(t, err)
							require.NoError(t, model.ChargeUpstreamCeiling(ctx, db, peer.ID))
						}
						if scenario == "new_over_ceiling" {
							bill.ActualMicros = 12
						}
						require.Equal(t, 200, send("POST", "/statements", bill, 100).Code)
						require.Equal(t, 200, send("POST", "/statements", bill, 100).Code, "bill replay is idempotent")
						if scenario == "conflicting_bill" {
							bill.ActualMicros = 5
							require.Equal(t, 409, send("POST", "/statements", bill, 100).Code)
							attempt = peer
						}
					}
					if scenario == "already_frozen" {
						require.NoError(t, db.Model(&model.UpstreamBudget{}).Where("channel_id = ?", ch.Id).Updates(map[string]any{"enabled": false, "reconciliation_frozen": true}).Error)
					}
					if scenario == "historical" {
						// Seed a pre-F2.1 settlement as historical data, not a new API write.
						require.NoError(t, model.ReconcileUpstreamCost(ctx, db, attempt.ID, 4, bill.Evidence))
					}
					old := map[string]any{"reservation_id": attempt.ID, "actual_micros": 0, "evidence": "synthetic-legacy-unverified-proof"}
					if scenario == "missing_evidence" {
						delete(old, "evidence")
					}
					if scenario == "over_ceiling" {
						old["actual_micros"] = 12
					}
					if scenario == "historical" {
						old["actual_micros"], old["evidence"] = 4, bill.Evidence
					}
					for _, role := range []int{0, 1, 10} {
						response := send("POST", "/reconcile", old, role)
						expected := 403
						if role == 0 {
							expected = 401
						}
						require.Equal(t, expected, response.Code)
					}
					if scenario == "concurrent_new_and_old" {
						type result struct {
							legacy bool
							status int
						}
						results := make(chan result, 4)
						var wg sync.WaitGroup
						for index := range 4 {
							wg.Go(func() {
								if index%2 == 0 {
									results <- result{true, send("POST", "/reconcile", old, 100).Code}
								} else {
									results <- result{false, send("POST", "/statements", bill, 100).Code}
								}
							})
						}
						wg.Wait()
						close(results)
						for result := range results {
							if result.legacy {
								require.Equal(t, 410, result.status)
							} else {
								require.Equal(t, 200, result.status)
							}
						}
					}
					var before, after model.UpstreamBudget
					var beforeAttempt, afterAttempt model.UpstreamCostReservation
					var beforeCount, afterCount int64
					require.NoError(t, db.First(&before, "channel_id = ?", ch.Id).Error)
					require.NoError(t, db.First(&beforeAttempt, "id = ?", attempt.ID).Error)
					require.NoError(t, db.Model(&model.SupplierCostStatement{}).Where("channel_id = ?", ch.Id).Count(&beforeCount).Error)
					if scenario == "new_then_old" || scenario == "concurrent_new_and_old" {
						require.EqualValues(t, 4, before.ChargedMicros)
						require.Zero(t, before.HeldMicros)
						require.EqualValues(t, 1, beforeCount, "canonical bill is booked exactly once")
					}
					if scenario == "new_over_ceiling" {
						require.EqualValues(t, 12, before.ChargedMicros)
						require.True(t, before.ReconciliationFrozen)
						require.False(t, before.Enabled)
					}
					response := send("POST", "/reconcile", old, 100)
					require.NoError(t, db.First(&after, "channel_id = ?", ch.Id).Error)
					require.NoError(t, db.First(&afterAttempt, "id = ?", attempt.ID).Error)
					require.NoError(t, db.Model(&model.SupplierCostStatement{}).Where("channel_id = ?", ch.Id).Count(&afterCount).Error)
					t.Logf("legacy route status=%d held=%d->%d allocated=%d->%d bill_rows=%d->%d review_frozen=%v->%v", response.Code, before.HeldMicros, after.HeldMicros, before.ChargedMicros, after.ChargedMicros, beforeCount, afterCount, before.ReconciliationFrozen, after.ReconciliationFrozen)
					require.Equal(t, 410, response.Code, response.Body.String())
					require.Contains(t, response.Body.String(), "SUPPLIER_BILL_REQUIRED")
					require.Equal(t, before, after)
					require.Equal(t, beforeAttempt, afterAttempt, "history and obligations are immutable through the old API")
					require.Equal(t, beforeCount, afterCount)
					if before.ReconciliationFrozen {
						configuration, err := common.Marshal(policy)
						require.NoError(t, err)
						var update map[string]any
						require.NoError(t, common.Unmarshal(configuration, &update))
						update["expected_revision"], update["reconciliation_frozen"], update["cost_basis"] = before.Revision, false, "synthetic-reviewed-cost-basis"
						require.Equal(t, 409, send("PUT", "", update, 100).Code, "configuration cannot remove a review freeze")
					}
					var audit model.AuditLog
					require.NoError(t, db.Where("action = ?", "upstream_budget.reconcile").Order("id DESC").First(&audit).Error)
					require.Equal(t, 410, audit.Status)
					require.False(t, audit.Success)
					auditData, err := common.Marshal(audit)
					require.NoError(t, err)
					require.Contains(t, string(auditData), fmt.Sprintf(`"channel_id":%d`, ch.Id))
					for _, secret := range []string{tokens[100], bill.Evidence, "synthetic-legacy-unverified-proof"} {
						require.NotContains(t, string(auditData), secret)
					}
					view := send("GET", "", nil, 100)
					require.Equal(t, 200, view.Code)
					require.Contains(t, view.Body.String(), attempt.ID)
					if scenario == "historical" {
						require.Contains(t, view.Body.String(), `"state":"reconciled"`)
					}
				})
			}
		})
	}
}

func TestAggregateCostPublicationDatabaseMatrix(t *testing.T) {
	for _, kind := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(kind, func(t *testing.T) {
			db := setupUpstreamBudgetDB(t, kind)
			// Upgrade the released schema twice, without deleting old financial rows.
			require.NoError(t, db.AutoMigrate(&model.UpstreamBudget{}, &model.UpstreamCostReservation{}))
			channel, policy := syntheticBudgetChannel(t, db)
			reservation, err := model.ReserveUpstreamCost(context.Background(), db, policy)
			require.NoError(t, err)
			for range 2 {
				require.NoError(t, db.AutoMigrate(&model.AggregateCostHead{}, &model.AggregateCostVersion{}))
			}
			end := time.Now().Unix() - 10
			start := end - 100
			snapshot := service.CostSnapshot{Complete: true, Buckets: []service.CostBucket{{Organization: "synthetic-org", Project: "synthetic-" + kind, Start: start, End: end, USDmicros: 7}}}
			publish := func(expected int64, s service.CostSnapshot) (model.AggregateCostVersion, error) {
				return service.PublishMockCostSnapshot(context.Background(), db, "synthetic-org", "synthetic-"+kind, start, end, expected, s)
			}
			first, err := publish(0, snapshot)
			require.NoError(t, err)
			replay, err := publish(0, snapshot)
			require.NoError(t, err)
			require.Equal(t, first.ID, replay.ID)
			changed := snapshot
			changed.Buckets = append([]service.CostBucket(nil), snapshot.Buckets...)
			changed.Buckets[0].USDmicros = 8
			var wg sync.WaitGroup
			successes := make(chan model.AggregateCostVersion, 8)
			for range 8 {
				wg.Go(func() {
					r, e := publish(1, changed)
					if e == nil {
						successes <- r
					}
				})
			}
			wg.Wait()
			close(successes)
			for row := range successes {
				require.EqualValues(t, 2, row.Revision)
			}
			var count int64
			require.NoError(t, db.Model(&model.AggregateCostVersion{}).Where("scope = ?", first.Scope).Count(&count).Error)
			require.EqualValues(t, 2, count)
			var old model.AggregateCostVersion
			require.NoError(t, db.First(&old, "id = ?", first.ID).Error)
			require.Equal(t, first.Payload, old.Payload)
			third := changed
			third.Buckets = append([]service.CostBucket(nil), changed.Buckets...)
			third.Buckets[0].USDmicros = 9
			_, err = publish(1, third)
			require.Error(t, err, "stale writers cannot overwrite current version")
			require.NoError(t, db.Callback().Create().Before("gorm:create").Register("synthetic-version-failure", func(tx *gorm.DB) {
				if tx.Statement.Table == "aggregate_cost_versions" {
					tx.AddError(errors.New("synthetic failure"))
				}
			}))
			_, err = publish(2, third)
			require.Error(t, err)
			require.NoError(t, db.Callback().Create().Remove("synthetic-version-failure"))
			var head model.AggregateCostHead
			require.NoError(t, db.First(&head, "scope = ?", first.Scope).Error)
			require.EqualValues(t, 2, head.Revision)
			invalid := snapshot
			invalid.Buckets = append(invalid.Buckets, snapshot.Buckets[0])
			_, err = publish(2, invalid)
			require.Error(t, err, "forged Complete cannot bypass revalidation")
			var after model.UpstreamBudget
			require.NoError(t, db.First(&after, "channel_id = ?", channel.Id).Error)
			require.EqualValues(t, 10, after.HeldMicros)
			require.Zero(t, after.ChargedMicros)
			var held model.UpstreamCostReservation
			require.NoError(t, db.First(&held, "id = ?", reservation.ID).Error)
			require.Equal(t, "held", held.State)
		})
	}
}

// This joint acceptance uses only the released F2.3a/F2.3b interfaces.
func TestMergedMockCostPipelineDatabaseMatrix(t *testing.T) {
	for _, kind := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(kind, func(t *testing.T) {
			db := setupUpstreamBudgetDB(t, kind)
			require.NoError(t, db.AutoMigrate(&model.AggregateCostHead{}, &model.AggregateCostVersion{}))
			end := time.Now().Unix() - 10
			start := end - 100
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				a, b, next, more := start, start+50, "second", true
				if r.URL.Query().Get("page") == "second" {
					a, b, next, more = start+50, end, "", false
				}
				_, _ = fmt.Fprintf(w, `{"object":"page","has_more":%t,"next_page":%q,"data":[{"start_time":%d,"end_time":%d,"results":[{"object":"organization.costs.result","project_id":%q,"amount":{"currency":"usd","value":0.000007}}]}]}`, more, next, a, b, "joint-"+kind)
			}))
			defer server.Close()
			source, err := service.NewMockHTTPCostSource(server.URL, "joint-org", "joint-"+kind, start, end)
			require.NoError(t, err)
			snapshot, err := service.CollectCostSnapshot(context.Background(), source, "joint-org", "joint-"+kind, start, end, time.Now(), nil)
			require.NoError(t, err)
			require.True(t, snapshot.Complete)
			require.EqualValues(t, 2, calls.Load())
			version, err := service.PublishMockCostSnapshot(context.Background(), db, "joint-org", "joint-"+kind, start, end, 0, snapshot)
			require.NoError(t, err)
			var stored model.AggregateCostVersion
			require.NoError(t, db.First(&stored, "id = ?", version.ID).Error)
			require.Equal(t, version, stored)
		})
	}
}

// Back up only quiescent synthetic fixtures, then restore into an independent
// database. This does not add a production MySQL/PostgreSQL recovery command.
func TestMockCostBackupRestoreDatabaseMatrix(t *testing.T) {
	for _, kind := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(kind, func(t *testing.T) {
			db := setupUpstreamBudgetDB(t, kind)
			require.NoError(t, db.AutoMigrate(&model.AggregateCostHead{}, &model.AggregateCostVersion{}))
			end := time.Now().Unix() - 10
			snapshot := service.CostSnapshot{Complete: true, Buckets: []service.CostBucket{{Organization: "restore-org", Project: kind, Start: end - 100, End: end, USDmicros: 11}}}
			_, err := service.PublishMockCostSnapshot(context.Background(), db, "restore-org", kind, end-100, end, 0, snapshot)
			require.NoError(t, err)
			var versions []model.AggregateCostVersion
			var heads []model.AggregateCostHead
			require.NoError(t, db.Order("id").Find(&versions).Error)
			require.NoError(t, db.Order("scope").Find(&heads).Error)
			var restored *gorm.DB
			if kind == "sqlite" {
				var files []struct{ File string }
				require.NoError(t, db.Raw("PRAGMA database_list").Scan(&files).Error)
				require.NotEmpty(t, files)
				conn, err := db.DB()
				require.NoError(t, err)
				require.NoError(t, conn.Close()) // cold copy: SQLite is not running
				data, err := os.ReadFile(files[0].File)
				require.NoError(t, err)
				path := filepath.Join(t.TempDir(), "restored.sqlite")
				require.NoError(t, os.WriteFile(path, data, 0600))
				restored, err = gorm.Open(sqlite.Open(path), &gorm.Config{})
				require.NoError(t, err)
			} else {
				container := os.Getenv("SUANJIE_TEST_MYSQL_CONTAINER")
				if kind == "postgres" {
					container = os.Getenv("SUANJIE_TEST_POSTGRES_CONTAINER")
				}
				require.NotEmpty(t, container, "external recovery acceptance requires the synthetic CI container")
				recovered := fmt.Sprintf("suanjie_recovery_%d", time.Now().UnixNano())
				require.NoError(t, db.Exec("CREATE DATABASE "+recovered).Error)
				// Database name is generated entirely by this test, never user supplied.
				var dump, restore *exec.Cmd
				if kind == "mysql" {
					dump = exec.Command("docker", "exec", container, "mysqldump", "-uroot", "-psynthetic-test-only", "--single-transaction", "--set-gtid-purged=OFF", "--no-tablespaces", "credential_test")
					restore = exec.Command("docker", "exec", "-i", container, "mysql", "-uroot", "-psynthetic-test-only", recovered)
				} else {
					dump = exec.Command("docker", "exec", container, "pg_dump", "-U", "postgres", "--no-owner", "--no-acl", "credential_test")
					restore = exec.Command("docker", "exec", "-i", container, "psql", "-U", "postgres", "-v", "ON_ERROR_STOP=1", "-d", recovered)
				}
				data, err := dump.Output()
				require.NoError(t, err)
				restore.Stdin = strings.NewReader(string(data))
				require.NoError(t, restore.Run())
				var dialect gorm.Dialector = mysql.Open("root:synthetic-test-only@tcp(127.0.0.1:23316)/" + recovered + "?parseTime=true")
				if kind == "postgres" {
					dialect = postgres.Open("host=127.0.0.1 port=25436 user=postgres password=synthetic-test-only dbname=" + recovered + " sslmode=disable")
				}
				restored, err = gorm.Open(dialect, &gorm.Config{})
				require.NoError(t, err)
			}
			conn, err := restored.DB()
			require.NoError(t, err)
			defer conn.Close()
			var recoveredVersions []model.AggregateCostVersion
			var recoveredHeads []model.AggregateCostHead
			require.NoError(t, restored.Order("id").Find(&recoveredVersions).Error)
			require.NoError(t, restored.Order("scope").Find(&recoveredHeads).Error)
			require.Equal(t, versions, recoveredVersions)
			require.Equal(t, heads, recoveredHeads)
		})
	}
}

// F2.3c coordinator acceptance.
func TestMockCostCollectionDatabaseMatrix(t *testing.T) {
	for _, kind := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(kind, func(t *testing.T) {
			db := setupUpstreamBudgetDB(t, kind)
			require.NoError(t, db.AutoMigrate(&model.UpstreamBudget{}, &model.UpstreamCostReservation{}, &model.AggregateCostHead{}, &model.AggregateCostVersion{}))
			channel, policy := syntheticBudgetChannel(t, db)
			hold, err := model.ReserveUpstreamCost(context.Background(), db, policy)
			require.NoError(t, err)
			var beforeBudget model.UpstreamBudget
			require.NoError(t, db.First(&beforeBudget, "channel_id = ?", channel.Id).Error)
			end := time.Now().Unix() - 10
			start := end - 100
			project := "collection-" + kind
			var mode, calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				require.Equal(t, "GET", r.Method)
				require.Equal(t, "/v1/organization/costs", r.URL.Path)
				if mode.Load() == 4 {
					w.WriteHeader(500)
					return
				}
				a, b, next, more, value := start, start+50, "second", true, "0.000007"
				if r.URL.Query().Get("page") == "second" {
					a, b, next, more = start+50, end, "", false
					switch mode.Load() {
					case 1:
						value = "0.000008"
					case 2:
						a, b = start, start+50
					case 3:
						a, b, value = start, start+50, "0.000009"
					case 6:
						value = "0.000009"
					case 7:
						value = "-1"
					case 8:
						a = start + 51
					}
				}
				_, _ = fmt.Fprintf(w, `{"object":"page","has_more":%t,"next_page":%q,"data":[{"start_time":%d,"end_time":%d,"results":[{"object":"organization.costs.result","project_id":%q,"amount":{"currency":"usd","value":%s}}]}]}`, more, next, a, b, project, value)
			}))
			defer server.Close()
			source, err := service.NewMockHTTPCostSource(server.URL, "collection-org", project, start, end)
			require.NoError(t, err)
			collect := func(expected int64) (model.AggregateCostVersion, error) {
				return service.CollectAndPublishMockCosts(context.Background(), db, source, expected)
			}
			query := func(before int64, limit int) ([]service.MockCostRevision, error) {
				return service.QueryMockCostVersions(context.Background(), db, "collection-org", project, start, end, before, limit)
			}
			first, err := collect(0)
			require.NoError(t, err)
			require.EqualValues(t, 2, calls.Load(), "all pages fetched before publication")
			replay, err := collect(0)
			require.NoError(t, err)
			require.Equal(t, first.ID, replay.ID)
			mode.Store(1)
			second, err := collect(1)
			require.NoError(t, err)
			require.Equal(t, "revision_requires_review", second.State)
			rows, err := query(0, 1)
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.Equal(t, second, rows[0].Version)
			require.Len(t, rows[0].Changes, 1)
			require.EqualValues(t, 7, rows[0].Changes[0].Before.USDmicros)
			require.EqualValues(t, 8, rows[0].Changes[0].After.USDmicros)
			older, err := query(2, 1)
			require.NoError(t, err)
			require.Len(t, older, 1)
			require.Equal(t, first.Payload, older[0].Version.Payload)
			require.Len(t, older[0].Changes, 2)
			for _, failure := range []int32{2, 3, 4, 7, 8} {
				mode.Store(failure)
				_, err = collect(2)
				require.Error(t, err)
				unchanged, err := query(0, 1)
				require.NoError(t, err)
				require.Equal(t, second, unchanged[0].Version)
			}
			cancelled, cancel := context.WithCancel(context.Background())
			cancel()
			priorCalls := calls.Load()
			_, err = service.CollectAndPublishMockCosts(cancelled, db, source, 2)
			require.Error(t, err)
			require.Equal(t, priorCalls, calls.Load())
			_, err = service.CollectAndPublishMockCosts(context.Background(), db, nil, 2)
			require.Error(t, err)
			mode.Store(6)
			require.NoError(t, db.Callback().Create().Before("gorm:create").Register("mock-collection-insert-failure", func(tx *gorm.DB) {
				if tx.Statement.Table == "aggregate_cost_versions" {
					tx.AddError(errors.New("synthetic insert failure"))
				}
			}))
			_, err = collect(2)
			require.Error(t, err)
			require.NoError(t, db.Callback().Create().Remove("mock-collection-insert-failure"))
			unchanged, err := query(0, 1)
			require.NoError(t, err)
			require.Equal(t, second, unchanged[0].Version)
			var wg sync.WaitGroup
			var published atomic.Int32
			for range 8 {
				wg.Go(func() {
					row, e := collect(2)
					if e == nil && row.Revision == 3 {
						published.Add(1)
					}
				})
			}
			wg.Wait()
			require.Positive(t, published.Load())
			all, err := query(0, 100)
			require.NoError(t, err)
			require.Len(t, all, 3)
			require.Equal(t, first.ID, all[2].Version.ID)
			_, err = collect(1)
			// Identical latest content may replay even with stale expected revision.
			require.NoError(t, err)
			mode.Store(1)
			_, err = collect(1)
			require.Error(t, err, "stale writer cannot move the head back to older content")
			_, err = query(0, 101)
			require.Error(t, err)
			empty, err := service.QueryMockCostVersions(context.Background(), db, "other-org", project, start, end, 0, 10)
			require.NoError(t, err)
			require.Empty(t, empty)
			require.NoError(t, db.Model(&model.AggregateCostVersion{}).Where("id = ?", all[0].Version.ID).Update("payload", "corrupt").Error)
			_, err = query(0, 10)
			require.Error(t, err, "corrupt restored payload must not be exposed as a valid diff")
			require.NoError(t, db.Model(&model.AggregateCostVersion{}).Where("id = ?", all[0].Version.ID).Update("payload", all[0].Version.Payload).Error)
			var afterBudget model.UpstreamBudget
			require.NoError(t, db.First(&afterBudget, "channel_id = ?", channel.Id).Error)
			require.Equal(t, beforeBudget, afterBudget)
			var afterHold model.UpstreamCostReservation
			require.NoError(t, db.First(&afterHold, "id = ?", hold.ID).Error)
			require.Equal(t, hold, afterHold, "aggregate collection never releases the financial hold")
		})
	}
}
func TestUpstreamBudgetManagedBailianValidatedHTTP(t *testing.T) {
	for _, kind := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(kind, func(t *testing.T) {
			db := setupUpstreamBudgetDB(t, kind)
			_ = prepareUpstreamBudgetDatabase(t, db)
			base := "https://ws-abcdefghijklmnop.cn-beijing.maas.aliyuncs.com/compatible-mode/v1"
			channelRow := model.Channel{
				Type:                  constant.ChannelTypeAli,
				CredentialRef:         "synthetic-bailian-reference",
				Name:                  "synthetic-managed-bailian",
				Status:                common.ChannelStatusEnabled,
				Models:                "qwen4-max",
				BaseURL:               &base,
				Setting:               common.GetPointer(bailianFormSetting),
				OtherSettings:         bailianFormSettings,
				UpstreamBudgetEnabled: true,
			}
			require.NoError(t, db.Create(&channelRow).Error)
			t.Cleanup(func() {
				require.NoError(t, db.Where("channel_id = ?", channelRow.Id).Delete(&model.UpstreamCostReservation{}).Error)
				require.NoError(t, db.Where("channel_id = ?", channelRow.Id).Delete(&model.UpstreamBudget{}).Error)
				require.NoError(t, db.Delete(&channelRow).Error)
			})
			policy := model.UpstreamBudget{
				ChannelID:            channelRow.Id,
				Provider:             service.UpstreamBudgetProviderBailian,
				Enabled:              true,
				LimitMicros:          10,
				AttemptCeilingMicros: 10,
				Model:                "qwen4-max",
				MaxRequestBytes:      4096,
				MaxOutputTokens:      16,
				ValidUntil:           time.Now().Unix() + 3600,
				CeilingConfirmed:     true,
				CostBasisHash:        strings.Repeat("a", 64),
			}
			require.NoError(t, model.ConfigureUpstreamBudget(context.Background(), db, policy, 0))
			var persisted model.UpstreamBudget
			require.NoError(t, db.First(&persisted, "channel_id = ?", channelRow.Id).Error)
			require.Equal(t, service.UpstreamBudgetProviderBailian, persisted.Provider)

			service.InitHttpClient()
			client := service.GetHttpClient()
			originalTransport := client.Transport
			t.Cleanup(func() { client.Transport = originalTransport })
			var calls atomic.Int64
			var observed map[string]any
			client.Transport = pilotTransport(func(req *http.Request) (*http.Response, error) {
				calls.Add(1)
				body, err := io.ReadAll(req.Body)
				if err != nil {
					return nil, err
				}
				if err := common.Unmarshal(body, &observed); err != nil {
					return nil, err
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"usage":{"prompt_tokens":4,"completion_tokens":2}}`)),
				}, nil
			})

			run := func(target, payload string) error {
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(payload))
				out, err := http.NewRequest(http.MethodPost, target, strings.NewReader(payload))
				require.NoError(t, err)
				info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{
					ChannelId:         channelRow.Id,
					ChannelType:       constant.ChannelTypeAli,
					ChannelBaseUrl:    base,
					UpstreamModelName: "qwen4-max",
				}}
				resp, err := channel.DoRequest(c, out, info)
				if resp != nil {
					_, _ = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
				}
				return err
			}

			valid := `{"model":"qwen4-max","messages":[{"role":"user","content":"synthetic"}],"max_tokens":16,"stream":false,"enable_thinking":false}`
			for _, tc := range []struct {
				name    string
				target  string
				payload string
				mutate  func() func()
			}{
				{name: "wrong_model", target: base + "/chat/completions", payload: strings.Replace(valid, "qwen4-max", "qwen4-other", 1)},
				{name: "untrusted_host", target: "https://evil.example/compatible-mode/v1/chat/completions", payload: valid},
				{name: "streaming", target: base + "/chat/completions", payload: strings.Replace(valid, "\"stream\":false", "\"stream\":true", 1)},
				{name: "thinking_enabled", target: base + "/chat/completions", payload: strings.Replace(valid, "\"enable_thinking\":false", "\"enable_thinking\":true", 1)},
				{name: "non_text_message", target: base + "/chat/completions", payload: strings.Replace(valid, "\"content\":\"synthetic\"", "\"content\":[{\"type\":\"text\",\"text\":\"synthetic\"}]", 1)},
				{name: "provider_mismatch", target: base + "/chat/completions", payload: valid, mutate: func() func() {
					require.NoError(t, db.Model(&model.UpstreamBudget{}).Where("channel_id = ?", channelRow.Id).Update("provider", service.UpstreamBudgetProviderOpenAI).Error)
					return func() {
						require.NoError(t, db.Model(&model.UpstreamBudget{}).Where("channel_id = ?", channelRow.Id).Update("provider", service.UpstreamBudgetProviderBailian).Error)
					}
				}},
				{name: "missing_policy", target: base + "/chat/completions", payload: valid, mutate: func() func() {
					require.NoError(t, db.Where("channel_id = ?", channelRow.Id).Delete(&model.UpstreamBudget{}).Error)
					return func() { require.NoError(t, db.Create(&persisted).Error) }
				}},
				{name: "expired_policy", target: base + "/chat/completions", payload: valid, mutate: func() func() {
					require.NoError(t, db.Model(&model.UpstreamBudget{}).Where("channel_id = ?", channelRow.Id).Update("valid_until", time.Now().Unix()-1).Error)
					return func() {
						require.NoError(t, db.Model(&model.UpstreamBudget{}).Where("channel_id = ?", channelRow.Id).Update("valid_until", persisted.ValidUntil).Error)
					}
				}},
				{name: "disabled_policy", target: base + "/chat/completions", payload: valid, mutate: func() func() {
					require.NoError(t, db.Model(&model.UpstreamBudget{}).Where("channel_id = ?", channelRow.Id).Update("enabled", false).Error)
					return func() {
						require.NoError(t, db.Model(&model.UpstreamBudget{}).Where("channel_id = ?", channelRow.Id).Update("enabled", true).Error)
					}
				}},
				{name: "request_body_over_limit", target: base + "/chat/completions", payload: strings.Replace(valid, "synthetic", strings.Repeat("x", 5000), 1)},
				{name: "output_tokens_over_limit", target: base + "/chat/completions", payload: strings.Replace(valid, "\"max_tokens\":16", "\"max_tokens\":17", 1)},
			} {
				t.Run(tc.name, func(t *testing.T) {
					if tc.mutate != nil {
						restore := tc.mutate()
						defer restore()
					}
					var before model.UpstreamBudget
					budgetErr := db.First(&before, "channel_id = ?", channelRow.Id).Error
					beforeReservations := int64(0)
					require.NoError(t, db.Model(&model.UpstreamCostReservation{}).Where("channel_id = ?", channelRow.Id).Count(&beforeReservations).Error)
					callsBefore := calls.Load()
					require.Error(t, run(tc.target, tc.payload))
					require.Equal(t, callsBefore, calls.Load(), "rejection must happen before HTTP transport")
					var afterReservations int64
					require.NoError(t, db.Model(&model.UpstreamCostReservation{}).Where("channel_id = ?", channelRow.Id).Count(&afterReservations).Error)
					require.Equal(t, beforeReservations, afterReservations, "rejection must not create a budget reservation")
					if errors.Is(budgetErr, gorm.ErrRecordNotFound) {
						var count int64
						require.NoError(t, db.Model(&model.UpstreamBudget{}).Where("channel_id = ?", channelRow.Id).Count(&count).Error)
						require.Zero(t, count, "missing-policy rejection must not create a policy")
					} else {
						require.NoError(t, budgetErr)
						var after model.UpstreamBudget
						require.NoError(t, db.First(&after, "channel_id = ?", channelRow.Id).Error)
						require.Equal(t, before, after, "rejection must leave the full budget record unchanged")
					}
				})
			}

			require.NoError(t, run(base+"/chat/completions", valid))
			require.EqualValues(t, 1, calls.Load())
			require.Equal(t, "qwen4-max", observed["model"])
			require.Equal(t, false, observed["enable_thinking"])
			require.Equal(t, false, observed["stream"])

			var after model.UpstreamBudget
			require.NoError(t, db.First(&after, "channel_id = ?", channelRow.Id).Error)
			require.EqualValues(t, 10, after.ChargedMicros)
			require.Zero(t, after.HeldMicros)
			var reservations int64
			require.NoError(t, db.Model(&model.UpstreamCostReservation{}).Where("channel_id = ?", channelRow.Id).Count(&reservations).Error)
			require.EqualValues(t, 1, reservations)

			require.Error(t, run(base+"/chat/completions", valid))
			require.EqualValues(t, 1, calls.Load(), "budget exhaustion must stop before a second upstream attempt")
		})
	}
}

func TestUpstreamBudgetManagedBailianKeyAdmission(t *testing.T) {
	for _, kind := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(kind, func(t *testing.T) {
			db := setupUpstreamBudgetDB(t, kind)
			_ = prepareUpstreamBudgetDatabase(t, db)
			base := "https://ws-abcdefghijklmnop.cn-beijing.maas.aliyuncs.com/compatible-mode/v1"
			newPolicy := func(channelID int) model.UpstreamBudget {
				return model.UpstreamBudget{
					ChannelID:            channelID,
					Provider:             service.UpstreamBudgetProviderBailian,
					Enabled:              true,
					LimitMicros:          10,
					AttemptCeilingMicros: 10,
					Model:                "qwen4-max",
					MaxRequestBytes:      4096,
					MaxOutputTokens:      16,
					ValidUntil:           time.Now().Unix() + 3600,
					CeilingConfirmed:     true,
					CostBasisHash:        strings.Repeat("b", 64),
				}
			}

			blocked := model.Channel{
				Type:                  constant.ChannelTypeAli,
				Key:                   "synthetic-plaintext-key",
				CredentialRef:         "synthetic-bailian-reference",
				Name:                  "synthetic-bailian-key-admission",
				Status:                common.ChannelStatusManuallyDisabled,
				Models:                "qwen4-max",
				BaseURL:               &base,
				UpstreamBudgetEnabled: true,
			}
			require.NoError(t, db.Create(&blocked).Error)
			t.Cleanup(func() {
				require.NoError(t, db.Where("channel_id = ?", blocked.Id).Delete(&model.UpstreamCostReservation{}).Error)
				require.NoError(t, db.Where("channel_id = ?", blocked.Id).Delete(&model.UpstreamBudget{}).Error)
				require.NoError(t, db.Delete(&blocked).Error)
			})
			require.Error(t, model.ConfigureUpstreamBudget(context.Background(), db, newPolicy(blocked.Id), 0))
			var blockedPolicies int64
			require.NoError(t, db.Model(&model.UpstreamBudget{}).Where("channel_id = ?", blocked.Id).Count(&blockedPolicies).Error)
			require.Zero(t, blockedPolicies, "a Bailian channel with a plaintext key cannot enroll in upstream budgeting")
			require.NoError(t, db.Model(&blocked).Update("key", "").Error)
			require.NoError(t, model.ConfigureUpstreamBudget(context.Background(), db, newPolicy(blocked.Id), 0), "the same otherwise valid channel and policy must enroll when only the plaintext key is empty")
			var admitted model.UpstreamBudget
			require.NoError(t, db.First(&admitted, "channel_id = ?", blocked.Id).Error)
			require.Equal(t, service.UpstreamBudgetProviderBailian, admitted.Provider)

			channelRow := model.Channel{
				Type:                  constant.ChannelTypeAli,
				CredentialRef:         "synthetic-bailian-reference-2",
				Name:                  "synthetic-managed-bailian-key-gate",
				Status:                common.ChannelStatusEnabled,
				Models:                "qwen4-max",
				BaseURL:               &base,
				UpstreamBudgetEnabled: true,
			}
			require.NoError(t, db.Create(&channelRow).Error)
			t.Cleanup(func() {
				require.NoError(t, db.Where("channel_id = ?", channelRow.Id).Delete(&model.UpstreamCostReservation{}).Error)
				require.NoError(t, db.Where("channel_id = ?", channelRow.Id).Delete(&model.UpstreamBudget{}).Error)
				require.NoError(t, db.Delete(&channelRow).Error)
			})
			require.NoError(t, model.ConfigureUpstreamBudget(context.Background(), db, newPolicy(channelRow.Id), 0))
			var before model.UpstreamBudget
			require.NoError(t, db.First(&before, "channel_id = ?", channelRow.Id).Error)
			var beforeReservations int64
			require.NoError(t, db.Model(&model.UpstreamCostReservation{}).Where("channel_id = ?", channelRow.Id).Count(&beforeReservations).Error)

			service.InitHttpClient()
			client := service.GetHttpClient()
			originalTransport := client.Transport
			t.Cleanup(func() { client.Transport = originalTransport })
			var calls atomic.Int64
			client.Transport = pilotTransport(func(req *http.Request) (*http.Response, error) {
				calls.Add(1)
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"usage":{"prompt_tokens":1,"completion_tokens":1}}`))}, nil
			})

			payload := `{"model":"qwen4-max","messages":[{"role":"user","content":"synthetic"}],"max_tokens":16,"stream":false,"enable_thinking":false}`
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(payload))
			out, err := http.NewRequest(http.MethodPost, base+"/chat/completions", strings.NewReader(payload))
			require.NoError(t, err)
			info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{
				ChannelId:         channelRow.Id,
				ChannelType:       constant.ChannelTypeAli,
				ChannelBaseUrl:    base,
				UpstreamModelName: "qwen4-max",
			}}
			// This RelayInfo is intentionally retained while the authoritative channel
			// row is changed, proving the final database check rejects stale selection data.
			require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", channelRow.Id).Update("key", "synthetic-database-key").Error)
			current, err := service.ReadEnabledUpstreamChannel(context.Background(), channelRow.Id)
			require.NoError(t, err)
			require.Equal(t, "synthetic-database-key", current.Key, "final admission must read the authoritative key column")
			_, err = channel.DoRequest(c, out, info)
			require.Error(t, err)
			require.Zero(t, calls.Load(), "a non-empty authoritative key must stop before HTTP transport")
			var after model.UpstreamBudget
			require.NoError(t, db.First(&after, "channel_id = ?", channelRow.Id).Error)
			require.Equal(t, before, after, "rejected final admission must not change budget balances")
			var afterReservations int64
			require.NoError(t, db.Model(&model.UpstreamCostReservation{}).Where("channel_id = ?", channelRow.Id).Count(&afterReservations).Error)
			require.Equal(t, beforeReservations, afterReservations, "rejected final admission must not create a reservation")

			// Keep a positive control for the same path: restoring the synthetic row to
			// a managed empty-key shape allows the existing budget and transport flow.
			require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", channelRow.Id).Update("key", "").Error)
			response, err := (&alichannel.Adaptor{}).DoRequest(c, info, strings.NewReader(payload))
			require.NoError(t, err)
			if response, ok := response.(*http.Response); ok && response != nil {
				_ = response.Body.Close()
			}
			require.EqualValues(t, 1, calls.Load(), "managed Bailian with an empty legacy key remains admissible")
		})
	}
}

func TestUpstreamBudgetManagedMultiModel(t *testing.T) {
	for _, kind := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(kind, func(t *testing.T) {
			db := setupUpstreamBudgetDB(t, kind)
			for range 2 {
				require.NoError(t, db.AutoMigrate(&model.UpstreamBudget{}, &model.UpstreamCostReservation{}))
			}
			const origin = "https://multi.invalid"
			t.Setenv("MANAGED_RESPONSES_ORIGIN", origin)
			ch := model.Channel{Type: constant.ChannelTypeOpenAI, Name: "synthetic-multi", CredentialRef: installBudgetTestCredential(t, db, 1), Models: "primary,extra,unpriced,uncapped", Group: "default", BaseURL: common.GetPointer(origin), Status: common.ChannelStatusManuallyDisabled}
			require.NoError(t, db.Create(&ch).Error)
			t.Cleanup(func() {
				require.NoError(t, db.Where("channel_id = ?", ch.Id).Delete(&model.UpstreamCostReservation{}).Error)
				require.NoError(t, db.Where("channel_id = ?", ch.Id).Delete(&model.UpstreamBudget{}).Error)
				require.NoError(t, db.Delete(&ch).Error)
			})
			policy := model.UpstreamBudget{ChannelID: ch.Id, Provider: model.ResponsesBudgetProvider, Enabled: true, LimitMicros: 40, AttemptCeilingMicros: 10, Model: "primary", MaxRequestBytes: 4096, MaxOutputTokens: 64, ValidUntil: time.Now().Unix() + 3600, CeilingConfirmed: true, CostBasisHash: strings.Repeat("a", 64)}
			require.NoError(t, model.ConfigureUpstreamBudget(t.Context(), db, policy, 0))
			policy.Revision = 1
			legacy, err := model.ReserveUpstreamCost(t.Context(), db, policy)
			require.NoError(t, err)
			policy.HeldMicros = 10
			// Recreate the single-model schema of #91 with an open reservation.
			require.NoError(t, db.Migrator().DropColumn(&model.UpstreamBudget{}, "additional_model_ceilings"))
			require.False(t, db.Migrator().HasColumn(&model.UpstreamBudget{}, "additional_model_ceilings"))
			for range 2 {
				require.NoError(t, db.AutoMigrate(&model.UpstreamBudget{}, &model.UpstreamCostReservation{}))
			}
			var upgraded model.UpstreamBudget
			require.NoError(t, db.First(&upgraded, "channel_id = ?", ch.Id).Error)
			require.Equal(t, policy, upgraded)
			var preserved model.UpstreamCostReservation
			require.NoError(t, db.First(&preserved, "id = ?", legacy.ID).Error)
			require.Equal(t, legacy, preserved)
			require.True(t, db.Migrator().HasIndex(&model.UpstreamCostReservation{}, "ChannelID"))
			require.True(t, db.Migrator().HasIndex(&model.UpstreamCostReservation{}, "RequestID"))
			require.True(t, db.Migrator().HasIndex(&model.UpstreamCostReservation{}, "State"))
			require.Error(t, db.Create(&upgraded).Error)
			require.Error(t, db.Create(&preserved).Error)
			for _, limits := range []model.AdditionalModelCeilings{{"primary": 5}, {"extra": 0}, {"extra": -1}, {"extra": 41}, {"*": 1}, {"a,b": 1}} {
				policy.AdditionalModelCeilings = limits
				require.ErrorIs(t, model.ConfigureUpstreamBudget(t.Context(), db, policy, 1), model.ErrUpstreamBudget)
			}
			policy.AdditionalModelCeilings = model.AdditionalModelCeilings{"extra": 20, "unpriced": 15}
			require.NoError(t, model.ConfigureUpstreamBudget(t.Context(), db, policy, 1))
			policy.Revision = 2
			var current model.UpstreamBudget
			require.NoError(t, db.First(&current, "channel_id = ?", ch.Id).Error)
			require.Equal(t, policy, current)
			forged := current
			forged.AdditionalModelCeilings = model.AdditionalModelCeilings{"extra": 1}
			_, err = model.ReserveUpstreamModelCost(t.Context(), db, forged, "extra")
			require.ErrorIs(t, err, model.ErrUpstreamBudget)
			require.NoError(t, db.Model(&ch).Update("status", common.ChannelStatusEnabled).Error)
			require.NoError(t, db.First(&ch, ch.Id).Error)
			prices := ratio_setting.ModelPrice2JSONString()
			t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(prices)) })
			require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"primary":1,"extra":1,"uncapped":1}`))
			attempt := func(selected, bodyModel, allowed string) error {
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
				c.Set("original_model", selected)
				c.Set("token_id", 1)
				c.Set("token_model_limit_enabled", true)
				c.Set("token_model_limit", map[string]bool{allowed: true})
				common.SetContextKey(c, constant.ContextKeyUsingGroup, ch.Group)
				common.SetContextKey(c, constant.ContextKeyTokenGroup, ch.Group)
				bound, err := service.BindChannelCredentialRequest(c, &ch, 1)
				if err != nil {
					return err
				}
				defer service.ReleaseChannelCredentialRequest(c)
				req, err := http.NewRequest(http.MethodPost, origin+"/v1/responses", strings.NewReader(fmt.Sprintf(`{"input":"hi","model":%q}`, bodyModel)))
				require.NoError(t, err)
				req.Header.Set("Authorization", "Bearer "+bound.Key)
				a, err := service.BeginUpstreamBudget(c, req, ch.Id, ch.Type)
				if err == nil {
					require.NotNil(t, a)
					a.Finish()
				}
				return err
			}
			require.Error(t, attempt("uncapped", "uncapped", "uncapped"))
			require.Error(t, attempt("unpriced", "unpriced", "unpriced"))
			require.Error(t, attempt("extra", "extra", "primary"))
			require.Error(t, attempt("primary", "extra", "primary"))
			require.NoError(t, attempt("extra", "extra", "extra"))
			require.Error(t, attempt("extra", "extra", "extra"))
			require.NoError(t, attempt("primary", "primary", "primary"))
			require.Error(t, attempt("primary", "primary", "primary"))
			policy.LimitMicros, policy.AdditionalModelCeilings = 100, nil
			require.NoError(t, model.ConfigureUpstreamBudget(t.Context(), db, policy, 2))
			_, err = model.ReserveUpstreamModelCost(t.Context(), db, current, "extra")
			require.ErrorIs(t, err, model.ErrUpstreamBudget)
			require.Error(t, attempt("extra", "extra", "extra"))
			var cleared model.UpstreamBudget
			require.NoError(t, db.First(&cleared, "channel_id = ?", ch.Id).Error)
			assert.Nil(t, cleared.AdditionalModelCeilings)
			assert.EqualValues(t, 30, cleared.ChargedMicros)
			assert.EqualValues(t, 10, cleared.HeldMicros)
		})
	}
}

func TestUpstreamBudgetManagedResponses(t *testing.T) {
	for _, kind := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(kind, func(t *testing.T) {
			db := setupUpstreamBudgetDB(t, kind)
			require.NoError(t, db.AutoMigrate(&model.UpstreamBudget{}, &model.UpstreamCostReservation{}))
			const origin = "https://supplier.invalid"
			t.Setenv("MANAGED_RESPONSES_ORIGIN", origin)
			ch := model.Channel{Type: constant.ChannelTypeOpenAI, Name: "synthetic-responses", CredentialRef: installBudgetTestCredential(t, db, 1), Status: common.ChannelStatusManuallyDisabled, Models: "synthetic-model", Group: "default", BaseURL: common.GetPointer(origin)}
			require.NoError(t, db.Create(&ch).Error)
			t.Cleanup(func() {
				require.NoError(t, db.Where("channel_id = ?", ch.Id).Delete(&model.UpstreamCostReservation{}).Error)
				require.NoError(t, db.Where("channel_id = ?", ch.Id).Delete(&model.UpstreamBudget{}).Error)
				require.NoError(t, db.Delete(&ch).Error)
			})
			p := model.UpstreamBudget{ChannelID: ch.Id, Provider: model.ResponsesBudgetProvider, Enabled: true, LimitMicros: 40, AttemptCeilingMicros: 10, Model: ch.Models, MaxRequestBytes: 4096, MaxOutputTokens: 64, ValidUntil: time.Now().Unix() + 3600, CeilingConfirmed: true, CostBasisHash: strings.Repeat("a", 64)}
			oversize := p
			oversize.MaxRequestBytes = (2 << 20) + 1
			require.ErrorIs(t, model.ConfigureUpstreamBudget(t.Context(), db, oversize, 0), model.ErrUpstreamBudget)
			oversize.Provider, oversize.MaxRequestBytes = "openai", (1<<20)+1
			require.ErrorIs(t, model.ConfigureUpstreamBudget(t.Context(), db, oversize, 0), model.ErrUpstreamBudget)
			require.NoError(t, model.ConfigureUpstreamBudget(t.Context(), db, p, 0))
			legacy := p
			legacy.Provider = "openai"
			require.ErrorIs(t, model.ConfigureUpstreamBudget(t.Context(), db, legacy, 1), model.ErrUpstreamBudget)
			pilot, pilotPolicy := syntheticBudgetChannel(t, db)
			pilotPolicy.Provider = model.ResponsesBudgetProvider
			require.ErrorIs(t, model.ConfigureUpstreamBudget(t.Context(), db, pilotPolicy, 1), model.ErrUpstreamBudget)
			require.NoError(t, db.Model(&pilot).Update("status", common.ChannelStatusManuallyDisabled).Error)
			require.NoError(t, db.Model(&ch).Update("status", common.ChannelStatusEnabled).Error)
			require.NoError(t, db.First(&ch, ch.Id).Error)
			require.True(t, service.ManagedResponsesChannel(&ch))
			channels := []model.Channel{ch}
			bindings := fmt.Sprintf("%d %s %s\n", ch.Id, ch.CredentialRef, origin)
			store := service.ConfiguredCredentialStore()
			for _, name := range []string{"second", "third"} {
				head, err := store.Create(t.Context(), credentials.Principal{TenantID: "default", UserID: "1", PlatformOperator: true}, true, "openai", "channel_key_bundle", "relay", []byte("synthetic-"+name))
				require.NoError(t, err)
				next := model.Channel{Type: ch.Type, Name: name, CredentialRef: head.ID, Status: common.ChannelStatusManuallyDisabled, Models: "synthetic-" + name, Group: ch.Group, BaseURL: common.GetPointer("https://" + name + ".invalid")}
				if name == "second" {
					next.Group = "synthetic-cny-pilot"
				}
				require.NoError(t, db.Create(&next).Error)
				t.Cleanup(func() {
					require.NoError(t, db.Where("channel_id = ?", next.Id).Delete(&model.UpstreamCostReservation{}).Error)
					require.NoError(t, db.Where("channel_id = ?", next.Id).Delete(&model.UpstreamBudget{}).Error)
					require.NoError(t, db.Delete(&next).Error)
				})
				policy := p
				policy.ChannelID, policy.Model, policy.LimitMicros = next.Id, next.Models, 10
				if name == "second" {
					policy.Currency, policy.LimitMicros, policy.AttemptCeilingMicros = "CNY", 10_000_000, 10_000_000
					policy.MaxRequestBytes = 1024
				}
				if name == "third" {
					policy.MaxRequestBytes = 2 << 20
				}
				require.NoError(t, model.ConfigureUpstreamBudget(t.Context(), db, policy, 0))
				require.NoError(t, db.Model(&next).Update("status", common.ChannelStatusEnabled).Error)
				require.NoError(t, db.First(&next, next.Id).Error)
				channels = append(channels, next)
				bindings += fmt.Sprintf("%d %s %s\n", next.Id, next.CredentialRef, next.GetBaseURL())
			}
			path := filepath.Join(t.TempDir(), "bindings")
			t.Setenv("MANAGED_RESPONSES_BINDINGS_FILE", path)
			require.NoError(t, os.WriteFile(path, []byte(bindings), 0600))
			require.False(t, service.ManagedResponsesChannel(&ch), "ambiguous configuration")
			t.Setenv("MANAGED_RESPONSES_ORIGIN", "")
			for _, candidate := range channels {
				require.True(t, service.ManagedResponsesChannel(&candidate))
			}
			for _, bad := range []string{
				"", bindings + bindings, bindings + "1001 " + ch.CredentialRef + " https://duplicate.invalid", bindings + "bad",
				strings.Replace(bindings, channels[1].GetBaseURL(), "https://example.invalid/path", 1),
				strings.Replace(bindings, channels[1].GetBaseURL(), "http://example.invalid", 1),
				strings.Replace(bindings, channels[1].GetBaseURL(), "https://*.invalid", 1),
				bindings + strings.Repeat(" ", 65537),
			} {
				require.NoError(t, os.WriteFile(path, []byte(bad), 0600))
				require.False(t, service.ManagedResponsesChannel(&ch))
			}
			require.NoError(t, os.WriteFile(path, []byte(bindings), 0600))
			stale := ch
			stale.BaseURL = channels[1].BaseURL
			require.False(t, service.ManagedResponsesChannel(&stale))
			stale = ch
			stale.CredentialRef = channels[1].CredentialRef
			require.False(t, service.ManagedResponsesChannel(&stale))
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			c.Set("token_id", 1)
			c.Set("token_model_limit_enabled", true)
			c.Set("token_model_limit", map[string]bool{ch.Models: true, channels[1].Models: true, channels[2].Models: true})
			defer service.ReleaseChannelCredentialRequest(c)
			if kind != "sqlite" {
				prices := ratio_setting.ModelPrice2JSONString()
				t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(prices)) })
				require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"synthetic-model":1,"synthetic-second":1,"synthetic-third":1}`))
			}
			for _, candidate := range channels {
				c.Set("original_model", candidate.Models)
				common.SetContextKey(c, constant.ContextKeyTokenGroup, candidate.Group)
				common.SetContextKey(c, constant.ContextKeyUsingGroup, candidate.Group)
				bound, err := service.BindChannelCredentialRequest(c, &candidate, 1)
				require.NoError(t, err)
				input := "hi"
				if candidate.Id == channels[2].Id {
					input = strings.Repeat("a", 1<<20)
				}
				body := fmt.Sprintf(`{"model":%q,"input":%q,"stream":true}`, candidate.Models, input)
				req, err := http.NewRequest(http.MethodPost, candidate.GetBaseURL()+"/v1/responses", strings.NewReader(body))
				require.NoError(t, err)
				req.Header.Set("Authorization", "Bearer wrong-synthetic-bearer")
				_, err = service.BeginUpstreamBudget(c, req, candidate.Id, candidate.Type)
				require.ErrorIs(t, err, model.ErrUpstreamBudget)
				req.Header.Set("Authorization", "Bearer "+bound.Key)
				req.Header["authorization"] = []string{"Bearer duplicate"}
				_, err = service.BeginUpstreamBudget(c, req, candidate.Id, candidate.Type)
				require.ErrorIs(t, err, model.ErrUpstreamBudget)
				delete(req.Header, "authorization")
				require.NoError(t, os.WriteFile(path, nil, 0600))
				_, err = service.BeginUpstreamBudget(c, req, candidate.Id, candidate.Type)
				require.ErrorIs(t, err, model.ErrUpstreamBudget, "operator revoked while leased")
				require.NoError(t, os.WriteFile(path, []byte(bindings), 0600))
				if kind == "sqlite" {
					continue // Exercise successful sends through the complete authenticated HTTP route below.
				}
				attempt, err := service.BeginUpstreamBudget(c, req, candidate.Id, candidate.Type)
				require.NoError(t, err)
				require.NotNil(t, attempt)
				attempt.Finish()
				var saved model.UpstreamBudget
				require.NoError(t, db.First(&saved, "channel_id = ?", candidate.Id).Error)
				assert.Equal(t, saved.AttemptCeilingMicros, saved.ChargedMicros)
				assert.Zero(t, saved.HeldMicros)
			}
			service.ReleaseChannelCredentialRequest(c)
			if kind == "sqlite" {
				testManagedResponsesRelay(t, db, channels)
			}
		})
	}
}

func testManagedResponsesRelay(t *testing.T, db *gorm.DB, channels []model.Channel) {
	t.Helper()
	ch := channels[0]
	require.NoError(t, db.AutoMigrate(&model.SupplierCostStatement{}, &model.User{}, &model.Token{}, &model.Ability{}, &model.Option{}, &model.Log{}, &model.UserSubscription{}, &model.SubscriptionPlan{}, &model.SubscriptionPreConsumeRecord{}))
	user := model.User{Username: "synthetic-responses", Role: 1, Status: 1, Group: ch.Group, Quota: 1000000, AffCode: "responses"}
	require.NoError(t, db.Create(&user).Error)
	token := model.Token{UserId: user.Id, Key: "syntheticresponsesclient", Status: 1, ExpiredTime: -1, RemainQuota: 1000000, Group: ch.Group, ModelLimitsEnabled: true, ModelLimits: ch.Models}
	require.NoError(t, db.Create(&token).Error)
	pilot := channels[1]
	pilotUser := model.User{Username: "synthetic-cny-client", Role: 1, Status: 1, Group: pilot.Group, Quota: 1000000, AffCode: "cny-pilot"}
	require.NoError(t, db.Create(&pilotUser).Error)
	pilotToken := model.Token{UserId: pilotUser.Id, Key: "syntheticcnyclient", Status: 1, ExpiredTime: time.Now().Unix() + 1800, RemainQuota: 100000, Group: pilot.Group, ModelLimitsEnabled: true, ModelLimits: pilot.Models}
	require.NoError(t, db.Create(&pilotToken).Error)
	for _, candidate := range channels {
		require.NoError(t, db.Create(&model.Ability{ChannelId: candidate.Id, Group: candidate.Group, Model: candidate.Models, Enabled: true}).Error)
	}
	old := config.GlobalConfig.ExportAllConfigs()
	modes, expressions := map[string]string{}, map[string]string{}
	const extra = "synthetic-extra"
	modes[extra] = "tiered_expr"
	expressions[extra] = `tier("base", p * 2 + cr * 1 + c * 4)`
	for _, candidate := range channels {
		modes[candidate.Models] = "tiered_expr"
		expressions[candidate.Models] = `tier("base", p * 2 + cr * 1 + c * 4)`
	}
	modeJSON, err := common.Marshal(modes)
	require.NoError(t, err)
	expressionJSON, err := common.Marshal(expressions)
	require.NoError(t, err)
	settings := map[string]string{"billing_setting.billing_mode": string(modeJSON), "billing_setting.billing_expr": string(expressionJSON), "group_ratio_setting.group_ratio": fmt.Sprintf(`{"default":1,%q:1}`, pilot.Group)}
	require.NoError(t, config.GlobalConfig.LoadFromDB(settings))
	retries, memory, batch, logs, timeout, unit := common.RetryTimes, common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled, constant.StreamingTimeout, common.QuotaPerUnit
	common.RetryTimes, common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled, constant.StreamingTimeout, common.QuotaPerUnit = 2, false, false, true, 30, 500000
	service.InitHttpClient()
	client := service.GetHttpClient()
	transport := client.Transport
	t.Cleanup(func() {
		require.Eventually(t, func() bool { return gopool.WorkerCount() == 0 }, 5*time.Second, time.Millisecond)
		client.Transport = transport
		common.RetryTimes, common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled, constant.StreamingTimeout, common.QuotaPerUnit = retries, memory, batch, logs, timeout, unit
		for key := range settings {
			settings[key] = old[key]
		}
		require.NoError(t, config.GlobalConfig.LoadFromDB(settings))
	})
	var sends int
	client.Transport = pilotTransport(func(req *http.Request) (*http.Response, error) {
		sends++
		require.Equal(t, "https://supplier.invalid/v1/responses", req.URL.String())
		require.True(t, req.Header.Get("Authorization") == "Bearer synthetic-budget-supplier")
		require.Nil(t, req.GetBody)
		var request map[string]any
		require.NoError(t, common.DecodeJson(req.Body, &request))
		assert.Equal(t, false, request["store"])
		assert.Equal(t, true, request["stream"])
		assert.Equal(t, ch.Models, request["model"])
		if sends == 1 {
			assert.EqualValues(t, 64, request["max_output_tokens"])
			assert.NotEmpty(t, request["tools"])
		} else if sends == 2 {
			assert.EqualValues(t, 32, request["max_output_tokens"])
			assert.Contains(t, fmt.Sprint(request["input"]), "function_call_output")
		} else if sends == 3 {
			return nil, errors.New("synthetic disconnect")
		} else {
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: {\"type\":\"response.created\"}\n\n"))}, nil
		}
		delta := `{"type":"response.output_item.done","item":{"type":"function_call","name":"lookup","call_id":"call_1","arguments":"{}"}}`
		if sends == 2 {
			delta = `{"type":"response.output_text.delta","delta":"answer"}`
		}
		terminal := `{"type":"response.completed","response":{"status":"completed","model":"synthetic-model","usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":80},"output_tokens":10,"total_tokens":110}}}`
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: " + delta + "\n\ndata: " + terminal + "\n\n"))}, nil
	})
	engine := gin.New()
	engine.Use(middleware.RequestId())
	SetTaskPluginProtocolRouter(engine)
	sendWithToken := func(data, key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(data))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		require.Eventually(t, func() bool { return gopool.WorkerCount() == 0 }, 5*time.Second, time.Millisecond)
		return w
	}
	send := func(data string) *httptest.ResponseRecorder { return sendWithToken(data, token.Key) }
	const first = `{"model":"synthetic-model","stream":true,"input":[{"role":"user","content":[{"type":"input_text","text":"hi"}]}],"tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}]}`
	const followup = `{"model":"synthetic-model","stream":true,"max_output_tokens":32,"input":[{"type":"function_call","call_id":"call_1","arguments":"{}","name":"lookup"},{"type":"function_call_output","call_id":"call_1","output":"ok"}]}`
	for _, denied := range []struct {
		row             any
		column          string
		invalid, normal any
	}{
		{&token, "status", common.TokenStatusDisabled, common.TokenStatusEnabled},
		{&token, "expired_time", int64(1), int64(-1)},
		{&token, "unlimited_quota", true, false},
		{&token, "cross_group_retry", true, false},
		{&ch, "status", common.ChannelStatusManuallyDisabled, common.ChannelStatusEnabled},
		{&ch, "upstream_budget_enabled", false, true},
		{&ch, "base_url", "https://other.invalid", ch.GetBaseURL()},
	} {
		require.NoError(t, db.Model(denied.row).Update(denied.column, denied.invalid).Error)
		require.GreaterOrEqual(t, send(first).Code, 400, denied.column)
		require.NoError(t, db.Model(denied.row).Update(denied.column, denied.normal).Error)
		if denied.column == "expired_time" {
			require.NoError(t, db.Model(&token).Update("status", common.TokenStatusEnabled).Error)
		}
	}
	var budget model.UpstreamBudget
	require.NoError(t, db.First(&budget, "channel_id = ?", ch.Id).Error)
	for _, state := range []struct {
		column          string
		invalid, normal any
	}{
		{"valid_until", int64(1), budget.ValidUntil}, {"enabled", false, true}, {"reconciliation_frozen", true, false},
		{"max_request_bytes", int64((2 << 20) + 1), budget.MaxRequestBytes},
	} {
		require.NoError(t, db.Model(&budget).Update(state.column, state.invalid).Error)
		require.GreaterOrEqual(t, send(first).Code, 400, state.column)
		require.NoError(t, db.Model(&budget).Update(state.column, state.normal).Error)
	}
	const localTools = `[{"type":"namespace","name":"functions","tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}},{"type":"custom","name":"patch"}]}]`
	const inline = `{"model":"synthetic-model","store":false,"stream":true,"input":[{"type":"additional_tools","role":"developer","id":"test","tools":` + localTools + `},{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`
	const top = `{"model":"synthetic-model","stream":true,"input":"hi","tools":` + localTools + `}`
	for _, bad := range []string{
		strings.Replace(inline, `"function"`, `"web_search"`, 1),
		strings.Replace(inline, `"custom"`, `"mcp"`, 1),
		strings.Replace(inline, `"developer"`, `"user"`, 1),
		strings.Replace(inline, `"custom"`, `"namespace","tools":`+localTools, 1),
		strings.Replace(top, `"custom"`, `"image_generation"`, 1),
		strings.Replace(top, `"function"`, `"function","tools":[{"type":"file_search"}]`, 1),
		strings.Replace(first, `"function"`, `"web_search"`, 1),
		strings.Replace(first, `"input_text"`, `"input_image"`, 1),
		strings.Replace(followup, `:32`, `:65`, 1),
		strings.Replace(first, `"stream":true`, `"stream":true,"store":true`, 1),
		strings.Replace(first, `"stream":true`, `"stream":true,"previous_response_id":"unbounded"`, 1),
	} {
		require.GreaterOrEqual(t, send(bad).Code, 400)
	}
	// Both an oversize body and a body that only exceeds the cap after
	// inserting store/max_output_tokens must be rejected before reservation.
	for _, size := range []int{4097, 4096} {
		w := send(strings.Replace(first, "hi", strings.Repeat("a", size-len(first)+2), 1))
		require.Equal(t, http.StatusRequestEntityTooLarge, w.Code, w.Body.String())
		require.Contains(t, w.Body.String(), "request body too large")
		require.Empty(t, w.Header().Get("X-Upstream-Reservation-ID"))
	}
	var reserved int64
	require.NoError(t, db.Model(&model.UpstreamCostReservation{}).Where("channel_id = ?", ch.Id).Count(&reserved).Error)
	require.Zero(t, reserved)
	require.Zero(t, sends)
	reservations := map[string]string{}
	for i, body := range []string{first, followup} {
		w := send(body)
		require.Equal(t, 200, w.Code, w.Body.String())
		require.Contains(t, w.Body.String(), []string{"call_1", "answer"}[i])
		require.Contains(t, w.Body.String(), "response.completed")
		require.NotEmpty(t, w.Header().Get("X-Upstream-Reservation-ID"))
		reservations[w.Header().Get(common.RequestIdKey)] = w.Header().Get("X-Upstream-Reservation-ID")
	}
	require.GreaterOrEqual(t, send(first).Code, 400)
	require.Equal(t, 3, sends, "an upstream error cannot be retried")
	interrupted := send(first)
	require.Contains(t, interrupted.Body.String(), "response.created")
	require.NotContains(t, interrupted.Body.String(), "response.completed")
	require.Equal(t, 4, sends)
	require.GreaterOrEqual(t, send(first).Code, 400)
	require.Equal(t, 4, sends, "no send after exhaustion")
	var policy model.UpstreamBudget
	require.NoError(t, db.First(&policy, "channel_id = ?", ch.Id).Error)
	assert.EqualValues(t, 40, policy.ChargedMicros)
	assert.Zero(t, policy.HeldMicros)
	var entries []model.Log
	require.NoError(t, db.Where("token_id = ? AND type = ? AND completion_tokens > 0", token.Id, model.LogTypeConsume).Find(&entries).Error)
	require.Len(t, entries, 2)
	for _, entry := range entries {
		require.Contains(t, reservations, entry.RequestId)
		statement, err := model.ImportSupplierCost(t.Context(), db, ch.Id, model.SupplierCostInput{Account: "synthetic", Bill: "test-bill", Line: entry.RequestId, Currency: "USD", ReservationID: reservations[entry.RequestId], ActualMicros: 6, EstimatedMicros: common.GetPointer(int64(6)), Evidence: "synthetic-invoice-line", Confirmed: true})
		require.NoError(t, err)
		assert.Equal(t, "settled", statement.State)
		assert.Equal(t, entry.RequestId, statement.RequestID)
		assert.Equal(t, 100, entry.PromptTokens)
		assert.Equal(t, 10, entry.CompletionTokens)
		assert.Equal(t, 80, entry.Quota, "(20*2 + 80*1 + 10*4) / 2")
	}
	require.NoError(t, db.First(&policy, "channel_id = ?", ch.Id).Error)
	assert.EqualValues(t, 32, policy.ChargedMicros, "two synthetic bills plus two conservative ceilings")
	require.NoError(t, db.First(&user, user.Id).Error)
	require.NoError(t, db.First(&token, token.Id).Error)
	assert.Equal(t, 1000000-160, user.Quota)
	assert.Equal(t, 1000000-160, token.RemainQuota)

	// A is disabled. B can be reached only by the private group's key in
	// this fixture, and exhausting B must not affect the independent C.
	require.NoError(t, db.Model(&ch).Update("status", common.ChannelStatusManuallyDisabled).Error)
	second := fmt.Sprintf(`{"model":%q,"input":"Reply only OK","store":false,"stream":true,"max_output_tokens":64}`, pilot.Models)
	require.GreaterOrEqual(t, send(second).Code, 400, "single-model key cannot select B")
	require.Equal(t, 4, sends)
	require.NoError(t, db.Model(&token).Update("model_limits", strings.Join([]string{ch.Models, channels[1].Models, channels[2].Models}, ",")).Error)
	require.GreaterOrEqual(t, send(first).Code, 400, "disabled A must not fail over to B or C")
	require.GreaterOrEqual(t, send(second).Code, 400, "a token outside the pilot group cannot route to it")
	require.NoError(t, db.Model(&token).Update("group", pilot.Group).Error)
	require.Equal(t, http.StatusForbidden, send(second).Code, "a default user cannot claim the pilot group")
	require.NoError(t, db.Model(&token).Update("group", ch.Group).Error)
	for _, bad := range []string{
		strings.Replace(second, `"stream":true`, `"stream":false`, 1),
		strings.Replace(second, `"store":false`, `"store":true`, 1),
		strings.Replace(second, `"max_output_tokens":64`, `"max_output_tokens":65`, 1),
		strings.TrimSuffix(second, "}") + `,"tools":[{"type":"web_search"}]}`,
	} {
		require.GreaterOrEqual(t, sendWithToken(bad, pilotToken.Key).Code, 400)
	}
	require.Equal(t, 4, sends, "rejected requests must not reach the supplier")
	for i, candidate := range channels[1:] {
		client.Transport = pilotTransport(func(req *http.Request) (*http.Response, error) {
			sends++
			require.Equal(t, candidate.GetBaseURL()+"/v1/responses", req.URL.String())
			require.True(t, req.Header.Get("Authorization") == "Bearer synthetic-"+candidate.Name)
			data, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			if i == 0 {
				var held model.UpstreamCostReservation
				require.NoError(t, db.Where("channel_id = ? AND state = ?", candidate.Id, "held").First(&held).Error)
				assert.Equal(t, "CNY", held.Currency)
				assert.EqualValues(t, 10_000_000, held.CeilingMicros)
				assert.Contains(t, string(data), `"input":"Reply only OK"`)
				assert.Contains(t, string(data), `"store":false`)
				assert.NotContains(t, string(data), `"tools"`)
			} else {
				require.True(t, strings.Contains(string(data), `"type":"namespace"`))
			}
			if i == 1 {
				require.Greater(t, len(data), 1<<20)
				require.True(t, strings.Contains(string(data), `"type":"additional_tools"`))
			}
			terminal := fmt.Sprintf(`{"type":"response.completed","response":{"status":"completed","model":%q,"usage":{"input_tokens":100,"output_tokens":10,"total_tokens":110}}}`, candidate.Models)
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: {\"type\":\"response.output_text.delta\",\"delta\":\"OK\"}\n\ndata: " + terminal + "\n\n"))}, nil
		})
		body, key := second, pilotToken.Key
		if i == 1 {
			body = strings.Replace(inline, ch.Models, candidate.Models, 1)
			body = strings.Replace(body, `"hi"`, `"`+strings.Repeat(" abcdefghijklmnopqrstuvwxyz", 40000)+`"`, 1)
			key = token.Key
		}
		w := sendWithToken(body, key)
		require.Equal(t, 200, w.Code, w.Body.String())
		require.Contains(t, w.Body.String(), `"delta":"OK"`)
		require.Contains(t, w.Body.String(), "response.completed")
		require.GreaterOrEqual(t, sendWithToken(body, key).Code, 400)
		require.Equal(t, 5+i, sends)
		var saved model.UpstreamBudget
		require.NoError(t, db.First(&saved, "channel_id = ?", candidate.Id).Error)
		assert.Equal(t, saved.AttemptCeilingMicros, saved.ChargedMicros)
		assert.Zero(t, saved.HeldMicros)
		if i == 0 {
			assert.Equal(t, "CNY", saved.Currency)
			assert.False(t, saved.Enabled)
		}
	}

	// The original channel has eight micros left after reconciliation. A second
	// model on the same channel can use exactly those eight, but not the primary cap.
	policy.AdditionalModelCeilings = model.AdditionalModelCeilings{extra: 8}
	require.NoError(t, model.ConfigureUpstreamBudget(t.Context(), db, policy, policy.Revision))
	require.NoError(t, db.Model(&ch).Updates(map[string]any{"models": ch.Models + "," + extra, "status": common.ChannelStatusEnabled}).Error)
	require.NoError(t, ch.UpdateAbilities(nil))
	alternative := strings.Replace(first, "synthetic-model", extra, 1)
	require.GreaterOrEqual(t, send(alternative).Code, 400, "key has not been granted the additional model")
	require.NoError(t, db.Model(&token).Update("model_limits", ch.Models).Error)
	additionalSends := 0
	client.Transport = pilotTransport(func(req *http.Request) (*http.Response, error) {
		additionalSends++
		require.Equal(t, ch.GetBaseURL()+"/v1/responses", req.URL.String())
		require.True(t, req.Header.Get("Authorization") == "Bearer synthetic-budget-supplier")
		var payload struct {
			Model string `json:"model"`
		}
		require.NoError(t, common.DecodeJson(req.Body, &payload))
		require.Equal(t, extra, payload.Model)
		terminal := `{"type":"response.completed","response":{"status":"completed","model":"synthetic-extra","usage":{"input_tokens":100,"output_tokens":10,"total_tokens":110}}}`
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: " + terminal + "\n\n"))}, nil
	})
	require.GreaterOrEqual(t, send(first).Code, 400)
	w := send(alternative)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), "response.completed")
	require.GreaterOrEqual(t, send(alternative).Code, 400)
	require.Equal(t, 1, additionalSends)
	require.NoError(t, db.First(&policy, "channel_id = ?", ch.Id).Error)
	assert.EqualValues(t, 40, policy.ChargedMicros)
	assert.Zero(t, policy.HeldMicros)
}
