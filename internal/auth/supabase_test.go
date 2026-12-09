package auth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func TestGeneratePKCEAndAuthorizeURL(t *testing.T) {
	verifier, challenge, err := GeneratePKCE()
	if err != nil {
		t.Fatalf("GeneratePKCE failed: %v", err)
	}
	if len(verifier) < 43 {
		t.Fatalf("expected 43+ char verifier, got %d", len(verifier))
	}
	sum := sha256.Sum256([]byte(verifier))
	wantChallenge := base64.RawURLEncoding.EncodeToString(sum[:])
	if challenge != wantChallenge {
		t.Fatalf("PKCE S256 mismatch: got %s, want %s", challenge, wantChallenge)
	}

	c := &SupabaseClient{BaseURL: "https://example.supabase.co/", AnonKey: "sb_publishable_test"}
	rawURL := c.GoogleAuthorizeURL("https://launchpad.rahardjo.dev/api/auth/google/callback", challenge)
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("invalid authorize URL: %v", err)
	}
	q := u.Query()
	if u.Path != "/auth/v1/authorize" || q.Get("provider") != "google" || q.Get("code_challenge_method") != "s256" || q.Get("code_challenge") != challenge {
		t.Fatalf("unexpected authorize URL %s", rawURL)
	}
}

func TestExchangePKCEVerifiesES256JWKSAndRejectsTamperedTokens(t *testing.T) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate ECDSA key: %v", err)
	}
	const kid = "test-p256-kid"

	var srvURL string
	now := time.Unix(1700000000, 0)
	mode := "valid"
	provider := "google"
	var providers []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth/v1/.well-known/jwks.json":
			xBytes := priv.PublicKey.X.FillBytes(make([]byte, 32))
			yBytes := priv.PublicKey.Y.FillBytes(make([]byte, 32))
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"keys": []map[string]any{
					{
						"kty": "EC",
						"crv": "P-256",
						"alg": "ES256",
						"use": "sig",
						"kid": kid,
						"x":   base64.RawURLEncoding.EncodeToString(xBytes),
						"y":   base64.RawURLEncoding.EncodeToString(yBytes),
					},
				},
			})
		case "/auth/v1/token":
			if r.Header.Get("apikey") != "sb_publishable_mock" {
				http.Error(w, "missing apikey", http.StatusUnauthorized)
				return
			}
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["auth_code"] != "code-123" || body["code_verifier"] != "verifier-abc" {
				http.Error(w, "invalid pkce", http.StatusBadRequest)
				return
			}

			exp := now.Add(5 * time.Minute)
			if mode == "expired" {
				exp = now.Add(-5 * time.Minute)
			}
			iss := srvURL + "/auth/v1"
			aud := jwt.ClaimStrings{"authenticated"}
			if mode == "wrong-aud" {
				aud = jwt.ClaimStrings{"anon"}
			}
			if mode == "no-aud" {
				aud = nil
			}
			claims := supabaseClaims{
				Email:       "iqbal@example.com",
				AppMetadata: appMetadata{Provider: provider, Providers: providers},
				RegisteredClaims: jwt.RegisteredClaims{
					Issuer:    iss,
					Audience:  aud,
					Subject:   "sub-uuid-001",
					ExpiresAt: jwt.NewNumericDate(exp),
					IssuedAt:  jwt.NewNumericDate(now),
				},
			}
			claims.UserMetadata.FullName = "Iqbal Rahardjo"
			tok := jwt.NewWithClaims(jwt.SigningMethodES256, claims)
			tok.Header["kid"] = kid
			signed, _ := tok.SignedString(priv)
			if mode == "tampered" {
				signed = signed[:len(signed)-4] + "XXXX"
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": signed})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	client := &SupabaseClient{
		BaseURL: srv.URL,
		AnonKey: "sb_publishable_mock",
		Client:  srv.Client(),
		Now:     func() time.Time { return now },
	}

	id, err := client.ExchangePKCE(context.Background(), "code-123", "verifier-abc")
	if err != nil {
		t.Fatalf("expected valid JWKS exchange, got err=%v", err)
	}
	if id.Subject != "sub-uuid-001" || id.Email != "iqbal@example.com" || id.PreferredName != "Iqbal Rahardjo" {
		t.Fatalf("unexpected identity: %+v", id)
	}

	mode = "tampered"
	if _, err := client.ExchangePKCE(context.Background(), "code-123", "verifier-abc"); err == nil {
		t.Fatalf("expected error on tampered JWT signature")
	}

	mode = "expired"
	if _, err := client.ExchangePKCE(context.Background(), "code-123", "verifier-abc"); err == nil {
		t.Fatalf("expected error on expired JWT")
	}

	for _, m := range []string{"wrong-aud", "no-aud"} {
		mode = m
		if _, err := client.ExchangePKCE(context.Background(), "code-123", "verifier-abc"); err == nil {
			t.Fatalf("expected error on JWT audience mode %q", m)
		}
	}

	mode = "valid"
	for _, p := range []string{"email", "github"} {
		provider = p
		if _, err := client.ExchangePKCE(context.Background(), "code-123", "verifier-abc"); err == nil {
			t.Fatalf("expected non-google provider %q to be rejected", p)
		}
	}
	provider = ""
	if _, err := client.ExchangePKCE(context.Background(), "code-123", "verifier-abc"); err != nil {
		t.Fatalf("expected empty app_metadata.provider to be tolerated, got %v", err)
	}
	// Email-first account that later linked Google: provider stays "email", providers lists google.
	provider, providers = "email", []string{"email", "google"}
	if _, err := client.ExchangePKCE(context.Background(), "code-123", "verifier-abc"); err != nil {
		t.Fatalf("expected linked google identity to be accepted, got %v", err)
	}
	providers = []string{"email", "github"}
	if _, err := client.ExchangePKCE(context.Background(), "code-123", "verifier-abc"); err == nil {
		t.Fatalf("expected account without a linked google identity to be rejected")
	}
}

func TestExchangePKCEEmptyJWKSFallsBackToUserEndpoint(t *testing.T) {
	userProvider := "google"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth/v1/.well-known/jwks.json":
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{}})
		case "/auth/v1/token":
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "hs256-opaque-token"})
		case "/auth/v1/user":
			if !strings.EqualFold(r.Header.Get("Authorization"), "Bearer hs256-opaque-token") {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":           "legacy-sub-99",
				"email":        "legacy@example.com",
				"app_metadata": map[string]any{"provider": userProvider},
			})
		}
	}))
	defer srv.Close()

	client := &SupabaseClient{BaseURL: srv.URL, AnonKey: "anon-legacy", Client: srv.Client()}
	id, err := client.ExchangePKCE(context.Background(), "c", "v")
	if err != nil {
		t.Fatalf("expected userinfo fallback to succeed, got %v", err)
	}
	if id.Subject != "legacy-sub-99" || id.Email != "legacy@example.com" {
		t.Fatalf("unexpected fallback identity: %+v", id)
	}

	userProvider = "email"
	if _, err := client.ExchangePKCE(context.Background(), "c", "v"); err == nil {
		t.Fatalf("expected userinfo with app_metadata.provider=email to be rejected")
	}
}

func TestGoogleEnabledCachingAndFailClosed(t *testing.T) {
	now := time.Unix(1700000000, 0)
	var hits int
	status := http.StatusOK
	googleOn := true

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/auth/v1/settings" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("apikey") != "sb_anon" {
			http.Error(w, "missing apikey", http.StatusUnauthorized)
			return
		}
		hits++
		if status != http.StatusOK {
			http.Error(w, "upstream error", status)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"external": map[string]any{"google": googleOn},
		})
	}))
	defer srv.Close()

	c := &SupabaseClient{
		BaseURL: srv.URL,
		AnonKey: "sb_anon",
		Client:  srv.Client(),
		Now:     func() time.Time { return now },
	}

	if !c.GoogleEnabled(context.Background()) {
		t.Fatalf("expected GoogleEnabled=true initially")
	}
	if !c.GoogleEnabled(context.Background()) {
		t.Fatalf("expected cached GoogleEnabled=true within TTL")
	}
	if hits != 1 {
		t.Fatalf("expected 1 settings request within 60s TTL, got %d", hits)
	}

	// Advance clock past 60s TTL and simulate disabled Google provider -> false.
	now = now.Add(61 * time.Second)
	googleOn = false
	if c.GoogleEnabled(context.Background()) {
		t.Fatalf("expected GoogleEnabled=false after provider disabled")
	}
	if hits != 2 {
		t.Fatalf("expected settings refresh after TTL, got hits=%d", hits)
	}

	// Simulate upstream HTTP 500 -> fail-closed false.
	now = now.Add(61 * time.Second)
	googleOn = true
	status = http.StatusInternalServerError
	if c.GoogleEnabled(context.Background()) {
		t.Fatalf("expected fail-closed false on HTTP 500")
	}
}
