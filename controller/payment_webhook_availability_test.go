package controller

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Calcium-Ion/go-epay/epay"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func confirmPaymentComplianceForTest(t *testing.T) {
	t.Helper()
	paymentSetting := operation_setting.GetPaymentSetting()
	originalConfirmed := paymentSetting.ComplianceConfirmed
	originalTermsVersion := paymentSetting.ComplianceTermsVersion
	t.Cleanup(func() {
		paymentSetting.ComplianceConfirmed = originalConfirmed
		paymentSetting.ComplianceTermsVersion = originalTermsVersion
	})
	paymentSetting.ComplianceConfirmed = true
	paymentSetting.ComplianceTermsVersion = operation_setting.CurrentComplianceTermsVersion
}

func TestStripeWebhookEnabledRequiresTopUpAndWebhookConfig(t *testing.T) {
	confirmPaymentComplianceForTest(t)
	originalAPISecret := setting.StripeApiSecret
	originalWebhookSecret := setting.StripeWebhookSecret
	originalPriceID := setting.StripePriceId
	t.Cleanup(func() {
		setting.StripeApiSecret = originalAPISecret
		setting.StripeWebhookSecret = originalWebhookSecret
		setting.StripePriceId = originalPriceID
	})

	setting.StripeWebhookSecret = ""
	setting.StripeApiSecret = "sk_test_123"
	setting.StripePriceId = "price_123"
	require.False(t, isStripeWebhookEnabled())

	setting.StripeWebhookSecret = "whsec_test"
	require.True(t, isStripeWebhookEnabled())

	setting.StripePriceId = ""
	require.False(t, isStripeWebhookEnabled())
}

func TestCreemWebhookEnabledRequiresTopUpAndWebhookConfig(t *testing.T) {
	confirmPaymentComplianceForTest(t)
	originalAPIKey := setting.CreemApiKey
	originalProducts := setting.CreemProducts
	originalWebhookSecret := setting.CreemWebhookSecret
	t.Cleanup(func() {
		setting.CreemApiKey = originalAPIKey
		setting.CreemProducts = originalProducts
		setting.CreemWebhookSecret = originalWebhookSecret
	})

	setting.CreemWebhookSecret = ""
	setting.CreemApiKey = "creem_api_key"
	setting.CreemProducts = `[{"productId":"prod_123"}]`
	require.False(t, isCreemWebhookEnabled())

	setting.CreemWebhookSecret = "creem_secret"
	require.True(t, isCreemWebhookEnabled())

	setting.CreemProducts = "[]"
	require.False(t, isCreemWebhookEnabled())
}

func TestWaffoWebhookEnabledRequiresTopUpAndWebhookConfig(t *testing.T) {
	confirmPaymentComplianceForTest(t)
	originalEnabled := setting.WaffoEnabled
	originalSandbox := setting.WaffoSandbox
	originalAPIKey := setting.WaffoApiKey
	originalPrivateKey := setting.WaffoPrivateKey
	originalPublicCert := setting.WaffoPublicCert
	originalSandboxAPIKey := setting.WaffoSandboxApiKey
	originalSandboxPrivateKey := setting.WaffoSandboxPrivateKey
	originalSandboxPublicCert := setting.WaffoSandboxPublicCert
	t.Cleanup(func() {
		setting.WaffoEnabled = originalEnabled
		setting.WaffoSandbox = originalSandbox
		setting.WaffoApiKey = originalAPIKey
		setting.WaffoPrivateKey = originalPrivateKey
		setting.WaffoPublicCert = originalPublicCert
		setting.WaffoSandboxApiKey = originalSandboxAPIKey
		setting.WaffoSandboxPrivateKey = originalSandboxPrivateKey
		setting.WaffoSandboxPublicCert = originalSandboxPublicCert
	})

	setting.WaffoEnabled = true
	setting.WaffoSandbox = false
	setting.WaffoApiKey = ""
	setting.WaffoPrivateKey = "private"
	setting.WaffoPublicCert = "public"
	require.False(t, isWaffoWebhookEnabled())

	setting.WaffoApiKey = "api"
	require.True(t, isWaffoWebhookEnabled())

	setting.WaffoEnabled = false
	require.False(t, isWaffoWebhookEnabled())

	setting.WaffoEnabled = true
	setting.WaffoSandbox = true
	setting.WaffoSandboxApiKey = ""
	setting.WaffoSandboxPrivateKey = "sandbox_private"
	setting.WaffoSandboxPublicCert = "sandbox_public"
	require.False(t, isWaffoWebhookEnabled())

	setting.WaffoSandboxApiKey = "sandbox_api"
	require.True(t, isWaffoWebhookEnabled())
}

func TestWaffoPancakeWebhookEnabledRequiresTopUpAndWebhookConfig(t *testing.T) {
	confirmPaymentComplianceForTest(t)
	originalMerchantID := setting.WaffoPancakeMerchantID
	originalPrivateKey := setting.WaffoPancakePrivateKey
	originalProductID := setting.WaffoPancakeProductID
	t.Cleanup(func() {
		setting.WaffoPancakeMerchantID = originalMerchantID
		setting.WaffoPancakePrivateKey = originalPrivateKey
		setting.WaffoPancakeProductID = originalProductID
	})

	// Presence of all three credentials enables the gateway. Webhook public
	// keys are bundled in the SDK and there is no separate Enabled toggle —
	// clear any of the three fields to disable.
	setting.WaffoPancakeMerchantID = ""
	setting.WaffoPancakePrivateKey = "private"
	setting.WaffoPancakeProductID = "product"
	require.False(t, isWaffoPancakeWebhookEnabled())

	setting.WaffoPancakeMerchantID = "merchant"
	require.True(t, isWaffoPancakeWebhookEnabled())

	setting.WaffoPancakeProductID = ""
	require.False(t, isWaffoPancakeWebhookEnabled())

	setting.WaffoPancakeProductID = "product"
	setting.WaffoPancakePrivateKey = ""
	require.False(t, isWaffoPancakeWebhookEnabled())
}

func TestEpayWebhookEnabledRequiresTopUpAndWebhookConfig(t *testing.T) {
	confirmPaymentComplianceForTest(t)
	originalPayAddress := operation_setting.PayAddress
	originalEpayID := operation_setting.EpayId
	originalEpayKey := operation_setting.EpayKey
	originalPayMethods := operation_setting.PayMethods
	t.Cleanup(func() {
		operation_setting.PayAddress = originalPayAddress
		operation_setting.EpayId = originalEpayID
		operation_setting.EpayKey = originalEpayKey
		operation_setting.PayMethods = originalPayMethods
	})

	operation_setting.PayAddress = "https://pay.example.com"
	operation_setting.EpayId = "epay_id"
	operation_setting.EpayKey = ""
	operation_setting.PayMethods = []map[string]string{{"type": "alipay"}}
	require.False(t, isEpayWebhookEnabled())

	operation_setting.EpayKey = "epay_key"
	require.True(t, isEpayWebhookEnabled())

	operation_setting.PayMethods = nil
	require.False(t, isEpayWebhookEnabled())
}

func TestEpayCallbacksVerifyBeforeSettlement(t *testing.T) {
	confirmPaymentComplianceForTest(t)
	originalPayAddress := operation_setting.PayAddress
	originalEpayID := operation_setting.EpayId
	originalEpayKey := operation_setting.EpayKey
	originalPayMethods := operation_setting.PayMethods
	originalServerAddress := system_setting.ServerAddress
	originalDB := model.DB
	t.Cleanup(func() {
		operation_setting.PayAddress = originalPayAddress
		operation_setting.EpayId = originalEpayID
		operation_setting.EpayKey = originalEpayKey
		operation_setting.PayMethods = originalPayMethods
		system_setting.ServerAddress = originalServerAddress
		model.DB = originalDB
	})
	operation_setting.PayAddress = "https://pay.example.com"
	operation_setting.EpayId = "epay_id"
	operation_setting.EpayKey = "test-key"
	operation_setting.PayMethods = []map[string]string{{"type": "alipay"}}
	system_setting.ServerAddress = "https://dashboard.example.com"
	// Rejected callbacks and valid non-success events must never reach settlement.
	// A nil database makes an accidental attempt to settle fail the test.
	model.DB = nil
	require.True(t, isEpayWebhookEnabled())

	// Both ambiguous maps below had this same valid signing string in v0.0.4.
	// This must fail because of parameter ambiguity, not a mismatched signature.
	ambiguousSign := epay.MD5String("money=1.00&name=item&out_trade_no=other&out_trade_no=order&pid=epay_id&trade_status=TRADE_SUCCESS&type=alipay", "test-key")
	pendingSign := epay.MD5String("money=1.00&name=item%26other&out_trade_no=order&pid=epay_id&trade_status=WAIT_BUYER_PAY&type=alipay", "test-key")
	cases := []struct {
		name         string
		productName  string
		tradeNo      string
		status       string
		sign         string
		validPending bool
	}{
		{"separator in product name", "item&out_trade_no=other", "order", epay.StatusTradeSuccess, ambiguousSign, false},
		{"separator in order number", "item", "other&out_trade_no=order", epay.StatusTradeSuccess, ambiguousSign, false},
		{"invalid signature", "item", "order", epay.StatusTradeSuccess, "invalid", false},
		{"missing signature", "item", "order", epay.StatusTradeSuccess, "", false},
		{"valid pending with literal percent escape", "item%26other", "order", "WAIT_BUYER_PAY", pendingSign, true},
	}
	endpoints := []struct {
		name             string
		path             string
		handler          gin.HandlerFunc
		status           int
		rejectedBody     string
		pendingBody      string
		rejectedLocation string
		pendingLocation  string
	}{
		{
			name: "topup notify", path: "/api/user/epay/notify", handler: EpayNotify,
			status: http.StatusOK, rejectedBody: "fail", pendingBody: "success",
		},
		{
			name: "subscription notify", path: "/api/subscription/epay/notify", handler: SubscriptionEpayNotify,
			status: http.StatusOK, rejectedBody: "fail", pendingBody: "fail",
		},
		{
			name: "subscription return", path: "/api/subscription/epay/return", handler: SubscriptionEpayReturn,
			status:           http.StatusFound,
			rejectedLocation: "https://dashboard.example.com/wallet?pay=fail",
			pendingLocation:  "https://dashboard.example.com/wallet?pay=pending",
		},
	}
	router := gin.New()
	for _, endpoint := range endpoints {
		router.Any(endpoint.path, endpoint.handler)
	}
	for _, endpoint := range endpoints {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			for _, tc := range cases {
				t.Run(endpoint.name+"/"+method+"/"+tc.name, func(t *testing.T) {
					params := url.Values{
						"pid": {"epay_id"}, "type": {"alipay"}, "money": {"1.00"},
						"name": {tc.productName}, "out_trade_no": {tc.tradeNo},
						"trade_status": {tc.status}, "sign_type": {"MD5"},
					}
					if tc.sign != "" {
						params.Set("sign", tc.sign)
					}
					request := httptest.NewRequest(method, endpoint.path+"?"+params.Encode(), nil)
					if method == http.MethodPost {
						request = httptest.NewRequest(method, endpoint.path, strings.NewReader(params.Encode()))
						request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
					}
					recorder := httptest.NewRecorder()
					require.NotPanics(t, func() { router.ServeHTTP(recorder, request) })
					assert.Equal(t, endpoint.status, recorder.Code)
					wantBody, wantLocation := endpoint.rejectedBody, endpoint.rejectedLocation
					if tc.validPending {
						wantBody, wantLocation = endpoint.pendingBody, endpoint.pendingLocation
					}
					if wantBody != "" {
						assert.Equal(t, wantBody, recorder.Body.String())
					}
					assert.Equal(t, wantLocation, recorder.Header().Get("Location"))
				})
			}
		}
	}
}

// No network or real payment credentials: signatures are generated locally.
func TestStripeWebhookSensitiveLogs(t *testing.T) {
	confirmPaymentComplianceForTest(t)
	oldAPI, oldSecret, oldPrice := setting.StripeApiSecret, setting.StripeWebhookSecret, setting.StripePriceId
	oldWriter, oldErrorWriter := gin.DefaultWriter, gin.DefaultErrorWriter
	t.Cleanup(func() {
		setting.StripeApiSecret, setting.StripeWebhookSecret, setting.StripePriceId = oldAPI, oldSecret, oldPrice
		gin.DefaultWriter, gin.DefaultErrorWriter = oldWriter, oldErrorWriter
	})
	setting.StripeApiSecret, setting.StripeWebhookSecret, setting.StripePriceId = "sk_test_synthetic", "whsec_synthetic_only", "price_synthetic"
	for _, tc := range []struct {
		name, body     string
		signed, broken bool
		status         int
		stage          string
	}{
		{"valid_completed", `{"id":"evt_synthetic","object":"event","type":"checkout.session.completed","data":{"object":{"status":"complete","payment_status":"paid","customer_email":"private@example.invalid"}}}`, true, false, 200, "dispatch"},
		{"invalid_signature", `{"customer_email":"private@example.invalid"}`, false, false, 400, "signature_verification"},
		{"signed_malformed", `{"private@example.invalid":`, true, false, 400, "signature_verification"},
		{"read_failure", "", false, true, 503, "read_body"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			gin.DefaultWriter, gin.DefaultErrorWriter = &logs, &logs
			r := gin.New()
			r.POST("/webhook", StripeWebhook)
			req := httptest.NewRequest(http.MethodPost, "/webhook?customer=private@example.invalid", strings.NewReader(tc.body))
			signature := "invalid-signature-synthetic"
			if tc.signed {
				now := time.Now().Unix()
				mac := hmac.New(sha256.New, []byte(setting.StripeWebhookSecret))
				fmt.Fprintf(mac, "%d.%s", now, tc.body)
				signature = fmt.Sprintf("t=%d,v1=%x", now, mac.Sum(nil))
			}
			req.Header.Set("Stripe-Signature", signature)
			if tc.broken {
				req.Body = io.NopCloser(stripeFailingBody{})
			}
			response := httptest.NewRecorder()
			r.ServeHTTP(response, req)
			require.Equal(t, tc.status, response.Code)
			assert.Contains(t, logs.String(), "stage="+tc.stage)
			assert.Contains(t, logs.String(), "sensitive_fields=omitted")
			for _, secret := range []string{"private@example.invalid", signature, setting.StripeWebhookSecret, "customer_email"} {
				assert.NotContains(t, logs.String(), secret)
			}
		})
	}
}

func TestPaymentWebhookSensitiveLogsOmitPayloads(t *testing.T) {
	confirmPaymentComplianceForTest(t)
	oldCreemAPIKey, oldCreemProducts, oldCreemSecret, oldCreemTestMode := setting.CreemApiKey, setting.CreemProducts, setting.CreemWebhookSecret, setting.CreemTestMode
	oldWaffoEnabled, oldWaffoSandbox := setting.WaffoEnabled, setting.WaffoSandbox
	oldWaffoAPIKey, oldWaffoPrivateKey, oldWaffoPublicKey := setting.WaffoSandboxApiKey, setting.WaffoSandboxPrivateKey, setting.WaffoSandboxPublicCert
	oldWriter, oldErrorWriter := gin.DefaultWriter, gin.DefaultErrorWriter
	t.Cleanup(func() {
		setting.CreemApiKey, setting.CreemProducts, setting.CreemWebhookSecret, setting.CreemTestMode = oldCreemAPIKey, oldCreemProducts, oldCreemSecret, oldCreemTestMode
		setting.WaffoEnabled, setting.WaffoSandbox = oldWaffoEnabled, oldWaffoSandbox
		setting.WaffoSandboxApiKey, setting.WaffoSandboxPrivateKey, setting.WaffoSandboxPublicCert = oldWaffoAPIKey, oldWaffoPrivateKey, oldWaffoPublicKey
		gin.DefaultWriter, gin.DefaultErrorWriter = oldWriter, oldErrorWriter
	})

	const payloadMarker = "private-synthetic@example.invalid"
	const signatureMarker = "synthetic-invalid-signature"
	const creemSecret = "synthetic-creem-webhook-secret"
	setting.CreemApiKey, setting.CreemProducts, setting.CreemWebhookSecret = "synthetic-api-key", `[{"productId":"synthetic-product"}]`, creemSecret
	setting.CreemTestMode = false

	t.Run("Creem", func(t *testing.T) {
		var logs bytes.Buffer
		gin.DefaultWriter, gin.DefaultErrorWriter = &logs, &logs
		router := gin.New()
		router.POST("/webhook", CreemWebhook)
		request := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(`{"customer_email":"`+payloadMarker+`"}`))
		request.Header.Set(CreemSignatureHeader, signatureMarker)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)

		require.Equal(t, http.StatusUnauthorized, response.Code)
		assert.Contains(t, logs.String(), "body_bytes=")
		for _, sensitive := range []string{payloadMarker, signatureMarker, creemSecret} {
			assert.NotContains(t, logs.String(), sensitive)
		}
	})

	t.Run("Creem missing secret test mode", func(t *testing.T) {
		setting.CreemWebhookSecret = ""
		setting.CreemTestMode = true
		var logs bytes.Buffer
		gin.DefaultWriter, gin.DefaultErrorWriter = &logs, &logs

		const syntheticBody = "{\"event\":\"synthetic-test-event\"}"
		const syntheticSignature = "synthetic-test-signature"
		assert.True(t, verifyCreemSignature(syntheticBody, syntheticSignature, setting.CreemWebhookSecret))
		assert.Contains(t, logs.String(), "reason=test_mode")
		assert.Contains(t, logs.String(), "body_bytes=")
		assert.Contains(t, logs.String(), "signature_present=true")
		assert.Contains(t, logs.String(), "sensitive_fields=omitted")
		assert.NotContains(t, logs.String(), syntheticBody)
		assert.NotContains(t, logs.String(), syntheticSignature)
	})

	t.Run("Waffo", func(t *testing.T) {
		privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
		require.NoError(t, err)
		privateKeyDER, err := x509.MarshalPKCS8PrivateKey(privateKey)
		require.NoError(t, err)
		publicKeyDER, err := x509.MarshalPKIXPublicKey(&privateKey.PublicKey)
		require.NoError(t, err)
		setting.WaffoEnabled, setting.WaffoSandbox = true, true
		setting.WaffoSandboxApiKey = "synthetic-waffo-api-key"
		setting.WaffoSandboxPrivateKey = base64.StdEncoding.EncodeToString(privateKeyDER)
		setting.WaffoSandboxPublicCert = base64.StdEncoding.EncodeToString(publicKeyDER)

		var logs bytes.Buffer
		gin.DefaultWriter, gin.DefaultErrorWriter = &logs, &logs
		router := gin.New()
		router.POST("/webhook", WaffoWebhook)
		request := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(`{"customer_email":"`+payloadMarker+`"}`))
		request.Header.Set("X-SIGNATURE", signatureMarker)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)

		require.Equal(t, http.StatusBadRequest, response.Code)
		assert.Contains(t, logs.String(), "body_bytes=")
		for _, sensitive := range []string{payloadMarker, signatureMarker, setting.WaffoSandboxPrivateKey} {
			assert.NotContains(t, logs.String(), sensitive)
		}
	})
}

func TestAnonymousPaymentWebhookBodyLimitRejectsBeforeHandler(t *testing.T) {
	previousLimit, oldWriter, oldErrorWriter := constant.AnonymousRequestBodyLimitKB, gin.DefaultWriter, gin.DefaultErrorWriter
	t.Cleanup(func() {
		constant.AnonymousRequestBodyLimitKB = previousLimit
		gin.DefaultWriter, gin.DefaultErrorWriter = oldWriter, oldErrorWriter
	})
	constant.AnonymousRequestBodyLimitKB = 1

	var logs bytes.Buffer
	gin.DefaultWriter, gin.DefaultErrorWriter = &logs, &logs
	handlerCalled := false
	router := gin.New()
	router.POST("/api/stripe/webhook", middleware.AnonymousRequestBodyLimit(), func(c *gin.Context) {
		handlerCalled = true
		StripeWebhook(c)
	})
	const marker = "synthetic-webhook-body-marker"
	request := httptest.NewRequest(http.MethodPost, "/api/stripe/webhook", strings.NewReader(marker+strings.Repeat("x", 1024)))
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)

	assert.Equal(t, http.StatusRequestEntityTooLarge, response.Code)
	assert.False(t, handlerCalled, "oversized payload must be rejected before the webhook handler")
	assert.NotContains(t, logs.String(), marker)
}

func TestPublicPaymentWebhooksStayClosedWithoutConfiguration(t *testing.T) {
	paymentSetting := operation_setting.GetPaymentSetting()
	oldCompliance, oldTerms := paymentSetting.ComplianceConfirmed, paymentSetting.ComplianceTermsVersion
	oldStripeAPI, oldStripeSecret, oldStripePrice := setting.StripeApiSecret, setting.StripeWebhookSecret, setting.StripePriceId
	oldCreemAPI, oldCreemProducts, oldCreemSecret := setting.CreemApiKey, setting.CreemProducts, setting.CreemWebhookSecret
	oldWaffoEnabled, oldWaffoSandbox := setting.WaffoEnabled, setting.WaffoSandbox
	oldWaffoAPI, oldWaffoPrivate, oldWaffoPublic := setting.WaffoApiKey, setting.WaffoPrivateKey, setting.WaffoPublicCert
	oldWaffoSandboxAPI, oldWaffoSandboxPrivate, oldWaffoSandboxPublic := setting.WaffoSandboxApiKey, setting.WaffoSandboxPrivateKey, setting.WaffoSandboxPublicCert
	t.Cleanup(func() {
		paymentSetting.ComplianceConfirmed, paymentSetting.ComplianceTermsVersion = oldCompliance, oldTerms
		setting.StripeApiSecret, setting.StripeWebhookSecret, setting.StripePriceId = oldStripeAPI, oldStripeSecret, oldStripePrice
		setting.CreemApiKey, setting.CreemProducts, setting.CreemWebhookSecret = oldCreemAPI, oldCreemProducts, oldCreemSecret
		setting.WaffoEnabled, setting.WaffoSandbox = oldWaffoEnabled, oldWaffoSandbox
		setting.WaffoApiKey, setting.WaffoPrivateKey, setting.WaffoPublicCert = oldWaffoAPI, oldWaffoPrivate, oldWaffoPublic
		setting.WaffoSandboxApiKey, setting.WaffoSandboxPrivateKey, setting.WaffoSandboxPublicCert = oldWaffoSandboxAPI, oldWaffoSandboxPrivate, oldWaffoSandboxPublic
	})
	paymentSetting.ComplianceConfirmed, paymentSetting.ComplianceTermsVersion = false, ""
	setting.StripeApiSecret, setting.StripeWebhookSecret, setting.StripePriceId = "", "", ""
	setting.CreemApiKey, setting.CreemProducts, setting.CreemWebhookSecret = "", "", ""
	setting.WaffoEnabled, setting.WaffoSandbox = false, false
	setting.WaffoApiKey, setting.WaffoPrivateKey, setting.WaffoPublicCert = "", "", ""
	setting.WaffoSandboxApiKey, setting.WaffoSandboxPrivateKey, setting.WaffoSandboxPublicCert = "", "", ""

	router := gin.New()
	router.POST("/api/stripe/webhook", middleware.AnonymousRequestBodyLimit(), StripeWebhook)
	router.POST("/api/creem/webhook", middleware.AnonymousRequestBodyLimit(), CreemWebhook)
	router.POST("/api/waffo/webhook", middleware.AnonymousRequestBodyLimit(), WaffoWebhook)
	for _, path := range []string{"/api/stripe/webhook", "/api/creem/webhook", "/api/waffo/webhook"} {
		request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"synthetic":"payload"}`))
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		assert.Equal(t, http.StatusForbidden, response.Code, path)
	}
}

type stripeFailingBody struct{}

func (stripeFailingBody) Read([]byte) (int, error) { return 0, errors.New("private@example.invalid") }
