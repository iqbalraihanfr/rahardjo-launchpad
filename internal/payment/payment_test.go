package payment

import (
	"encoding/base64"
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
