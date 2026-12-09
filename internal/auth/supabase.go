package auth

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/MicahParks/keyfunc/v3"
	"github.com/golang-jwt/jwt/v5"
)

var defaultSupabaseHTTPClient = &http.Client{
	Timeout: 12 * time.Second,
	Transport: &http.Transport{
		MaxIdleConns:        64,
		MaxIdleConnsPerHost: 16,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 5 * time.Second,
	},
}

// Identity holds verified user attributes returned from Supabase Auth (GoTrue).
type Identity struct {
	Provider      string
	Subject       string
	Email         string
	PreferredName string
}

// SupabaseClient orchestrates server-side Supabase PKCE OAuth and cryptographic JWT/JWKS verification.
type SupabaseClient struct {
	BaseURL string
	AnonKey string
	Client  *http.Client
	Now     func() time.Time

	mu          sync.Mutex
	cachedKF    keyfunc.Keyfunc
	cachedEmpty bool
	cachedAt    time.Time

	gMu        sync.Mutex
	gEnabled   bool
	gCheckedAt time.Time
}

type supabaseClaims struct {
	Email        string `json:"email"`
	UserMetadata struct {
		FullName string `json:"full_name"`
		Name     string `json:"name"`
		UserName string `json:"user_name"`
	} `json:"user_metadata"`
	AppMetadata appMetadata `json:"app_metadata"`
	jwt.RegisteredClaims
}

type appMetadata struct {
	Provider  string   `json:"provider"`
	Providers []string `json:"providers"`
}

// checkGoogleProvider rejects identities with no Google link (e.g. email-only or github-only users).
// An empty provider is tolerated because some Supabase tokens omit app_metadata. Supabase keeps the
// first sign-up provider in `provider` and lists linked identities in `providers`.
func checkGoogleProvider(m appMetadata) error {
	p := strings.ToLower(strings.TrimSpace(m.Provider))
	if p == "" || p == "google" {
		return nil
	}
	for _, linked := range m.Providers {
		if strings.EqualFold(strings.TrimSpace(linked), "google") {
			return nil
		}
	}
	return fmt.Errorf("supabase identity provider %q is not google", p)
}

// GeneratePKCE produces an RFC 7636 S256 verifier and challenge pair.
func GeneratePKCE() (verifier, challenge string, err error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", "", err
	}
	verifier = base64.RawURLEncoding.EncodeToString(buf)
	sum := sha256.Sum256([]byte(verifier))
	challenge = base64.RawURLEncoding.EncodeToString(sum[:])
	return verifier, challenge, nil
}

// GoogleAuthorizeURL builds the Supabase GoTrue /auth/v1/authorize redirect URL with PKCE S256.
func (c *SupabaseClient) GoogleAuthorizeURL(redirectTo, codeChallenge string) string {
	base := strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	u, _ := url.Parse(base + "/auth/v1/authorize")
	q := u.Query()
	q.Set("provider", "google")
	q.Set("redirect_to", redirectTo)
	q.Set("code_challenge", codeChallenge)
	q.Set("code_challenge_method", "s256")
	u.RawQuery = q.Encode()
	return u.String()
}

func (c *SupabaseClient) httpClient() *http.Client {
	if c.Client != nil {
		return c.Client
	}
	return defaultSupabaseHTTPClient
}

func (c *SupabaseClient) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// GoogleEnabled probes Supabase GoTrue /auth/v1/settings (cached for 60s, fail-closed false)
// to verify whether the Google OAuth provider is currently enabled before advertising it in UI/start.
func (c *SupabaseClient) GoogleEnabled(ctx context.Context) bool {
	if strings.TrimSpace(c.BaseURL) == "" || strings.TrimSpace(c.AnonKey) == "" {
		return false
	}

	c.gMu.Lock()
	if !c.gCheckedAt.IsZero() && c.now().Before(c.gCheckedAt.Add(60*time.Second)) {
		enabled := c.gEnabled
		c.gMu.Unlock()
		return enabled
	}
	c.gMu.Unlock()

	probeCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
	defer cancel()

	enabled := false
	endpoint := strings.TrimRight(c.BaseURL, "/") + "/auth/v1/settings"
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, endpoint, nil)
	if err == nil {
		req.Header.Set("apikey", c.AnonKey)
		if resp, doErr := c.httpClient().Do(req); doErr == nil {
			defer resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				var out struct {
					External struct {
						Google bool `json:"google"`
					} `json:"external"`
				}
				if err := json.NewDecoder(io.LimitReader(resp.Body, 128*1024)).Decode(&out); err == nil {
					enabled = out.External.Google
				}
			}
		}
	}

	c.gMu.Lock()
	c.gEnabled = enabled
	c.gCheckedAt = c.now()
	c.gMu.Unlock()
	return enabled
}

// ExchangePKCE exchanges an authorization code + PKCE verifier with Supabase GoTrue and verifies the token.
func (c *SupabaseClient) ExchangePKCE(ctx context.Context, authCode, codeVerifier string) (Identity, error) {
	if strings.TrimSpace(c.BaseURL) == "" || strings.TrimSpace(c.AnonKey) == "" {
		return Identity{}, errors.New("supabase auth is not configured")
	}
	if strings.TrimSpace(authCode) == "" || strings.TrimSpace(codeVerifier) == "" {
		return Identity{}, errors.New("missing auth_code or code_verifier")
	}

	reqBody, err := json.Marshal(map[string]string{
		"auth_code":     authCode,
		"code_verifier": codeVerifier,
	})
	if err != nil {
		return Identity{}, err
	}

	endpoint := strings.TrimRight(c.BaseURL, "/") + "/auth/v1/token?grant_type=pkce"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(reqBody))
	if err != nil {
		return Identity{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("apikey", c.AnonKey)

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return Identity{}, fmt.Errorf("supabase token request: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return Identity{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Identity{}, fmt.Errorf("supabase token HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	var tokenResp struct {
		AccessToken string `json:"access_token"`
		User        struct {
			ID           string `json:"id"`
			Email        string `json:"email"`
			UserMetadata struct {
				FullName string `json:"full_name"`
				Name     string `json:"name"`
				UserName string `json:"user_name"`
			} `json:"user_metadata"`
		} `json:"user"`
	}
	if err := json.Unmarshal(raw, &tokenResp); err != nil {
		return Identity{}, fmt.Errorf("decode supabase token response: %w", err)
	}
	if strings.TrimSpace(tokenResp.AccessToken) == "" {
		return Identity{}, errors.New("supabase returned empty access_token")
	}

	id, err := c.verifyAccessToken(ctx, tokenResp.AccessToken)
	if err != nil {
		return Identity{}, err
	}
	if id.Email == "" {
		id.Email = strings.TrimSpace(tokenResp.User.Email)
	}
	if id.PreferredName == "" {
		id.PreferredName = firstNonEmpty(
			tokenResp.User.UserMetadata.UserName,
			tokenResp.User.UserMetadata.FullName,
			tokenResp.User.UserMetadata.Name,
		)
	}
	return id, nil
}

func (c *SupabaseClient) verifyAccessToken(ctx context.Context, accessToken string) (Identity, error) {
	kf, emptySet, err := c.getKeyfunc(ctx, false)
	if err != nil {
		return Identity{}, err
	}
	if emptySet {
		return c.fetchVerifiedUser(ctx, accessToken)
	}

	claims, err := c.parseWithKeyfunc(accessToken, kf)
	if err != nil {
		// Retry once with a fresh JWKS fetch in case of key rotation.
		if kfFresh, emptyFresh, freshErr := c.getKeyfunc(ctx, true); freshErr == nil && !emptyFresh {
			if claimsFresh, errFresh := c.parseWithKeyfunc(accessToken, kfFresh); errFresh == nil {
				claims = claimsFresh
				err = nil
			}
		}
	}
	if err != nil {
		return Identity{}, fmt.Errorf("verify supabase jwt: %w", err)
	}
	if strings.TrimSpace(claims.Subject) == "" {
		return Identity{}, errors.New("supabase jwt missing subject claim")
	}
	if err := checkGoogleProvider(claims.AppMetadata); err != nil {
		return Identity{}, err
	}
	return Identity{
		Provider: "supabase_google",
		Subject:  strings.TrimSpace(claims.Subject),
		Email:    strings.TrimSpace(claims.Email),
		PreferredName: firstNonEmpty(
			claims.UserMetadata.UserName,
			claims.UserMetadata.FullName,
			claims.UserMetadata.Name,
		),
	}, nil
}

func (c *SupabaseClient) parseWithKeyfunc(accessToken string, kf keyfunc.Keyfunc) (supabaseClaims, error) {
	var claims supabaseClaims
	issuer := strings.TrimRight(c.BaseURL, "/") + "/auth/v1"
	tok, err := jwt.ParseWithClaims(
		accessToken,
		&claims,
		kf.Keyfunc,
		jwt.WithValidMethods([]string{"ES256", "RS256", "EdDSA"}),
		jwt.WithIssuer(issuer),
		jwt.WithAudience("authenticated"),
		jwt.WithExpirationRequired(),
		jwt.WithTimeFunc(c.now),
	)
	if err != nil || tok == nil || !tok.Valid {
		if err != nil {
			return supabaseClaims{}, err
		}
		return supabaseClaims{}, errors.New("invalid jwt signature or claims")
	}
	return claims, nil
}

func (c *SupabaseClient) getKeyfunc(ctx context.Context, forceRefresh bool) (keyfunc.Keyfunc, bool, error) {
	c.mu.Lock()
	if !forceRefresh && c.cachedAt.Add(15*time.Minute).After(c.now()) {
		if c.cachedEmpty {
			c.mu.Unlock()
			return nil, true, nil
		}
		if c.cachedKF != nil {
			kf := c.cachedKF
			c.mu.Unlock()
			return kf, false, nil
		}
	}
	c.mu.Unlock()

	jwksURL := strings.TrimRight(c.BaseURL, "/") + "/auth/v1/.well-known/jwks.json"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, jwksURL, nil)
	if err != nil {
		return nil, false, err
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, false, fmt.Errorf("fetch supabase jwks: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return nil, false, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, false, fmt.Errorf("supabase jwks HTTP %d", resp.StatusCode)
	}

	var envelope struct {
		Keys []json.RawMessage `json:"keys"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, false, fmt.Errorf("parse supabase jwks: %w", err)
	}
	if len(envelope.Keys) == 0 {
		c.mu.Lock()
		c.cachedKF = nil
		c.cachedEmpty = true
		c.cachedAt = c.now()
		c.mu.Unlock()
		return nil, true, nil
	}

	kf, err := keyfunc.NewJWKSetJSON(raw)
	if err != nil {
		return nil, false, fmt.Errorf("init jwk keyfunc: %w", err)
	}
	c.mu.Lock()
	c.cachedKF = kf
	c.cachedEmpty = false
	c.cachedAt = c.now()
	c.mu.Unlock()
	return kf, false, nil
}

func (c *SupabaseClient) fetchVerifiedUser(ctx context.Context, accessToken string) (Identity, error) {
	endpoint := strings.TrimRight(c.BaseURL, "/") + "/auth/v1/user"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return Identity{}, err
	}
	req.Header.Set("apikey", c.AnonKey)
	req.Header.Set("Authorization", "Bearer "+accessToken)

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return Identity{}, fmt.Errorf("supabase userinfo request: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 128*1024))
	if err != nil {
		return Identity{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return Identity{}, fmt.Errorf("supabase userinfo HTTP %d", resp.StatusCode)
	}

	var out struct {
		ID           string `json:"id"`
		Email        string `json:"email"`
		UserMetadata struct {
			FullName string `json:"full_name"`
			Name     string `json:"name"`
			UserName string `json:"user_name"`
		} `json:"user_metadata"`
		AppMetadata appMetadata `json:"app_metadata"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return Identity{}, fmt.Errorf("decode supabase userinfo: %w", err)
	}
	if strings.TrimSpace(out.ID) == "" {
		return Identity{}, errors.New("supabase userinfo missing id")
	}
	if err := checkGoogleProvider(out.AppMetadata); err != nil {
		return Identity{}, err
	}
	return Identity{
		Provider: "supabase_google",
		Subject:  strings.TrimSpace(out.ID),
		Email:    strings.TrimSpace(out.Email),
		PreferredName: firstNonEmpty(
			out.UserMetadata.UserName,
			out.UserMetadata.FullName,
			out.UserMetadata.Name,
		),
	}, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}
