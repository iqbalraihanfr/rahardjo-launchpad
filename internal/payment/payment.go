package payment

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const MaxWebhookSkew = 5 * time.Minute

type SumoPodPaymentResult struct {
	ProviderTxID string
	PaymentURL   string
	QRString     string
}

// CreateSumoPodSandboxPayment invokes SumoPod's Managed Payment Sandbox API to create a QRIS order.
func CreateSumoPodSandboxPayment(ctx context.Context, baseURL, apiKey, orderID string, amountIDR int64) (SumoPodPaymentResult, error) {
	if strings.TrimSpace(apiKey) == "" {
		return SumoPodPaymentResult{}, errors.New("sumopod sandbox api key is empty")
	}
	payload := map[string]any{
		"order_id":                 orderID,
		"amount":                   amountIDR,
		"currency":                 "IDR",
		"payment_method_type_code": "QRIS",
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return SumoPodPaymentResult{}, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(baseURL, "/")+"/payments", bytes.NewReader(body))
	if err != nil {
		return SumoPodPaymentResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Api-Key", apiKey)

	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return SumoPodPaymentResult{}, fmt.Errorf("sumopod sandbox request: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return SumoPodPaymentResult{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return SumoPodPaymentResult{}, fmt.Errorf("sumopod sandbox HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return SumoPodPaymentResult{}, fmt.Errorf("parse sumopod response: %w", err)
	}
	obj := parsed
	if data, ok := parsed["data"].(map[string]any); ok {
		obj = data
	}

	return SumoPodPaymentResult{
		ProviderTxID: firstString(obj, "payment_id", "id", "transaction_id"),
		PaymentURL:   firstString(obj, "payment_link_url", "payment_url", "checkout_url", "redirect_url", "url"),
		QRString:     firstString(obj, "payment_code", "qr_string", "qris", "qr_code"),
	}, nil
}

func firstString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func parseTimestamp(ts string, now time.Time) error {
	sec, err := strconv.ParseInt(strings.TrimSpace(ts), 10, 64)
	if err != nil {
		return errors.New("invalid webhook timestamp")
	}
	diff := math.Abs(float64(now.Unix() - sec))
	if diff > MaxWebhookSkew.Seconds() {
		return errors.New("webhook timestamp outside allowed window")
	}
	return nil
}

func decodeSvixSecret(secret string) ([]byte, error) {
	if strings.HasPrefix(secret, "whsec_") {
		raw := strings.TrimPrefix(secret, "whsec_")
		decoded, err := base64.StdEncoding.DecodeString(raw)
		if err != nil {
			decoded, err = base64.RawStdEncoding.DecodeString(raw)
			if err != nil {
				return nil, fmt.Errorf("decode whsec secret: %w", err)
			}
		}
		return decoded, nil
	}
	return []byte(secret), nil
}

// VerifyWebhookToken verifies SumoPod's static X-Webhook-Token header (whtok_...) in constant time.
func VerifyWebhookToken(secret, provided string) error {
	s := strings.TrimSpace(secret)
	p := strings.TrimSpace(provided)
	if s == "" {
		return errors.New("webhook token secret not configured")
	}
	if p == "" || len(p) != len(s) || subtle.ConstantTimeCompare([]byte(p), []byte(s)) != 1 {
		return errors.New("invalid webhook token")
	}
	return nil
}

// SignSvixSignature produces a Svix v1 signature header (used by tests and signed local replay).
func SignSvixSignature(secret, svixID, svixTimestamp string, rawBody []byte) (string, error) {
	if secret == "" || svixID == "" || svixTimestamp == "" {
		return "", errors.New("missing svix signature inputs")
	}
	key, err := decodeSvixSecret(secret)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(svixID))
	mac.Write([]byte("."))
	mac.Write([]byte(svixTimestamp))
	mac.Write([]byte("."))
	mac.Write(rawBody)
	return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil)), nil
}

// VerifySvixSignature validates Svix-style webhook headers (svix-id, svix-timestamp, svix-signature).
func VerifySvixSignature(secret, svixID, svixTimestamp string, rawBody []byte, sigHeader string, now time.Time) error {
	if strings.TrimSpace(secret) == "" {
		return errors.New("webhook secret not configured")
	}
	if strings.TrimSpace(svixID) == "" || strings.TrimSpace(sigHeader) == "" {
		return errors.New("missing svix headers")
	}
	if err := parseTimestamp(svixTimestamp, now); err != nil {
		return err
	}
	expectedHeader, err := SignSvixSignature(secret, svixID, svixTimestamp, rawBody)
	if err != nil {
		return err
	}
	expectedSig := strings.TrimPrefix(expectedHeader, "v1,")

	for _, token := range strings.Fields(sigHeader) {
		parts := strings.SplitN(token, ",", 2)
		if len(parts) != 2 || parts[0] != "v1" {
			continue
		}
		if subtle.ConstantTimeCompare([]byte(parts[1]), []byte(expectedSig)) == 1 {
			return nil
		}
	}
	return errors.New("invalid svix webhook signature")
}

// SignLocalHMAC signs rawBody with timestamp + "." + rawBody using HMAC-SHA256 hex.
func SignLocalHMAC(secret, timestamp string, rawBody []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp))
	mac.Write([]byte("."))
	mac.Write(rawBody)
	return "v1=" + hex.EncodeToString(mac.Sum(nil))
}

// VerifyLocalHMAC verifies X-Launchpad-Timestamp + X-Launchpad-Signature over rawBody in constant time.
func VerifyLocalHMAC(secret, timestamp string, rawBody []byte, sigHeader string, now time.Time) error {
	if strings.TrimSpace(secret) == "" {
		return errors.New("local webhook secret not configured")
	}
	if strings.TrimSpace(sigHeader) == "" {
		return errors.New("missing signature header")
	}
	if err := parseTimestamp(timestamp, now); err != nil {
		return err
	}
	expected := strings.TrimPrefix(SignLocalHMAC(secret, timestamp, rawBody), "v1=")
	provided := strings.TrimPrefix(strings.TrimSpace(sigHeader), "v1=")
	if len(provided) != len(expected) || subtle.ConstantTimeCompare([]byte(provided), []byte(expected)) != 1 {
		return errors.New("invalid webhook signature")
	}
	return nil
}
