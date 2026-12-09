package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alexedwards/scs/pgxstore"
	"github.com/alexedwards/scs/v2"
	"golang.org/x/crypto/bcrypt"

	"rahardjo.dev/launchpad/internal/ai"
	"rahardjo.dev/launchpad/internal/auth"
	"rahardjo.dev/launchpad/internal/config"
	"rahardjo.dev/launchpad/internal/payment"
	"rahardjo.dev/launchpad/internal/runner"
	"rahardjo.dev/launchpad/internal/store"
	"rahardjo.dev/launchpad/internal/web"
)

var slugRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{2,23}$`)

var dummyBcryptHash = mustDummyBcryptHash()

func mustDummyBcryptHash() []byte {
	h, err := bcrypt.GenerateFromPassword([]byte("rahardjo-dummy-timing-guard"), bcrypt.DefaultCost)
	if err != nil {
		panic(err)
	}
	return h
}

const maxActivePodsPerUser = 3

// Fixed ?authError= codes; never reflect free text or upstream errors into the redirect URL.
const (
	authErrGoogleDisabled     = "google_disabled"
	authErrGoogleDenied       = "google_denied"
	authErrPKCEInvalid        = "pkce_invalid"
	authErrGoogleVerifyFailed = "google_verify_failed"
	authErrAccountSaveFailed  = "account_save_failed"
	authErrSessionFailed      = "session_failed"
)

const (
	maxAITokens           = 4096
	staleAIUsageThreshold = 10 * time.Minute
)

var errSimulatedOutage = errors.New("simulated upstream outage (502)")

// faviconSVG is the Phosphor RocketLaunch (duotone) icon used as the console logo.
const faviconSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 256 256" fill="#4f46e5"><path d="M184,120v61.65a8,8,0,0,1-2.34,5.65l-34.35,34.35a8,8,0,0,1-13.57-4.53L128,176ZM136,72H74.35a8,8,0,0,0-5.65,2.34L34.35,108.69a8,8,0,0,0,4.53,13.57L80,128ZM40,216c37.65,0,50.69-19.69,54.56-28.18L68.18,161.44C59.69,165.31,40,178.35,40,216Z" opacity="0.2"/><path d="M223.85,47.12a16,16,0,0,0-15-15c-12.58-.75-44.73.4-71.41,27.07L132.69,64H74.36A15.91,15.91,0,0,0,63,68.68L28.7,103a16,16,0,0,0,9.07,27.16l38.47,5.37,44.21,44.21,5.37,38.49a15.94,15.94,0,0,0,10.78,12.92,16.11,16.11,0,0,0,5.1.83A15.91,15.91,0,0,0,153,227.3L187.32,193A15.91,15.91,0,0,0,192,181.64V123.31l4.77-4.77C223.45,91.86,224.6,59.71,223.85,47.12ZM74.36,80h42.33L77.16,119.52,40,114.34Zm74.41-9.45a76.65,76.65,0,0,1,59.11-22.47,76.46,76.46,0,0,1-22.42,59.16L128,164.68,91.32,128ZM176,181.64,141.67,216l-5.19-37.17L176,139.31Zm-74.16,9.5C97.34,201,82.29,224,40,224a8,8,0,0,1-8-8c0-42.29,23-57.34,32.86-61.85a8,8,0,0,1,6.64,14.56c-6.43,2.93-20.62,12.36-23.12,38.91,26.55-2.5,36-16.69,38.91-23.12a8,8,0,1,1,14.56,6.64Z"/></svg>`

type Server struct {
	cfg          config.Config
	store        *store.Store
	runner       runner.Runner
	aiUpstream   ai.Upstream
	sessions     *scs.SessionManager
	sessionStore *pgxstore.PostgresStore
	supabaseAuth *auth.SupabaseClient
	authLimiter  *RateLimiter
	mutLimiter   *RateLimiter
	now          func() time.Time
	sweepCancel  context.CancelFunc
	sweepWG      sync.WaitGroup
}

func New(cfg config.Config, st *store.Store, r runner.Runner, up ai.Upstream) *Server {
	var authLim, mutLim *RateLimiter
	if !cfg.DisableRateLimit {
		authLim = NewRateLimiter(20, time.Minute)
		mutLim = NewRateLimiter(90, time.Minute)
	}
	cleanupInterval := 10 * time.Minute
	if cfg.DisableRateLimit {
		cleanupInterval = 0
	}
	pgStore := pgxstore.NewWithCleanupInterval(st.Pool(), cleanupInterval)
	sm := scs.New()
	sm.Store = pgStore
	sm.Lifetime = 7 * 24 * time.Hour
	sm.IdleTimeout = 24 * time.Hour
	sm.HashTokenInStore = true
	sm.Cookie.Name = cfg.CookieName()
	sm.Cookie.Path = "/"
	sm.Cookie.HttpOnly = true
	sm.Cookie.SameSite = http.SameSiteLaxMode
	sm.Cookie.Secure = cfg.IsHTTPS()

	var sb *auth.SupabaseClient
	if cfg.HasSupabaseAuth() {
		sb = &auth.SupabaseClient{
			BaseURL: cfg.SupabaseURL,
			AnonKey: cfg.SupabaseAnonKey,
		}
	}

	s := &Server{
		cfg:          cfg,
		store:        st,
		runner:       r,
		aiUpstream:   up,
		sessions:     sm,
		sessionStore: pgStore,
		supabaseAuth: sb,
		authLimiter:  authLim,
		mutLimiter:   mutLim,
		now:          time.Now,
	}
	sweepCtx, sweepCancel := context.WithCancel(context.Background())
	s.sweepCancel = sweepCancel
	s.sweepWG.Add(1)
	go func() {
		defer s.sweepWG.Done()
		ticker := time.NewTicker(60 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-sweepCtx.Done():
				return
			case <-ticker.C:
				cctx, cancel := context.WithTimeout(sweepCtx, 15*time.Second)
				_ = s.SweepStaleStartingPods(cctx)
				if n, err := s.store.SweepStaleReservedAIUsage(cctx, staleAIUsageThreshold); err != nil {
					log.Printf("stale ai_usage sweep failed: %v", err)
				} else if n > 0 {
					log.Printf("stale ai_usage sweep processed %d reservation(s)", n)
				}
				cancel()
			}
		}
	}()
	return s
}

// Close releases background session cleanup goroutines cleanly on shutdown.
func (s *Server) Close() {
	if s.sweepCancel != nil {
		s.sweepCancel()
	}
	s.sweepWG.Wait()
	if s.sessionStore != nil {
		s.sessionStore.StopCleanup()
	}
}

// SetSupabaseAuthClient injects a custom Supabase client (used in integration tests).
func (s *Server) SetSupabaseAuthClient(c *auth.SupabaseClient) {
	s.supabaseAuth = c
}

func newID(prefix string) string {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return prefix + "_" + hex.EncodeToString(b)
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func sha256Hex(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any, maxBytes int64) bool {
	if !strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
		writeError(w, http.StatusUnsupportedMediaType, "Expected application/json")
		return false
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid JSON payload")
		return false
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		writeError(w, http.StatusBadRequest, "Trailing JSON data is not allowed")
		return false
	}
	return true
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("GET /{$}", s.handlePage(web.IndexHTML))
	mux.HandleFunc("GET /privacy", s.handlePage(web.PrivacyHTML))
	mux.HandleFunc("GET /terms", s.handlePage(web.TermsHTML))
	mux.HandleFunc("GET /favicon.ico", s.handleFavicon)
	mux.HandleFunc("GET /assets/styles.css", s.handleAsset("assets/styles.css", "text/css; charset=utf-8"))
	mux.HandleFunc("GET /assets/theme.js", s.handleAsset("assets/theme.js", "application/javascript; charset=utf-8"))
	mux.HandleFunc("GET /assets/qr.js", s.handleAsset("assets/qr.js", "application/javascript; charset=utf-8"))
	mux.HandleFunc("GET /assets/app.js", s.handleAsset("assets/app.js", "application/javascript; charset=utf-8"))

	mux.HandleFunc("GET /api/auth/google/start", s.handleGoogleStart)
	mux.HandleFunc("GET /api/auth/google/callback", s.handleGoogleCallback)
	mux.HandleFunc("POST /api/register", s.handleRegister)
	mux.HandleFunc("POST /api/login", s.handleLogin)
	mux.HandleFunc("POST /api/logout", s.handleLogout)
	mux.HandleFunc("GET /api/dashboard", s.handleDashboard)

	mux.HandleFunc("POST /api/keys", s.handleCreateKey)
	mux.HandleFunc("POST /api/keys/{id}/revoke", s.handleRevokeKey)

	mux.HandleFunc("POST /api/topups", s.handleCreateTopup)
	mux.HandleFunc("POST /api/webhooks/sumopod", s.handleSumoPodWebhook)
	mux.HandleFunc("POST /api/webhooks/sandbox", s.handleSandboxWebhook)
	mux.HandleFunc("POST /api/sandbox/confirm", s.handleSandboxConfirm)

	mux.HandleFunc("POST /api/projects", s.handleDeployPod)
	mux.HandleFunc("GET /api/projects/{id}", s.handleGetPod)
	mux.HandleFunc("GET /api/projects/{id}/logs", s.handlePodLogs)
	mux.HandleFunc("POST /api/projects/{id}/stop", s.handleStopPod)

	mux.HandleFunc("POST /api/ai", s.handlePlaygroundAI)
	mux.HandleFunc("POST /v1/chat/completions", s.handleOpenAICompletions)
	mux.HandleFunc("GET /v1/models", s.handleOpenAIModels)
	mux.HandleFunc("GET /v1/balance", s.handleOpenAIBalance)

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "Not found")
	})

	sessionHandler := s.sessions.LoadAndSave(mux)
	allowedHosts := s.cfg.AllowedHosts()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self' data:; font-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'none'")
		if s.cfg.IsHTTPS() {
			w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		}

		host := strings.ToLower(strings.TrimSpace(r.Host))
		if !s.isHostAllowed(host, r.URL.Path, r.Method, allowedHosts) {
			writeError(w, http.StatusForbidden, "Host not allowed")
			return
		}

		isMutating := r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch || r.Method == http.MethodDelete
		isWebhook := strings.HasPrefix(r.URL.Path, "/api/webhooks/")
		isBearerAPI := strings.HasPrefix(r.URL.Path, "/v1/")

		if isMutating && !isWebhook && !isBearerAPI {
			fetchSite := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")))
			if fetchSite == "cross-site" {
				writeError(w, http.StatusForbidden, "Cross-site request blocked")
				return
			}
			if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
				localOrigin := "http://" + host
				if !strings.EqualFold(origin, s.cfg.AppOrigin) && (s.cfg.IsProduction() || !strings.EqualFold(origin, localOrigin)) {
					writeError(w, http.StatusForbidden, "Origin not allowed")
					return
				}
			} else if s.cfg.IsProduction() && fetchSite != "same-origin" &&
				!strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
				// No Origin: only accept same-origin fetches or JSON bodies (cross-site JSON needs a CORS preflight).
				writeError(w, http.StatusForbidden, "Origin required")
				return
			}
		}

		ip := clientIP(r)
		now := s.now()
		if r.URL.Path == "/api/register" || r.URL.Path == "/api/login" || r.URL.Path == "/api/auth/google/start" || r.URL.Path == "/api/auth/google/callback" {
			if !s.authLimiter.Allow(ip, now) {
				writeError(w, http.StatusTooManyRequests, "Too many auth attempts; retry shortly")
				return
			}
		} else if isMutating && !isWebhook {
			if !s.mutLimiter.Allow(ip, now) {
				writeError(w, http.StatusTooManyRequests, "Rate limit exceeded; retry shortly")
				return
			}
		}

		sessionHandler.ServeHTTP(w, r)
	})
}

func (s *Server) isHostAllowed(host, path, method string, allowed map[string]bool) bool {
	if allowed[host] {
		return true
	}
	if method == http.MethodGet && path == "/healthz" {
		if strings.HasPrefix(host, "127.0.0.1") || strings.HasPrefix(host, "localhost") || strings.HasPrefix(host, "[::1]") {
			return true
		}
	}
	if !s.cfg.IsProduction() {
		if strings.HasPrefix(host, "127.0.0.1:") || strings.HasPrefix(host, "localhost:") || host == "127.0.0.1" || host == "localhost" {
			return true
		}
	}
	return false
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
	defer cancel()
	if err := s.store.Ping(ctx); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"status": "degraded", "db": "error"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":         "ok",
		"db":             "ok",
		"runtime":        s.runner.Mode(),
		"appEnv":         s.cfg.AppEnv,
		"sumoPodSandbox": s.cfg.HasSumoPodSandbox(),
		"liveAIUpstream": s.cfg.HasLiveAIUpstream(),
		"googleAuth":     s.supabaseAuth != nil && s.supabaseAuth.GoogleEnabled(ctx),
		"aiModel":        s.cfg.AIUpstreamModel,
		"starterCredits": s.cfg.StarterCredits,
	})
}

func (s *Server) handlePage(page []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(page)
	}
}

func (s *Server) handleFavicon(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "image/svg+xml")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, faviconSVG)
}

func (s *Server) handleAsset(name, contentType string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		data, err := web.AssetsFS.ReadFile(name)
		if err != nil {
			writeError(w, http.StatusNotFound, "Asset not found")
			return
		}
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Cache-Control", "public, max-age=300")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	}
}

func (s *Server) pkceCookieName() string {
	if s.cfg.IsHTTPS() {
		return "__Host-lp_pkce"
	}
	return "lp_pkce"
}

func (s *Server) issueSession(ctx context.Context, _ http.ResponseWriter, _ *http.Request, userID string) error {
	if err := s.sessions.RenewToken(ctx); err != nil {
		return err
	}
	s.sessions.Put(ctx, "user_id", userID)
	return nil
}

func (s *Server) requireSessionUser(w http.ResponseWriter, r *http.Request) (store.User, bool) {
	userID := strings.TrimSpace(s.sessions.GetString(r.Context(), "user_id"))
	if userID == "" {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return store.User{}, false
	}
	u, err := s.store.GetUserByID(r.Context(), userID)
	if err != nil {
		_ = s.sessions.Destroy(r.Context())
		writeError(w, http.StatusUnauthorized, "Session expired or invalid")
		return store.User{}, false
	}
	return u, true
}

func (s *Server) handleGoogleStart(w http.ResponseWriter, r *http.Request) {
	if s.supabaseAuth == nil || !s.supabaseAuth.GoogleEnabled(r.Context()) {
		http.Redirect(w, r, "/?authError="+url.QueryEscape(authErrGoogleDisabled), http.StatusSeeOther)
		return
	}
	verifier, challenge, err := auth.GeneratePKCE()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to initialize PKCE session")
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     s.pkceCookieName(),
		Value:    verifier,
		Path:     "/",
		MaxAge:   600,
		HttpOnly: true,
		Secure:   s.cfg.IsHTTPS(),
		SameSite: http.SameSiteLaxMode,
	})
	redirectTo := strings.TrimRight(s.cfg.AppOrigin, "/") + "/api/auth/google/callback"
	http.Redirect(w, r, s.supabaseAuth.GoogleAuthorizeURL(redirectTo, challenge), http.StatusFound)
}

func (s *Server) handleGoogleCallback(w http.ResponseWriter, r *http.Request) {
	pkceCookie, cookieErr := r.Cookie(s.pkceCookieName())
	http.SetCookie(w, &http.Cookie{
		Name:     s.pkceCookieName(),
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   s.cfg.IsHTTPS(),
		SameSite: http.SameSiteLaxMode,
	})

	redirectErr := func(code string) {
		http.Redirect(w, r, "/?authError="+url.QueryEscape(code), http.StatusSeeOther)
	}

	if s.supabaseAuth == nil {
		redirectErr(authErrGoogleDisabled)
		return
	}
	if errParam := strings.TrimSpace(r.URL.Query().Get("error")); errParam != "" {
		redirectErr(authErrGoogleDenied)
		return
	}
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	if code == "" || cookieErr != nil || strings.TrimSpace(pkceCookie.Value) == "" {
		redirectErr(authErrPKCEInvalid)
		return
	}

	ident, err := s.supabaseAuth.ExchangePKCE(r.Context(), code, strings.TrimSpace(pkceCookie.Value))
	if err != nil {
		log.Printf("google pkce exchange failed: %v", err)
		redirectErr(authErrGoogleVerifyFailed)
		return
	}

	u, created, err := s.store.UpsertOAuthUser(
		r.Context(),
		ident.Provider,
		ident.Subject,
		ident.Email,
		ident.PreferredName,
		newID("usr"),
		newID("oid"),
		func() string { return randomHex(2) },
	)
	if err != nil {
		log.Printf("oauth user upsert failed: %v", err)
		redirectErr(authErrAccountSaveFailed)
		return
	}
	// New accounts only: existing users must not receive a retroactive grant on their next login.
	if created && s.cfg.StarterCredits > 0 {
		if _, _, err := s.store.GrantStarterCredits(r.Context(), newID("ldg"), u.ID, s.cfg.StarterCredits); err != nil {
			log.Printf("oauth starter credit grant failed: %v", err)
		}
	}
	if err := s.issueSession(r.Context(), w, r, u.ID); err != nil {
		log.Printf("oauth session issue failed: %v", err)
		redirectErr(authErrSessionFailed)
		return
	}
	http.Redirect(w, r, "/#/overview", http.StatusSeeOther)
}

func (s *Server) requireAPIKeyUser(w http.ResponseWriter, r *http.Request) (store.User, store.APIKey, bool) {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if !strings.HasPrefix(auth, "Bearer ") {
		writeError(w, http.StatusUnauthorized, "Missing Authorization: Bearer <API_KEY>")
		return store.User{}, store.APIKey{}, false
	}
	rawKey := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	if rawKey == "" {
		writeError(w, http.StatusUnauthorized, "Empty API key")
		return store.User{}, store.APIKey{}, false
	}
	u, k, err := s.store.AuthenticateAPIKey(r.Context(), sha256Hex(rawKey))
	if err != nil {
		writeError(w, http.StatusUnauthorized, "Invalid or revoked API key")
		return store.User{}, store.APIKey{}, false
	}
	return u, k, true
}

func (s *Server) generateAPIKey(ctx context.Context, userID, name string, budgetLimit int64) (string, store.APIKey, error) {
	rawKey := "sk-rlp-" + randomHex(20)
	k, err := s.store.CreateAPIKey(ctx, store.APIKey{
		ID:          newID("key"),
		UserID:      userID,
		Name:        name,
		KeyPrefix:   rawKey[:14],
		KeyHash:     sha256Hex(rawKey),
		BudgetLimit: budgetLimit,
	})
	return rawKey, k, err
}

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if !decodeJSON(w, r, &in, 8*1024) {
		return
	}
	username := strings.ToLower(strings.TrimSpace(in.Username))
	if !slugRE.MatchString(username) {
		writeError(w, http.StatusBadRequest, "Username must be 3-24 lowercase letters, digits, or hyphens")
		return
	}
	if len(in.Password) < 8 || len(in.Password) > 72 {
		writeError(w, http.StatusBadRequest, "Password must be 8-72 characters")
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(in.Password), bcrypt.DefaultCost)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to process password")
		return
	}
	u, err := s.store.CreateUser(r.Context(), newID("usr"), username, string(hash))
	if errors.Is(err, store.ErrConflict) {
		writeError(w, http.StatusConflict, "Username already exists")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to create account")
		return
	}

	if s.cfg.StarterCredits > 0 {
		if bal, _, err := s.store.GrantStarterCredits(r.Context(), newID("ldg"), u.ID, s.cfg.StarterCredits); err != nil {
			log.Printf("starter credit grant failed: %v", err)
		} else {
			u.Balance = bal
		}
	}

	rawKey, _, err := s.generateAPIKey(r.Context(), u.ID, "default", 0)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to provision API key")
		return
	}
	if err := s.issueSession(r.Context(), w, r, u.ID); err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to create session")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"user":   u,
		"apiKey": rawKey,
	})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if !decodeJSON(w, r, &in, 8*1024) {
		return
	}
	username := strings.ToLower(strings.TrimSpace(in.Username))
	u, err := s.store.GetUserByUsername(r.Context(), username)
	// OAuth-only accounts store a non-bcrypt marker; compare against the dummy hash so
	// timing does not reveal whether a username exists or is OAuth-only.
	hasPassword := err == nil && strings.HasPrefix(u.PasswordHash, "$2")
	hashToCheck := dummyBcryptHash
	if hasPassword {
		hashToCheck = []byte(u.PasswordHash)
	}
	pwErr := bcrypt.CompareHashAndPassword(hashToCheck, []byte(in.Password))
	if !hasPassword || pwErr != nil {
		writeError(w, http.StatusUnauthorized, "Invalid username or password")
		return
	}
	if err := s.issueSession(r.Context(), w, r, u.ID); err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to start session")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"user": u})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	_ = s.sessions.Destroy(r.Context())
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requireSessionUser(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	deployments, err := s.store.ListDeployments(ctx, u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load deployments")
		return
	}
	runnerOnline := !s.runner.IsReal() || !s.runner.IsBreakerOpen()
	var inspectNames []string
	seenNames := make(map[string]bool, runner.MaxInspectBatch)
	for _, dep := range deployments {
		if isRealPod(dep) && dep.Status == "running" && dep.ContainerName != "" && !seenNames[dep.ContainerName] {
			seenNames[dep.ContainerName] = true
			inspectNames = append(inspectNames, dep.ContainerName)
			if len(inspectNames) >= runner.MaxInspectBatch {
				break
			}
		}
	}
	if len(inspectNames) > 0 && s.runner.IsReal() && !s.runner.IsBreakerOpen() {
		inspectCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		states, inspectErr := s.runner.InspectBatch(inspectCtx, inspectNames)
		cancel()
		if inspectErr != nil {
			runnerOnline = false
		} else {
			for i := range deployments {
				if isRealPod(deployments[i]) && deployments[i].Status == "running" {
					if state, found := states[deployments[i].ContainerName]; found && state == runner.InspectAbsent {
						if updated, err := s.store.UpdateDeploymentStatus(ctx, u.ID, deployments[i].ID, "stopped", true); err == nil {
							deployments[i] = updated
						}
					}
				}
			}
		}
	}

	keys, err := s.store.ListAPIKeys(ctx, u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load API keys")
		return
	}
	ledger, err := s.store.ListLedger(ctx, u.ID, 30)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load ledger")
		return
	}
	payments, err := s.store.ListPayments(ctx, u.ID, 20)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load payments")
		return
	}

	advisor := runner.ComputeSecurityAdvisor(s.cfg.AppEnv, s.runner.Mode())
	writeJSON(w, http.StatusOK, map[string]any{
		"user":            u,
		"deployments":     deployments,
		"templates":       s.runner.Templates(),
		"apiKeys":         keys,
		"ledger":          ledger,
		"payments":        payments,
		"securityAdvisor": advisor,
		"config": map[string]any{
			"appEnv":                s.cfg.AppEnv,
			"runnerMode":            s.runner.Mode(),
			"runnerOnline":          runnerOnline,
			"allowSandboxSimulator": s.cfg.AllowSandboxSimulator,
			"sumoPodSandbox":        s.cfg.HasSumoPodSandbox(),
			"liveAIUpstream":        s.cfg.HasLiveAIUpstream(),
			"podDeployCost":         s.cfg.PodDeployCost,
			"aiRequestCost":         s.cfg.AIRequestCost,
			"aiModel":               s.cfg.AIUpstreamModel,
			"aiFallbackModels":      s.cfg.AIUpstreamFallbackModels,
			"aiUpstreamName":        s.aiUpstream.Name(),
			"aiReasoningEffort":     s.cfg.EffectiveReasoningEffort(),
			"webhookUrl":            s.cfg.AppOrigin + "/api/webhooks/sumopod",
			"minTopupAmount":        s.cfg.MinTopupAmount(),
			"defaultTopupAmount":    s.cfg.DefaultTopupAmount(),
			"starterCredits":        s.cfg.StarterCredits,
		},
	})
}

func (s *Server) handleCreateKey(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requireSessionUser(w, r)
	if !ok {
		return
	}
	var in struct {
		Name        string `json:"name"`
		BudgetLimit int64  `json:"budgetLimit"`
	}
	if !decodeJSON(w, r, &in, 8*1024) {
		return
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = "api-key"
	}
	if len(name) > 32 || in.BudgetLimit < 0 {
		writeError(w, http.StatusBadRequest, "Invalid API key parameters")
		return
	}
	rawKey, keyRow, err := s.generateAPIKey(r.Context(), u.ID, name, in.BudgetLimit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to create API key")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"apiKey": keyRow,
		"rawKey": rawKey,
	})
}

func (s *Server) handleRevokeKey(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requireSessionUser(w, r)
	if !ok {
		return
	}
	keyID := r.PathValue("id")
	err := s.store.RevokeAPIKey(r.Context(), u.ID, keyID)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "API key not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to revoke API key")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleCreateTopup(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requireSessionUser(w, r)
	if !ok {
		return
	}
	var in struct {
		Amount int64 `json:"amount"`
	}
	if !decodeJSON(w, r, &in, 8*1024) {
		return
	}
	minTopup := s.cfg.MinTopupAmount()
	maxTopup := int64(100000)
	if s.cfg.HasSumoPodSandbox() {
		maxTopup = 1000000
	}
	if in.Amount == 0 {
		in.Amount = s.cfg.DefaultTopupAmount()
	}
	if in.Amount < minTopup || in.Amount > maxTopup {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("Top-up amount must be between %d and %d", minTopup, maxTopup))
		return
	}

	orderID := "ORD-" + strings.ToUpper(randomHex(6))
	provider := "sandbox"
	var txID, payURL, qrStr string

	if s.cfg.HasSumoPodSandbox() {
		res, err := payment.CreateSumoPodSandboxPayment(r.Context(), s.cfg.SumoPodPayBaseURL, s.cfg.SumoPodPayAPIKey, orderID, in.Amount)
		if err != nil {
			log.Printf("sumopod sandbox create payment error: %v", err)
			writeError(w, http.StatusBadGateway, "SumoPod Sandbox rejected payment creation")
			return
		}
		provider = "sumopod"
		txID = res.ProviderTxID
		payURL = res.PaymentURL
		qrStr = res.QRString
	}

	p, err := s.store.CreatePayment(r.Context(), store.Payment{
		ID:           newID("pay"),
		UserID:       u.ID,
		Provider:     provider,
		OrderID:      orderID,
		ProviderTxID: txID,
		Amount:       in.Amount,
		Status:       "pending",
		PaymentURL:   payURL,
		QRString:     qrStr,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to record payment order")
		return
	}
	writeJSON(w, http.StatusCreated, p)
}

func (s *Server) handleSumoPodWebhook(w http.ResponseWriter, r *http.Request) {
	secret := s.cfg.SumoPodPayWebhookSecret
	if strings.TrimSpace(secret) == "" {
		writeError(w, http.StatusServiceUnavailable, "SumoPod webhook secret not configured")
		return
	}
	rawBody, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64*1024))
	if err != nil {
		writeError(w, http.StatusBadRequest, "Invalid webhook body")
		return
	}
	svixID := strings.TrimSpace(r.Header.Get("svix-id"))
	if strings.HasPrefix(secret, "whtok_") {
		if err := payment.VerifyWebhookToken(secret, r.Header.Get("X-Webhook-Token")); err != nil {
			writeError(w, http.StatusUnauthorized, "Invalid SumoPod webhook token")
			return
		}
	} else {
		svixTS := r.Header.Get("svix-timestamp")
		svixSig := r.Header.Get("svix-signature")
		if err := payment.VerifySvixSignature(secret, svixID, svixTS, rawBody, svixSig, s.now()); err != nil {
			writeError(w, http.StatusUnauthorized, "Invalid SumoPod webhook signature")
			return
		}
	}

	var payload map[string]any
	if err := json.Unmarshal(rawBody, &payload); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid JSON webhook payload")
		return
	}
	data, _ := payload["data"].(map[string]any)
	eventType := pickStr(payload, "event_type", "event", "type", "status")
	if eventType == "" && data != nil {
		eventType = pickStr(data, "event_type", "event", "type", "status")
	}
	normalizedEvent := strings.ToLower(strings.TrimSpace(eventType))
	// Fail closed: an empty or unknown event never settles a payment.
	if normalizedEvent != "payment.completed" &&
		normalizedEvent != "payment.paid" &&
		normalizedEvent != "completed" &&
		normalizedEvent != "paid" &&
		normalizedEvent != "settled" &&
		normalizedEvent != "success" {
		writeJSON(w, http.StatusOK, map[string]any{"ignored": true, "event": eventType})
		return
	}

	orderID := pickStr(payload, "order_id")
	if orderID == "" && data != nil {
		orderID = pickStr(data, "order_id")
		if orderID == "" {
			if meta, ok := data["metadata"].(map[string]any); ok {
				orderID = pickStr(meta, "order_id")
			}
		}
	}
	if orderID == "" {
		writeError(w, http.StatusBadRequest, "Missing order_id in webhook payload")
		return
	}

	providerTxID := pickStr(payload, "payment_id", "transaction_id", "id")
	if providerTxID == "" && data != nil {
		providerTxID = pickStr(data, "payment_id", "transaction_id", "id")
	}
	amount := pickInt64(payload, "amount")
	if amount == 0 && data != nil {
		amount = pickInt64(data, "amount")
	}
	eventID := svixID
	if eventID == "" {
		if providerTxID != "" {
			eventID = "whtok-" + providerTxID
		} else {
			eventID = "whtok-" + orderID
		}
	}

	applied, bal, err := s.store.ApplyPaymentWebhook(r.Context(), newID("ldg"), "sumopod", orderID, eventID, providerTxID, amount, map[string]any{
		"event_id": eventID,
		"source":   "sumopod-webhook",
	})
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "Order not found")
		return
	}
	if errors.Is(err, store.ErrAmountMismatch) {
		writeError(w, http.StatusConflict, "Amount mismatch")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to apply payment webhook")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"applied": applied,
		"balance": bal,
		"orderId": orderID,
		"eventId": eventID,
	})
}

func (s *Server) handleSandboxWebhook(w http.ResponseWriter, r *http.Request) {
	rawBody, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64*1024))
	if err != nil {
		writeError(w, http.StatusBadRequest, "Invalid webhook body")
		return
	}
	ts := r.Header.Get("X-Launchpad-Timestamp")
	sig := r.Header.Get("X-Launchpad-Signature")
	if err := payment.VerifyLocalHMAC(s.cfg.WebhookSecret, ts, rawBody, sig, s.now()); err != nil {
		writeError(w, http.StatusUnauthorized, "Invalid webhook signature")
		return
	}
	var in struct {
		EventID      string `json:"event_id"`
		OrderID      string `json:"order_id"`
		ProviderTxID string `json:"provider_tx_id"`
		Amount       int64  `json:"amount"`
		Status       string `json:"status"`
	}
	if err := json.Unmarshal(rawBody, &in); err != nil || strings.TrimSpace(in.OrderID) == "" || strings.TrimSpace(in.EventID) == "" {
		writeError(w, http.StatusBadRequest, "order_id and event_id are required")
		return
	}
	if !strings.EqualFold(strings.TrimSpace(in.Status), "completed") {
		writeJSON(w, http.StatusOK, map[string]any{"ignored": true, "status": in.Status})
		return
	}

	applied, bal, err := s.store.ApplyPaymentWebhook(r.Context(), newID("ldg"), "sandbox", in.OrderID, in.EventID, in.ProviderTxID, in.Amount, map[string]any{
		"event_id": in.EventID,
		"source":   "signed-sandbox-webhook",
	})
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "Order not found")
		return
	}
	if errors.Is(err, store.ErrAmountMismatch) {
		writeError(w, http.StatusConflict, "Amount mismatch")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to apply webhook")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"applied": applied,
		"balance": bal,
		"orderId": in.OrderID,
		"eventId": in.EventID,
	})
}

func (s *Server) handleSandboxConfirm(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.AllowSandboxSimulator {
		writeError(w, http.StatusNotFound, "Sandbox simulator is disabled")
		return
	}
	u, ok := s.requireSessionUser(w, r)
	if !ok {
		return
	}
	var in struct {
		OrderID string `json:"orderId"`
	}
	if !decodeJSON(w, r, &in, 8*1024) {
		return
	}
	p, err := s.store.GetPaymentForUser(r.Context(), u.ID, strings.TrimSpace(in.OrderID))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "Order not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to query order")
		return
	}
	if p.Provider != "sandbox" {
		writeError(w, http.StatusForbidden, "Only local sandbox orders can be confirmed with the simulator")
		return
	}

	eventID := "evt-" + p.OrderID
	payloadBytes, _ := json.Marshal(map[string]any{
		"event_id":       eventID,
		"order_id":       p.OrderID,
		"provider_tx_id": "simtx-" + p.OrderID,
		"amount":         p.Amount,
		"status":         "completed",
	})
	now := s.now()
	ts := strconv.FormatInt(now.Unix(), 10)
	sig := payment.SignLocalHMAC(s.cfg.WebhookSecret, ts, payloadBytes)
	if err := payment.VerifyLocalHMAC(s.cfg.WebhookSecret, ts, payloadBytes, sig, now); err != nil {
		writeError(w, http.StatusInternalServerError, "Self-signed webhook verification failed")
		return
	}

	applied, bal, err := s.store.ApplyPaymentWebhook(r.Context(), newID("ldg"), p.Provider, p.OrderID, eventID, "simtx-"+p.OrderID, p.Amount, map[string]any{
		"event_id": eventID,
		"source":   "signed-simulator-replay",
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to settle top-up")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"applied":      applied,
		"balance":      bal,
		"orderId":      p.OrderID,
		"eventId":      eventID,
		"signedReplay": true,
	})
}

func (s *Server) handleDeployPod(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requireSessionUser(w, r)
	if !ok {
		return
	}
	var in struct {
		Name     string `json:"name"`
		Template string `json:"template"`
	}
	if !decodeJSON(w, r, &in, 8*1024) {
		return
	}
	name := strings.ToLower(strings.TrimSpace(in.Name))
	if !slugRE.MatchString(name) {
		writeError(w, http.StatusBadRequest, "Pod name must be 3-24 lowercase letters, digits, or hyphens")
		return
	}
	templateID := strings.TrimSpace(in.Template)
	if templateID == "" {
		templateID = "heartbeat-worker"
	}
	if !runner.IsAllowedTemplate(templateID) {
		writeError(w, http.StatusBadRequest, "Template not in allowlist")
		return
	}
	if s.runner.IsReal() && s.runner.IsBreakerOpen() {
		writeError(w, http.StatusServiceUnavailable, "Container runner offline; try again shortly")
		return
	}

	advisor := runner.ComputeSecurityAdvisor(s.cfg.AppEnv, s.runner.Mode())
	depID := "pod-" + randomHex(6)
	dep, bal, err := s.store.CreateDeploymentAtomically(r.Context(), store.Deployment{
		ID:            depID,
		UserID:        u.ID,
		Name:          name,
		Template:      templateID,
		Runtime:       s.runner.Mode(),
		Status:        "starting",
		SecurityScore: advisor.Score,
		CostCredits:   s.cfg.PodDeployCost,
	}, newID("ldg"), maxActivePodsPerUser)
	if errors.Is(err, store.ErrDeploymentLimit) {
		writeError(w, http.StatusConflict, "Demo limit: max 3 active pods per account")
		return
	}
	if errors.Is(err, store.ErrInsufficientCredits) {
		writeError(w, http.StatusPaymentRequired, "Insufficient demo credits to deploy pod")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to reserve pod deployment")
		return
	}

	startParent := context.WithoutCancel(r.Context())
	startCtx, cancel := context.WithTimeout(startParent, 12*time.Second)
	containerName, hardening, err := s.runner.Start(startCtx, u.ID, depID, templateID)
	cancel()
	if err != nil {
		log.Printf("runner start failed (%s): %v", depID, err)
		if s.runner.IsReal() {
			stopCtx, stopCancel := context.WithTimeout(startParent, 5*time.Second)
			if bs, ok := s.runner.(bypassBreakerStopper); ok {
				_ = bs.StopBypassBreaker(stopCtx, u.ID, "launchpad-"+depID)
			} else {
				_ = s.runner.Stop(stopCtx, u.ID, "launchpad-"+depID)
			}
			stopCancel()
		}
		refCtx, refCancel := context.WithTimeout(startParent, 5*time.Second)
		if refErr := s.store.FailAndRefundDeployment(refCtx, u.ID, depID, newID("ldg"), s.cfg.PodDeployCost, runnerFailureReason(err)); refErr != nil {
			log.Printf("runner refund failed (%s): %v", depID, refErr)
		}
		refCancel()
		switch {
		case errors.Is(err, runner.ErrRunnerCapacity):
			writeError(w, http.StatusTooManyRequests, "Runner capacity limit reached; credits refunded")
		case errors.Is(err, runner.ErrRunnerRejected):
			writeError(w, http.StatusBadRequest, "Runner rejected pod specification; credits refunded")
		default:
			writeError(w, http.StatusServiceUnavailable, "Container runtime unavailable; credits refunded")
		}
		return
	}

	status := "simulated"
	if s.runner.IsReal() {
		status = "running"
	}
	hardeningBytes, _ := json.Marshal(hardening)
	finCtx, finCancel := context.WithTimeout(startParent, 5*time.Second)
	dep, err = s.store.FinalizeDeploymentStart(finCtx, u.ID, depID, containerName, status, advisor.Score, hardeningBytes)
	finCancel()
	if errors.Is(err, store.ErrNotFound) {
		if s.runner.IsReal() && containerName != "" {
			stopCtx, stopCancel := context.WithTimeout(startParent, 5*time.Second)
			if bs, ok := s.runner.(bypassBreakerStopper); ok {
				_ = bs.StopBypassBreaker(stopCtx, u.ID, containerName)
			} else {
				_ = s.runner.Stop(stopCtx, u.ID, containerName)
			}
			stopCancel()
		}
		writeError(w, http.StatusConflict, "Pod state changed while starting")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to finalize pod state")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"deployment": dep,
		"balance":    bal,
	})
}

func (s *Server) handleGetPod(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requireSessionUser(w, r)
	if !ok {
		return
	}
	dep, err := s.store.GetDeployment(r.Context(), u.ID, r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "Pod not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load pod")
		return
	}
	if dep.Status == "starting" {
		writeError(w, http.StatusConflict, "Pod is still starting; retry shortly")
		return
	}
	if isRealPod(dep) && dep.Status == "running" && s.runner.IsReal() && !s.runner.IsBreakerOpen() && dep.ContainerName != "" {
		inspectCtx, cancel := context.WithTimeout(r.Context(), 1500*time.Millisecond)
		states, inspectErr := s.runner.InspectBatch(inspectCtx, []string{dep.ContainerName})
		cancel()
		if inspectErr == nil && states[dep.ContainerName] == runner.InspectAbsent {
			if updated, uErr := s.store.UpdateDeploymentStatus(r.Context(), u.ID, dep.ID, "stopped", true); uErr == nil {
				dep = updated
			}
		}
	}
	writeJSON(w, http.StatusOK, dep)
}

func (s *Server) handlePodLogs(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requireSessionUser(w, r)
	if !ok {
		return
	}
	dep, err := s.store.GetDeployment(r.Context(), u.ID, r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "Pod not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load pod")
		return
	}
	if dep.Status == "starting" {
		writeError(w, http.StatusConflict, "Pod is still starting; retry shortly")
		return
	}
	var logsText string
	if isRealPod(dep) {
		if !s.runner.IsReal() || s.runner.IsBreakerOpen() {
			logsText = "Runner sementara offline — log container tidak tersedia saat ini."
		} else {
			logsText, err = s.runner.Logs(r.Context(), u.ID, dep.ContainerName)
			if err != nil {
				if errors.Is(err, runner.ErrRunnerUnavailable) {
					logsText = "Runner sementara offline — log container tidak tersedia saat ini."
				} else {
					logsText = fmt.Sprintf("Container %s sudah tidak berjalan.", dep.ContainerName)
				}
			}
		}
	} else {
		logsText, _ = runner.NewSimulated().Logs(r.Context(), u.ID, dep.ContainerName)
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": dep.ID, "status": dep.Status, "logs": logsText})
}

func (s *Server) handleStopPod(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requireSessionUser(w, r)
	if !ok {
		return
	}
	dep, err := s.store.GetDeployment(r.Context(), u.ID, r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "Pod not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load pod")
		return
	}
	if dep.Status == "starting" {
		writeError(w, http.StatusConflict, "Pod is still starting; retry shortly")
		return
	}
	deferred := false
	if isRealPod(dep) && dep.ContainerName != "" {
		if !s.runner.IsReal() || s.runner.IsBreakerOpen() {
			deferred = true
		} else if stopErr := s.runner.Stop(r.Context(), u.ID, dep.ContainerName); stopErr != nil {
			switch {
			case errors.Is(stopErr, runner.ErrRunnerNotFound):
				// Container is already absent on runnerd; proceed to mark DB stopped.
			case errors.Is(stopErr, runner.ErrRunnerRejected):
				writeError(w, http.StatusBadGateway, "Runner rejected pod stop request")
				return
			default:
				deferred = true
			}
		}
	}
	dep, err = s.store.UpdateDeploymentStatus(r.Context(), u.ID, dep.ID, "stopped", true)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to update pod status")
		return
	}
	if deferred {
		writeJSON(w, http.StatusAccepted, map[string]any{
			"deployment": dep,
			"cleanup":    "deferred",
		})
		return
	}
	writeJSON(w, http.StatusOK, dep)
}

// SweepStaleStartingPods cleans up and idempotently refunds deployments stuck in starting beyond 2 minutes.
func (s *Server) SweepStaleStartingPods(ctx context.Context) error {
	stale, err := s.store.ListStaleStartingDeployments(ctx, 2*time.Minute, 20)
	if err != nil {
		return err
	}
	for _, dep := range stale {
		if isRealPod(dep) && s.runner.IsReal() && !s.runner.IsBreakerOpen() {
			name := dep.ContainerName
			if name == "" {
				name = "launchpad-" + dep.ID
			}
			stopCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			_ = s.runner.Stop(stopCtx, dep.UserID, name)
			cancel()
		}
		refCtx, refCancel := context.WithTimeout(ctx, 5*time.Second)
		_ = s.store.FailAndRefundDeployment(refCtx, dep.UserID, dep.ID, newID("ldg"), dep.CostCredits, "start_timeout")
		refCancel()
	}
	return nil
}

type bypassBreakerStopper interface {
	StopBypassBreaker(ctx context.Context, ownerID, containerName string) error
}

func isRealPod(dep store.Deployment) bool {
	return dep.Runtime == "local-docker" || dep.Runtime == "remote-docker"
}

func runnerFailureReason(err error) string {
	switch {
	case errors.Is(err, runner.ErrRunnerCapacity):
		return "runner_capacity"
	case errors.Is(err, runner.ErrRunnerRejected):
		return "runner_rejected"
	case errors.Is(err, runner.ErrRunnerUnavailable):
		return "runner_unavailable"
	default:
		return "runner_start_failed"
	}
}

type aiCompletionResult struct {
	resp            ai.ChatResponse
	reserved        int64
	charged         int64
	refundedCredits int64
	balance         int64
	requestedModel  string
	refunded        bool
	code            int
	errMsg          string
}

// aiFailureReason maps upstream errors to fixed ledger sentinels so raw error text
// (URLs, upstream bodies) never lands in ledger_entries.metadata.
func aiFailureReason(err error) string {
	var netErr interface{ Timeout() bool }
	switch {
	case errors.Is(err, errSimulatedOutage):
		return "simulated_outage"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return "upstream_timeout"
	default:
		return "upstream_error"
	}
}

func (s *Server) executeAICompletion(ctx context.Context, user store.User, apiKeyID string, req ai.ChatRequest, simulateErr bool) aiCompletionResult {
	if len(req.Messages) == 0 {
		return aiCompletionResult{code: http.StatusBadRequest, errMsg: "messages must contain at least one item"}
	}
	totalBytes := 0
	for _, m := range req.Messages {
		trimmed := strings.TrimSpace(m.Content)
		if trimmed == "" {
			return aiCompletionResult{code: http.StatusBadRequest, errMsg: "message content must not be empty"}
		}
		totalBytes += len(trimmed)
	}
	if totalBytes > 4000 {
		return aiCompletionResult{code: http.StatusBadRequest, errMsg: "prompt exceeds 4000 bytes limit"}
	}
	reqModel := strings.TrimSpace(req.Model)
	if reqModel == "" || strings.EqualFold(reqModel, "gpt-4o-mini") || strings.EqualFold(reqModel, "default") {
		reqModel = s.cfg.AIUpstreamModel
	}
	if !slices.Contains(s.cfg.AllowedAIModels(), reqModel) {
		return aiCompletionResult{code: http.StatusBadRequest, errMsg: "Unsupported model"}
	}
	req.Model = reqModel
	req.MaxTokens = min(max(req.MaxTokens, 0), maxAITokens)
	req.MaxCompletionTokens = min(max(req.MaxCompletionTokens, 0), maxAITokens)
	if req.Temperature != nil && (*req.Temperature < 0 || *req.Temperature > 2) {
		return aiCompletionResult{code: http.StatusBadRequest, errMsg: "temperature must be between 0 and 2"}
	}
	switch effort := strings.ToLower(strings.TrimSpace(req.ReasoningEffort)); effort {
	case "", "low", "medium", "high":
		req.ReasoningEffort = effort
	default:
		return aiCompletionResult{code: http.StatusBadRequest, errMsg: "reasoning_effort must be one of low, medium, high"}
	}
	requestedModel := req.Model

	reserved := s.cfg.AIRequestCost
	usageID := newID("aiu")
	if _, err := s.store.ReserveAIUsage(ctx, usageID, newID("ldg"), user.ID, apiKeyID, requestedModel, s.aiUpstream.Name(), reserved); err != nil {
		if errors.Is(err, store.ErrInsufficientCredits) {
			return aiCompletionResult{code: http.StatusPaymentRequired, errMsg: "Insufficient demo credits"}
		}
		if errors.Is(err, store.ErrBudgetExceeded) {
			return aiCompletionResult{code: http.StatusPaymentRequired, errMsg: "API key budget limit exceeded"}
		}
		return aiCompletionResult{code: http.StatusInternalServerError, errMsg: "Failed to reserve credits"}
	}

	var resp ai.ChatResponse
	var err error
	if simulateErr {
		err = errSimulatedOutage
	} else {
		resp, err = s.aiUpstream.ChatCompletion(ctx, req)
	}
	if err != nil {
		log.Printf("ai upstream error (%s): %v", usageID, err)
		refCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		refundBal, refundErr := s.store.RefundAIUsage(refCtx, usageID, newID("ldg"), user.ID, apiKeyID, reserved, aiFailureReason(err))
		if refundErr != nil {
			// The stale ai_usage sweeper retries this refund later; report the real (still reserved) balance.
			log.Printf("ai refund failed (%s): %v", usageID, refundErr)
			var heldBal int64
			if cur, err := s.store.GetUserByID(refCtx, user.ID); err == nil {
				heldBal = cur.Balance
			}
			return aiCompletionResult{balance: heldBal, requestedModel: requestedModel, code: http.StatusBadGateway, errMsg: "AI upstream error; refund pending"}
		}
		return aiCompletionResult{balance: refundBal, requestedModel: requestedModel, refunded: true, code: http.StatusBadGateway, errMsg: "AI upstream error; reserved credits refunded"}
	}

	actual := ai.CalculateTokenCredits(resp.Model, resp.Usage, reserved)
	settleCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	finalBal, err := s.store.SettleAIUsage(settleCtx, usageID, newID("ldg"), user.ID, apiKeyID, reserved, actual, resp.Usage.PromptTokens, resp.Usage.CompletionTokens)
	if err != nil {
		return aiCompletionResult{code: http.StatusInternalServerError, errMsg: "Failed to settle AI usage"}
	}
	return aiCompletionResult{
		resp:            resp,
		reserved:        reserved,
		charged:         actual,
		refundedCredits: reserved - actual,
		balance:         finalBal,
		requestedModel:  requestedModel,
		code:            http.StatusOK,
	}
}

func (s *Server) handlePlaygroundAI(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requireSessionUser(w, r)
	if !ok {
		return
	}
	var in struct {
		Prompt        string `json:"prompt"`
		Model         string `json:"model"`
		SimulateError bool   `json:"simulateError"`
	}
	if !decodeJSON(w, r, &in, 16*1024) {
		return
	}
	if in.SimulateError && !s.cfg.AllowSandboxSimulator {
		writeError(w, http.StatusForbidden, "Sandbox simulator is disabled")
		return
	}
	content := strings.TrimSpace(in.Prompt)
	res := s.executeAICompletion(r.Context(), u, "", ai.ChatRequest{
		Model:    in.Model,
		Messages: []ai.ChatMessage{{Role: "user", Content: content}},
	}, in.SimulateError)
	if res.code != http.StatusOK {
		writeJSON(w, res.code, map[string]any{"error": res.errMsg, "balance": res.balance, "refunded": res.refunded})
		return
	}
	replyText := ""
	if len(res.resp.Choices) > 0 {
		replyText = res.resp.Choices[0].Message.Content
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"reply":           replyText,
		"model":           res.resp.Model,
		"requestedModel":  res.requestedModel,
		"failover":        !strings.EqualFold(res.resp.Model, res.requestedModel),
		"upstream":        s.aiUpstream.Name(),
		"usage":           res.resp.Usage,
		"reserved":        res.reserved,
		"charged":         res.charged,
		"refundedCredits": res.refundedCredits,
		"balance":         res.balance,
	})
}

func (s *Server) handleOpenAICompletions(w http.ResponseWriter, r *http.Request) {
	u, keyRow, ok := s.requireAPIKeyUser(w, r)
	if !ok {
		return
	}
	var req ai.ChatRequest
	if !decodeJSON(w, r, &req, 32*1024) {
		return
	}
	res := s.executeAICompletion(r.Context(), u, keyRow.ID, req, false)
	if res.code != http.StatusOK {
		w.Header().Set("X-Launchpad-Balance", strconv.FormatInt(res.balance, 10))
		writeJSON(w, res.code, map[string]any{
			"error": map[string]any{
				"message": res.errMsg,
				"type":    "launchpad_gateway_error",
				"code":    res.code,
			},
			"balance": res.balance,
		})
		return
	}
	w.Header().Set("X-Launchpad-Balance", strconv.FormatInt(res.balance, 10))
	w.Header().Set("X-Launchpad-Credits-Reserved", strconv.FormatInt(res.reserved, 10))
	w.Header().Set("X-Launchpad-Credits-Charged", strconv.FormatInt(res.charged, 10))
	w.Header().Set("X-Launchpad-Credits-Refunded", strconv.FormatInt(res.refundedCredits, 10))
	w.Header().Set("X-Launchpad-Upstream-Model", res.resp.Model)
	writeJSON(w, http.StatusOK, res.resp)
}

func (s *Server) handleOpenAIModels(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := s.requireAPIKeyUser(w, r); !ok {
		return
	}
	models := make([]map[string]any, 0, 1+len(s.cfg.AIUpstreamFallbackModels))
	seen := make(map[string]struct{}, 1+len(s.cfg.AIUpstreamFallbackModels))
	addModel := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		models = append(models, map[string]any{
			"id":                  id,
			"object":              "model",
			"owned_by":            "rahardjo-launchpad",
			"credits_per_request": s.cfg.AIRequestCost,
		})
	}
	addModel(s.cfg.AIUpstreamModel)
	for _, fb := range s.cfg.AIUpstreamFallbackModels {
		addModel(fb)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data":   models,
	})
}

func (s *Server) handleOpenAIBalance(w http.ResponseWriter, r *http.Request) {
	u, k, ok := s.requireAPIKeyUser(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"username":    u.Username,
		"balance":     u.Balance,
		"keyPrefix":   k.KeyPrefix,
		"keySpent":    k.Spent,
		"budgetLimit": k.BudgetLimit,
	})
}

func pickStr(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func pickInt64(m map[string]any, keys ...string) int64 {
	for _, k := range keys {
		switch v := m[k].(type) {
		case float64:
			return int64(v)
		case int64:
			return v
		case string:
			raw := strings.TrimSpace(v)
			if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
				return n
			}
			if f, err := strconv.ParseFloat(raw, 64); err == nil {
				return int64(f)
			}
		}
	}
	return 0
}
