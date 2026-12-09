package payment

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

func TestVerifySvixSignature(t *testing.T) {
	now := time.Unix(1796810000, 0)
	secret := "whsec_" + base64.StdEncoding.EncodeToString([]byte("super-secret-svix-key-1234567890"))
	body := []byte(`{"event":"payment.completed","data":{"order_id":"ORD-123","amount":100}}`)
	msgID := "msg_abc123"
	ts := strconv.FormatInt(now.Unix(), 10)

	sig, err := SignSvixSignature(secret, msgID, ts, body)
	if err != nil {
		t.Fatalf("sign svix: %v", err)
	}

	// Multiple space-delimited signatures should validate when at least one v1 signature matches.
	if err := VerifySvixSignature(secret, msgID, ts, body, "v1,badbase64== "+sig, now); err != nil {
		t.Fatalf("expected valid svix verification, got: %v", err)
	}

	if err := VerifySvixSignature(secret, msgID, ts, []byte(`{"tampered":true}`), sig, now); err == nil {
		t.Fatal("expected tampered body to fail verification")
	}

	staleTS := strconv.FormatInt(now.Add(-10*time.Minute).Unix(), 10)
	staleSig, _ := SignSvixSignature(secret, msgID, staleTS, body)
	if err := VerifySvixSignature(secret, msgID, staleTS, body, staleSig, now); err == nil {
		t.Fatal("expected stale timestamp to fail verification")
	}
}

func TestVerifyLocalHMAC(t *testing.T) {
	now := time.Unix(1796810000, 0)
	secret := "dev-local-webhook-secret"
	body := []byte(`{"event_id":"evt-1","order_id":"ORD-1","amount":100}`)
	ts := strconv.FormatInt(now.Unix(), 10)

	sig := SignLocalHMAC(secret, ts, body)
	if err := VerifyLocalHMAC(secret, ts, body, sig, now); err != nil {
		t.Fatalf("expected valid local HMAC, got: %v", err)
	}

	if err := VerifyLocalHMAC(secret, ts, []byte(`{"tampered":1}`), sig, now); err == nil {
		t.Fatal("expected tampered payload rejection")
	}

	staleTS := strconv.FormatInt(now.Add(10*time.Minute).Unix(), 10)
	if err := VerifyLocalHMAC(secret, staleTS, body, SignLocalHMAC(secret, staleTS, body), now); err == nil {
		t.Fatal("expected future timestamp skew rejection")
	}
}

func TestCreateSumoPodSandboxPayment(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/payments" || r.Method != http.MethodPost {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("X-Api-Key") != "sp_test_key" {
			t.Fatalf("missing X-Api-Key header")
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		if body["currency"] != "IDR" || body["payment_method_type_code"] != "QRIS" {
			t.Fatalf("unexpected payload: %v", body)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"payment_id":       "pay_sp_123",
			"payment_link_url": "https://pay-sandbox.sumopod.com/p/pay_sp_123",
			"payment_code":     "000201010212SUMOPODQR",
		})
	}))
	defer ts.Close()

	res, err := CreateSumoPodSandboxPayment(context.Background(), ts.URL+"/api/v1", "sp_test_key", "ORD-TEST1", 10000)
	if err != nil {
		t.Fatalf("create sandbox payment: %v", err)
	}
	if res.ProviderTxID != "pay_sp_123" || res.PaymentURL != "https://pay-sandbox.sumopod.com/p/pay_sp_123" || res.QRString != "000201010212SUMOPODQR" {
		t.Fatalf("unexpected parsed result: %+v", res)
	}
}

func TestVerifyWebhookToken(t *testing.T) {
	if err := VerifyWebhookToken("whtok_secret123", "whtok_secret123"); err != nil {
		t.Fatalf("expected valid webhook token, got: %v", err)
	}
	if err := VerifyWebhookToken("whtok_secret123", "whtok_wrong"); err == nil {
		t.Fatal("expected mismatch webhook token to fail")
	}
}
