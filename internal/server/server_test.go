package server_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"rahardjo.dev/launchpad/internal/ai"
	"rahardjo.dev/launchpad/internal/auth"
	"rahardjo.dev/launchpad/internal/config"
	"rahardjo.dev/launchpad/internal/payment"
	"rahardjo.dev/launchpad/internal/runner"
	"rahardjo.dev/launchpad/internal/server"
	"rahardjo.dev/launchpad/internal/store"
)

func testDSN() string {
	if v := strings.TrimSpace(os.Getenv("DATABASE_URL")); v != "" {
		return v
	}
	return "postgres://launchpad:launchpad@127.0.0.1:5433/launchpad?sslmode=disable"
}

func setupTestEnv(t *testing.T, up ai.Upstream, mutators ...func(*config.Config)) (*store.Store, config.Config, http.Handler, *pgxpool.Pool) {
	st, cfg, h, pool, _ := setupTestEnvWithRunner(t, up, runner.NewSimulated(), mutators...)
	return st, cfg, h, pool
}

func setupTestEnvWithRunner(t *testing.T, up ai.Upstream, podRunner runner.Runner, mutators ...func(*config.Config)) (*store.Store, config.Config, http.Handler, *pgxpool.Pool, *server.Server) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	pool, err := pgxpool.New(ctx, testDSN())
	if err != nil {
		t.Fatalf("connect test postgres: %v", err)
	}
	t.Cleanup(pool.Close)

	st := store.New(pool)
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("migrate test db: %v", err)
	}
	if err := st.ResetForTest(ctx); err != nil {
		t.Fatalf("reset test db: %v", err)
	}

	cfg := config.Config{
		Port:                    "8080",
		AppEnv:                  "development",
		AppOrigin:               "http://127.0.0.1:8080",
		DatabaseURL:             testDSN(),
		WebhookSecret:           "test-local-webhook-secret-0123456789abcdef",
		AllowSandboxSimulator:   true,
		SumoPodPayWebhookSecret: "whsec_" + base64.StdEncoding.EncodeToString([]byte("sumopod-test-webhook-secret-32b!")),
		AIUpstreamModel:         "gpt-4o-mini",
		PodDeployCost:           10,
		AIRequestCost:           8,
		DisableRateLimit:        true,
	}
	for _, fn := range mutators {
		fn(&cfg)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("invalid test config: %v", err)
	}
	if up == nil {
		up = &ai.MockUpstream{AllowSimulatedFailure: true}
	}
	if podRunner == nil {
		podRunner = runner.NewSimulated()
	}

	srv := server.New(cfg, st, podRunner, up)
	t.Cleanup(srv.Close)
	return st, cfg, srv.Handler(), pool, srv
}

func doReq(h http.Handler, method, rawURL, body string, cookies []*http.Cookie, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, rawURL, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func decodeMap(t *testing.T, rec *httptest.ResponseRecorder, wantCode int) map[string]any {
	t.Helper()
	if rec.Code != wantCode {
		t.Fatalf("want HTTP %d, got %d: %s", wantCode, rec.Code, rec.Body.String())
	}
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode JSON: %v (body=%s)", err, rec.Body.String())
	}
	return m
}

func TestFailClosedProdDockerGuard(t *testing.T) {
	bad := config.Config{
		Port:          "8080",
		AppEnv:        "production",
		AppOrigin:     "https://launchpad.rahardjo.dev",
		DatabaseURL:   "postgres://u:p@postgres:5432/launchpad?sslmode=disable",
		WebhookSecret: "prod-webhook-secret-0123456789abcdef",
		LocalDocker:   true,
		AIRequestCost: 8,
	}
	if err := bad.Validate(); err == nil {
		t.Fatal("expected production + LocalDocker=true to fail closed")
	}

	good := bad
	good.LocalDocker = false
	if err := good.Validate(); err != nil {
		t.Fatalf("expected production + LocalDocker=false to validate cleanly, got: %v", err)
	}
}

func TestAuthAndTenantIsolation(t *testing.T) {
	// Verify production HTTPS host allowlist & __Host- cookie flags.
	_, _, prodHandler, _ := setupTestEnv(t, nil, func(c *config.Config) {
		c.AppEnv = "production"
		c.AppOrigin = "https://launchpad.rahardjo.dev"
	})

	badHost := doReq(prodHandler, http.MethodGet, "https://evil.example/", "", nil, nil)
	if badHost.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for untrusted host, got %d", badHost.Code)
	}
	healthLocal := doReq(prodHandler, http.MethodGet, "http://127.0.0.1:8080/healthz", "", nil, nil)
	if healthLocal.Code != http.StatusOK {
		t.Fatalf("expected loopback /healthz 200 in production, got %d: %s", healthLocal.Code, healthLocal.Body.String())
	}

	regAlpha := doReq(prodHandler, http.MethodPost, "https://launchpad.rahardjo.dev/api/register",
		`{"username":"alpha","password":"strongpassword1"}`, nil, map[string]string{"Origin": "https://launchpad.rahardjo.dev"})
	alphaData := decodeMap(t, regAlpha, http.StatusCreated)
	alphaKey, _ := alphaData["apiKey"].(string)
	if !strings.HasPrefix(alphaKey, "sk-rlp-") {
		t.Fatalf("expected sk-rlp- API key, got %q", alphaKey)
	}

	cookies := regAlpha.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("expected session cookie")
	}
	if cookies[0].Name != "__Host-lp_session" || !cookies[0].Secure || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteLaxMode {
		t.Fatalf("unexpected HTTPS cookie flags: %+v", cookies[0])
	}

	// Wrong password fails; right password succeeds.
	badLogin := doReq(prodHandler, http.MethodPost, "https://launchpad.rahardjo.dev/api/login",
		`{"username":"alpha","password":"wrongpassword"}`, nil, nil)
	decodeMap(t, badLogin, http.StatusUnauthorized)

	okLogin := doReq(prodHandler, http.MethodPost, "https://launchpad.rahardjo.dev/api/login",
		`{"username":"alpha","password":"strongpassword1"}`, nil, nil)
	decodeMap(t, okLogin, http.StatusOK)
	alphaCookies := okLogin.Result().Cookies()

	// Register second tenant beta.
	regBeta := doReq(prodHandler, http.MethodPost, "https://launchpad.rahardjo.dev/api/register",
		`{"username":"beta","password":"strongpassword2"}`, nil, nil)
	decodeMap(t, regBeta, http.StatusCreated)
	betaCookies := regBeta.Result().Cookies()

	// Alpha tops up 100 credits and deploys a pod.
	topup := decodeMap(t, doReq(prodHandler, http.MethodPost, "https://launchpad.rahardjo.dev/api/topups",
		`{"amount":100}`, alphaCookies, nil), http.StatusCreated)
	orderID := topup["orderId"].(string)

	// Beta cannot confirm Alpha's top-up order.
	decodeMap(t, doReq(prodHandler, http.MethodPost, "https://launchpad.rahardjo.dev/api/sandbox/confirm",
		fmt.Sprintf(`{"orderId":%q}`, orderID), betaCookies, nil), http.StatusNotFound)

	decodeMap(t, doReq(prodHandler, http.MethodPost, "https://launchpad.rahardjo.dev/api/sandbox/confirm",
		fmt.Sprintf(`{"orderId":%q}`, orderID), alphaCookies, nil), http.StatusOK)

	depRes := decodeMap(t, doReq(prodHandler, http.MethodPost, "https://launchpad.rahardjo.dev/api/projects",
		`{"name":"alpha-pod","template":"heartbeat-worker"}`, alphaCookies, nil), http.StatusCreated)
	podID := depRes["deployment"].(map[string]any)["id"].(string)

	// Tenant isolation: Beta cannot inspect, read logs, or stop Alpha's pod.
	decodeMap(t, doReq(prodHandler, http.MethodGet, "https://launchpad.rahardjo.dev/api/projects/"+podID, "", betaCookies, nil), http.StatusNotFound)
	decodeMap(t, doReq(prodHandler, http.MethodGet, "https://launchpad.rahardjo.dev/api/projects/"+podID+"/logs", "", betaCookies, nil), http.StatusNotFound)
	decodeMap(t, doReq(prodHandler, http.MethodPost, "https://launchpad.rahardjo.dev/api/projects/"+podID+"/stop", `{}`, betaCookies, nil), http.StatusNotFound)

	// Alpha logs out -> dashboard becomes unauthorized.
	decodeMap(t, doReq(prodHandler, http.MethodPost, "https://launchpad.rahardjo.dev/api/logout", `{}`, alphaCookies, nil), http.StatusOK)
	decodeMap(t, doReq(prodHandler, http.MethodGet, "https://launchpad.rahardjo.dev/api/dashboard", "", alphaCookies, nil), http.StatusUnauthorized)
}

func TestWebhookSignatureAnd16ParallelIdempotency(t *testing.T) {
	st, cfg, h, _ := setupTestEnv(t, nil)

	reg := doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/register", `{"username":"payuser","password":"strongpassword1"}`, nil, nil)
	regData := decodeMap(t, reg, http.StatusCreated)
	userID := regData["user"].(map[string]any)["id"].(string)
	cookies := reg.Result().Cookies()

	topup := decodeMap(t, doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/topups", `{"amount":100}`, cookies, nil), http.StatusCreated)
	orderID := topup["orderId"].(string)

	now := time.Now()
	ts := strconv.FormatInt(now.Unix(), 10)
	whBody := fmt.Sprintf(`{"event_id":"evt-parallel-1","order_id":%q,"provider_tx_id":"tx-1","amount":100,"status":"completed"}`, orderID)

	// Tampered signature -> 401.
	decodeMap(t, doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/webhooks/sandbox", whBody, nil, map[string]string{
		"X-Launchpad-Timestamp": ts,
		"X-Launchpad-Signature": "v1=deadbeef",
	}), http.StatusUnauthorized)

	// Stale timestamp -> 401.
	oldTS := strconv.FormatInt(now.Add(-10*time.Minute).Unix(), 10)
	decodeMap(t, doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/webhooks/sandbox", whBody, nil, map[string]string{
		"X-Launchpad-Timestamp": oldTS,
		"X-Launchpad-Signature": payment.SignLocalHMAC(cfg.WebhookSecret, oldTS, []byte(whBody)),
	}), http.StatusUnauthorized)

	// Fire 16 concurrent signed webhooks with the exact same event_id & order_id.
	validSig := payment.SignLocalHMAC(cfg.WebhookSecret, ts, []byte(whBody))
	var wg sync.WaitGroup
	results := make(chan *httptest.ResponseRecorder, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/webhooks/sandbox", whBody, nil, map[string]string{
				"X-Launchpad-Timestamp": ts,
				"X-Launchpad-Signature": validSig,
			})
		}()
	}
	wg.Wait()
	close(results)

	appliedCount := 0
	for rec := range results {
		res := decodeMap(t, rec, http.StatusOK)
		if res["applied"] == true {
			appliedCount++
		}
	}
	if appliedCount != 1 {
		t.Fatalf("expected exactly 1 applied across 16 parallel webhooks, got %d", appliedCount)
	}

	// Test SumoPod Svix signature endpoint (/api/webhooks/sumopod).
	orderID2 := "ORD-SVIX-2"
	if _, err := st.CreatePayment(context.Background(), store.Payment{
		ID: "pay_svix_2", UserID: userID, Provider: "sumopod", OrderID: orderID2, Amount: 50, Status: "pending",
	}); err != nil {
		t.Fatalf("seed sumopod payment: %v", err)
	}
	svixBody := fmt.Sprintf(`{"event":"payment.completed","data":{"order_id":%q,"id":"sp_tx_2","amount":50}}`, orderID2)
	svixID := "msg_svix_001"
	svixSig, err := payment.SignSvixSignature(cfg.SumoPodPayWebhookSecret, svixID, ts, []byte(svixBody))
	if err != nil {
		t.Fatalf("sign svix: %v", err)
	}

	// Bad Svix signature rejected.
	decodeMap(t, doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/webhooks/sumopod", svixBody, nil, map[string]string{
		"svix-id":        svixID,
		"svix-timestamp": ts,
		"svix-signature": "v1,wrongsig==",
	}), http.StatusUnauthorized)

	// Valid Svix webhook applies once, replay is a no-op.
	firstSvix := decodeMap(t, doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/webhooks/sumopod", svixBody, nil, map[string]string{
		"svix-id":        svixID,
		"svix-timestamp": ts,
		"svix-signature": svixSig,
	}), http.StatusOK)
	if firstSvix["applied"] != true {
		t.Fatalf("expected first Svix webhook applied=true, got %v", firstSvix)
	}
	replaySvix := decodeMap(t, doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/webhooks/sumopod", svixBody, nil, map[string]string{
		"svix-id":        svixID,
		"svix-timestamp": ts,
		"svix-signature": svixSig,
	}), http.StatusOK)
	if replaySvix["applied"] != false {
		t.Fatalf("expected replay Svix webhook applied=false, got %v", replaySvix)
	}

	u, err := st.GetUserByID(context.Background(), userID)
	if err != nil {
		t.Fatalf("get user: %v", err)
	}
	sum, err := st.SumLedger(context.Background(), userID)
	if err != nil {
		t.Fatalf("sum ledger: %v", err)
	}
	if u.Balance != 150 || sum != 150 {
		t.Fatalf("expected balance=150 and ledgerSum=150, got balance=%d sum=%d", u.Balance, sum)
	}
}

type fullCostMockUpstream struct{}

func (fullCostMockUpstream) Name() string { return "full-cost-mock" }
func (fullCostMockUpstream) ChatCompletion(_ context.Context, req ai.ChatRequest) (ai.ChatResponse, error) {
	return ai.ChatResponse{
		ID:      "chatcmpl-full",
		Object:  "chat.completion",
		Created: 123,
		Model:   req.Model,
		Choices: []ai.ChatChoice{{Index: 0, Message: ai.ChatMessage{Role: "assistant", Content: "full cost reply"}, FinishReason: "stop"}},
		Usage:   ai.UsageInfo{PromptTokens: 500, CompletionTokens: 600, TotalTokens: 1100},
	}, nil
}

func TestAIGateway50ParallelOverspendProtection(t *testing.T) {
	st, _, h, _ := setupTestEnv(t, fullCostMockUpstream{})

	reg := doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/register", `{"username":"aiuser","password":"strongpassword1"}`, nil, nil)
	regData := decodeMap(t, reg, http.StatusCreated)
	userID := regData["user"].(map[string]any)["id"].(string)
	apiKey := regData["apiKey"].(string)
	cookies := reg.Result().Cookies()

	// Top up exactly 80 credits -> covers exactly 10 requests at 8 credits each.
	topup := decodeMap(t, doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/topups", `{"amount":80}`, cookies, nil), http.StatusCreated)
	decodeMap(t, doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/sandbox/confirm",
		fmt.Sprintf(`{"orderId":%q}`, topup["orderId"].(string)), cookies, nil), http.StatusOK)

	const totalRequests = 50
	var wg sync.WaitGroup
	codes := make(chan int, totalRequests)
	reqBody := `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"concurrency check"}]}`

	for i := 0; i < totalRequests; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := doReq(h, http.MethodPost, "http://127.0.0.1:8080/v1/chat/completions", reqBody, nil, map[string]string{
				"Authorization": "Bearer " + apiKey,
			})
			codes <- rec.Code
		}()
	}
	wg.Wait()
	close(codes)

	okCount := 0
	rejectedCount := 0
	for code := range codes {
		switch code {
		case http.StatusOK:
			okCount++
		case http.StatusPaymentRequired, http.StatusConflict:
			rejectedCount++
		default:
			t.Fatalf("unexpected HTTP status during concurrent AI burst: %d", code)
		}
	}

	if okCount != 10 || rejectedCount != 40 {
		t.Fatalf("expected 10 HTTP 200 and 40 HTTP 402/409, got ok=%d rejected=%d", okCount, rejectedCount)
	}

	u, err := st.GetUserByID(context.Background(), userID)
	if err != nil {
		t.Fatalf("get user: %v", err)
	}
	sum, err := st.SumLedger(context.Background(), userID)
	if err != nil {
		t.Fatalf("sum ledger: %v", err)
	}
	if u.Balance != 0 || sum != 0 {
		t.Fatalf("expected zero balance and zero net ledger sum after full spend, got balance=%d sum=%d", u.Balance, sum)
	}
}

type failingUpstream struct{}

func (failingUpstream) Name() string { return "failing-mock" }
func (failingUpstream) ChatCompletion(context.Context, ai.ChatRequest) (ai.ChatResponse, error) {
	return ai.ChatResponse{}, errors.New("upstream 500 internal error")
}

func TestAIUpstreamFailureAutoRefund(t *testing.T) {
	st, _, h, _ := setupTestEnv(t, failingUpstream{})

	reg := doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/register", `{"username":"erruser","password":"strongpassword1"}`, nil, nil)
	regData := decodeMap(t, reg, http.StatusCreated)
	userID := regData["user"].(map[string]any)["id"].(string)
	apiKey := regData["apiKey"].(string)
	cookies := reg.Result().Cookies()

	topup := decodeMap(t, doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/topups", `{"amount":100}`, cookies, nil), http.StatusCreated)
	decodeMap(t, doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/sandbox/confirm",
		fmt.Sprintf(`{"orderId":%q}`, topup["orderId"].(string)), cookies, nil), http.StatusOK)

	res := decodeMap(t, doReq(h, http.MethodPost, "http://127.0.0.1:8080/v1/chat/completions",
		`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hello"}]}`, nil, map[string]string{
			"Authorization": "Bearer " + apiKey,
		}), http.StatusBadGateway)
	if res["balance"] != float64(100) {
		t.Fatalf("expected balance refunded to 100, got %v", res["balance"])
	}

	u, err := st.GetUserByID(context.Background(), userID)
	if err != nil {
		t.Fatalf("get user: %v", err)
	}
	sum, err := st.SumLedger(context.Background(), userID)
	if err != nil {
		t.Fatalf("sum ledger: %v", err)
	}
	if u.Balance != 100 || sum != 100 {
		t.Fatalf("expected balance=100 and sum=100, got %d / %d", u.Balance, sum)
	}

	entries, err := st.ListLedger(context.Background(), userID, 10)
	if err != nil {
		t.Fatalf("list ledger: %v", err)
	}
	var sawReserve, sawRefund bool
	for _, e := range entries {
		if e.Kind == "ai_reserve" && e.Delta == -8 {
			sawReserve = true
		}
		if e.Kind == "ai_refund" && e.Delta == 8 {
			sawRefund = true
		}
	}
	if !sawReserve || !sawRefund {
		t.Fatalf("expected both ai_reserve(-8) and ai_refund(+8) in ledger, got %+v", entries)
	}
}

func TestPersistenceAcrossServerRestart(t *testing.T) {
	_, cfg, h1, pool := setupTestEnv(t, nil)

	reg := doReq(h1, http.MethodPost, "http://127.0.0.1:8080/api/register", `{"username":"persist","password":"strongpassword1"}`, nil, nil)
	regData := decodeMap(t, reg, http.StatusCreated)
	apiKey := regData["apiKey"].(string)
	cookies := reg.Result().Cookies()

	topup := decodeMap(t, doReq(h1, http.MethodPost, "http://127.0.0.1:8080/api/topups", `{"amount":100}`, cookies, nil), http.StatusCreated)
	decodeMap(t, doReq(h1, http.MethodPost, "http://127.0.0.1:8080/api/sandbox/confirm",
		fmt.Sprintf(`{"orderId":%q}`, topup["orderId"].(string)), cookies, nil), http.StatusOK)

	decodeMap(t, doReq(h1, http.MethodPost, "http://127.0.0.1:8080/api/projects",
		`{"name":"pod-persist","template":"sleep-sandbox"}`, cookies, nil), http.StatusCreated)
	aiRec := doReq(h1, http.MethodPost, "http://127.0.0.1:8080/v1/chat/completions",
		`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"persist check"}]}`, nil, map[string]string{
			"Authorization": "Bearer " + apiKey,
		})
	decodeMap(t, aiRec, http.StatusOK)
	aiCharged, err := strconv.ParseInt(aiRec.Header().Get("X-Launchpad-Credits-Charged"), 10, 64)
	if err != nil || aiCharged <= 0 {
		t.Fatalf("expected positive X-Launchpad-Credits-Charged header, got %q (err=%v)", aiRec.Header().Get("X-Launchpad-Credits-Charged"), err)
	}

	// Simulate full process restart: brand-new Store & Server instances against same Postgres.
	st2 := store.New(pool)
	if err := st2.Migrate(context.Background()); err != nil {
		t.Fatalf("re-migrate on restart: %v", err)
	}
	h2 := server.New(cfg, st2, runner.NewSimulated(), &ai.MockUpstream{}).Handler()

	login := doReq(h2, http.MethodPost, "http://127.0.0.1:8080/api/login", `{"username":"persist","password":"strongpassword1"}`, nil, nil)
	decodeMap(t, login, http.StatusOK)
	cookies2 := login.Result().Cookies()

	dash := decodeMap(t, doReq(h2, http.MethodGet, "http://127.0.0.1:8080/api/dashboard", "", cookies2, nil), http.StatusOK)
	bal := int64(dash["user"].(map[string]any)["balance"].(float64))
	wantBal := int64(100 - 10 - aiCharged)
	if bal != wantBal {
		t.Fatalf("expected persisted balance %d (100 - 10 - %d), got %d", wantBal, aiCharged, bal)
	}
	wantLedgerRows := 3
	if aiCharged < 8 {
		wantLedgerRows = 4
	}
	if len(dash["ledger"].([]any)) != wantLedgerRows {
		t.Fatalf("expected %d persisted ledger entries, got %d", wantLedgerRows, len(dash["ledger"].([]any)))
	}
	if len(dash["deployments"].([]any)) != 1 {
		t.Fatalf("expected 1 persisted deployment, got %d", len(dash["deployments"].([]any)))
	}
}

func TestRateLimiterEnforced(t *testing.T) {
	_, _, h, _ := setupTestEnv(t, nil, func(c *config.Config) {
		c.DisableRateLimit = false
	})

	for i := 0; i < 20; i++ {
		rec := doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/login", `{"username":"nobody","password":"badpassword"}`, nil, nil)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: want 401, got %d", i+1, rec.Code)
		}
	}
	limited := doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/login", `{"username":"nobody","password":"badpassword"}`, nil, nil)
	if limited.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 after exceeding auth rate limit, got %d", limited.Code)
	}
}

func TestStrictCSPAndEmbeddedAssets(t *testing.T) {
	_, _, h, _ := setupTestEnv(t, nil)

	indexRec := doReq(h, http.MethodGet, "http://127.0.0.1:8080/", "", nil, nil)
	if indexRec.Code != http.StatusOK {
		t.Fatalf("GET / want 200, got %d", indexRec.Code)
	}
	csp := indexRec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "script-src 'self'") || !strings.Contains(csp, "style-src 'self'") || strings.Contains(csp, "unsafe-inline") {
		t.Fatalf("unexpected strict CSP header: %q", csp)
	}
	html := indexRec.Body.String()
	if strings.Contains(html, "style=\"") || strings.Contains(html, "<style>") {
		t.Fatalf("index.html must not contain inline styles under strict CSP")
	}

	cssRec := doReq(h, http.MethodGet, "http://127.0.0.1:8080/assets/styles.css", "", nil, nil)
	if cssRec.Code != http.StatusOK || !strings.Contains(cssRec.Header().Get("Content-Type"), "text/css") {
		t.Fatalf("GET /assets/styles.css failed: code=%d ct=%q", cssRec.Code, cssRec.Header().Get("Content-Type"))
	}
	jsRec := doReq(h, http.MethodGet, "http://127.0.0.1:8080/assets/app.js", "", nil, nil)
	if jsRec.Code != http.StatusOK || !strings.Contains(jsRec.Header().Get("Content-Type"), "javascript") {
		t.Fatalf("GET /assets/app.js failed: code=%d ct=%q", jsRec.Code, jsRec.Header().Get("Content-Type"))
	}
}

func TestRootStylesAllowMobilePullToRefresh(t *testing.T) {
	_, _, h, _ := setupTestEnv(t, nil)

	cssRec := doReq(h, http.MethodGet, "http://127.0.0.1:8080/assets/styles.css", "", nil, nil)
	if cssRec.Code != http.StatusOK {
		t.Fatalf("GET /assets/styles.css want 200, got %d", cssRec.Code)
	}
	css := cssRec.Body.String()

	extractRuleBlock := func(selector string) string {
		t.Helper()
		idx := strings.Index(css, selector)
		if idx < 0 {
			t.Fatalf("selector %q not found in styles.css", selector)
		}
		rest := css[idx:]
		end := strings.Index(rest, "}")
		if end < 0 {
			t.Fatalf("closing brace not found for selector %q", selector)
		}
		return strings.ToLower(strings.Join(strings.Fields(rest[:end+1]), " "))
	}

	rootBlock := extractRuleBlock("html, body {")
	for _, forbidden := range []string{
		"overscroll-behavior: none",
		"overscroll-behavior: contain",
		"overscroll-behavior-y: none",
		"overscroll-behavior-y: contain",
	} {
		if strings.Contains(rootBlock, forbidden) {
			t.Fatalf("root rule %q must allow pull-to-refresh, found %q", rootBlock, forbidden)
		}
	}

	modalBodyBlock := extractRuleBlock(".modal-body {")
	if !strings.Contains(modalBodyBlock, "overscroll-behavior: contain") {
		t.Fatalf(".modal-body rule must contain scroll chaining (%q)", modalBodyBlock)
	}

	for _, page := range []string{"/", "/privacy", "/terms"} {
		rec := doReq(h, http.MethodGet, "http://127.0.0.1:8080"+page, "", nil, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s want 200, got %d", page, rec.Code)
		}
		if !strings.Contains(rec.Body.String(), "/assets/styles.css?v=3") {
			t.Fatalf("GET %s must reference cache-busted /assets/styles.css?v=3", page)
		}
	}
}

func TestGeminiHydrogenAliasReasoningAndSimRefund(t *testing.T) {
	var seenBodies []map[string]any
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode upstream req: %v", err)
		}
		seenBodies = append(seenBodies, body)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":    "chatcmpl-gem-1",
			"model": body["model"],
			"choices": []map[string]any{
				{"index": 0, "message": map[string]any{"role": "assistant", "content": "Hydrogen reply"}, "finish_reason": "stop"},
			},
			"usage": map[string]any{"prompt_tokens": 5, "completion_tokens": 3, "total_tokens": 8},
		})
	}))
	defer upstreamSrv.Close()

	liveUp := &ai.OpenAIUpstream{
		BaseURL:                upstreamSrv.URL,
		APIKey:                 "test-google-key",
		DefaultReasoningEffort: "low",
	}
	gemStore, _, h, _ := setupTestEnv(t, liveUp, func(c *config.Config) {
		c.AIUpstreamURL = "https://generativelanguage.googleapis.com/v1beta/openai"
		c.AIUpstreamKey = "test-google-key"
		c.AIUpstreamModel = "gemini-4-hydrogen"
		c.SumoPodPayWebhookSecret = "whtok_testtoken123"
	})

	reg := doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/register", `{"username":"gemuser","password":"strongpassword1"}`, nil, nil)
	regData := decodeMap(t, reg, http.StatusCreated)
	apiKey := regData["apiKey"].(string)
	cookies := reg.Result().Cookies()

	// Seed a SumoPod order & settle via whtok_ webhook token.
	orderID := "ORD-GEM-WHTOK-1"
	if _, err := gemStore.CreatePayment(context.Background(), store.Payment{
		ID: "pay_gem_1", UserID: regData["user"].(map[string]any)["id"].(string), Provider: "sumopod", OrderID: orderID, Amount: 100, Status: "pending",
	}); err != nil {
		t.Fatalf("seed sumopod payment: %v", err)
	}
	whBody := fmt.Sprintf(`{"event":"payment.completed","payment_id":"pay_whtok_1","order_id":%q,"amount":100}`, orderID)
	decodeMap(t, doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/webhooks/sumopod", whBody, nil, map[string]string{
		"X-Webhook-Token": "wrong",
	}), http.StatusUnauthorized)
	decodeMap(t, doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/webhooks/sumopod", whBody, nil, map[string]string{
		"X-Webhook-Token": "whtok_testtoken123",
	}), http.StatusOK)

	// Dashboard config exposes real model and reasoning effort.
	dash := decodeMap(t, doReq(h, http.MethodGet, "http://127.0.0.1:8080/api/dashboard", "", cookies, nil), http.StatusOK)
	cfgMap := dash["config"].(map[string]any)
	if cfgMap["aiModel"] != "gemini-4-hydrogen" || cfgMap["aiReasoningEffort"] != "low" {
		t.Fatalf("unexpected dashboard AI config: %v", cfgMap)
	}

	// Alias "gpt-4o-mini" maps to gemini-4-hydrogen and defaults reasoning_effort to "low".
	r1 := doReq(h, http.MethodPost, "http://127.0.0.1:8080/v1/chat/completions",
		`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"ping"}]}`, nil, map[string]string{
			"Authorization": "Bearer " + apiKey,
		})
	decodeMap(t, r1, http.StatusOK)
	if r1.Header().Get("X-Launchpad-Credits-Reserved") != "8" ||
		r1.Header().Get("X-Launchpad-Credits-Charged") != "2" ||
		r1.Header().Get("X-Launchpad-Credits-Refunded") != "6" ||
		r1.Header().Get("X-Launchpad-Upstream-Model") != "gemini-4-hydrogen" {
		t.Fatalf("unexpected token billing headers: %v", r1.Header())
	}

	// reasoning_effort outside the allowlist is rejected before reserving credits.
	decodeMap(t, doReq(h, http.MethodPost, "http://127.0.0.1:8080/v1/chat/completions",
		`{"model":"gemini-4-hydrogen","reasoning_effort":"xhigh","messages":[{"role":"user","content":"ping2"}]}`, nil, map[string]string{
			"Authorization": "Bearer " + apiKey,
		}), http.StatusBadRequest)

	// Explicit allowlisted reasoning_effort "high" is preserved.
	decodeMap(t, doReq(h, http.MethodPost, "http://127.0.0.1:8080/v1/chat/completions",
		`{"model":"gemini-4-hydrogen","reasoning_effort":"high","messages":[{"role":"user","content":"ping2"}]}`, nil, map[string]string{
			"Authorization": "Bearer " + apiKey,
		}), http.StatusOK)

	if len(seenBodies) != 2 {
		t.Fatalf("expected 2 upstream requests, got %d", len(seenBodies))
	}
	if seenBodies[0]["model"] != "gemini-4-hydrogen" || seenBodies[0]["reasoning_effort"] != "low" {
		t.Fatalf("unexpected req 0 forwarded payload: %v", seenBodies[0])
	}
	if seenBodies[1]["reasoning_effort"] != "high" {
		t.Fatalf("expected explicit reasoning_effort preserved, got %v", seenBodies[1])
	}

	// Simulated playground error triggers real refund WITHOUT calling live upstream.
	beforeSim := len(seenBodies)
	decodeMap(t, doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/ai",
		`{"prompt":"refund test","simulateError":true}`, cookies, nil), http.StatusBadGateway)
	if len(seenBodies) != beforeSim {
		t.Fatalf("expected simulateError not to call live upstream")
	}
	dashAfter := decodeMap(t, doReq(h, http.MethodGet, "http://127.0.0.1:8080/api/dashboard", "", cookies, nil), http.StatusOK)
	if int64(dashAfter["user"].(map[string]any)["balance"].(float64)) != 96 {
		t.Fatalf("expected balance 96 (100 - 2*2, sim refunded), got %v", dashAfter["user"].(map[string]any)["balance"])
	}

	// T2 Security Guard: sandbox simulator must reject non-sandbox ("sumopod") orders with 403.
	st, _, hSumo, _ := setupTestEnv(t, nil, func(c *config.Config) {
		c.SumoPodPayAPIKey = "sp_test_key"
		c.SumoPodPayWebhookSecret = "whtok_test"
	})
	regSumo := decodeMap(t, doReq(hSumo, http.MethodPost, "http://127.0.0.1:8080/api/register", `{"username":"sumouser","password":"strongpassword1"}`, nil, nil), http.StatusCreated)
	sumoUserID := regSumo["user"].(map[string]any)["id"].(string)
	if _, err := st.CreatePayment(context.Background(), store.Payment{
		ID:       "pay_sumo_test",
		UserID:   sumoUserID,
		Provider: "sumopod",
		OrderID:  "ORD-SUMO-GUARD-1",
		Amount:   10000,
		Status:   "pending",
	}); err != nil {
		t.Fatalf("seed sumopod payment: %v", err)
	}
	cookiesSumo := doReq(hSumo, http.MethodPost, "http://127.0.0.1:8080/api/login", `{"username":"sumouser","password":"strongpassword1"}`, nil, nil).Result().Cookies()
	decodeMap(t, doReq(hSumo, http.MethodPost, "http://127.0.0.1:8080/api/sandbox/confirm",
		`{"orderId":"ORD-SUMO-GUARD-1"}`, cookiesSumo, nil), http.StatusForbidden)
}

func TestAIDynamicTokenSettlementAndIdempotentStoreGuards(t *testing.T) {
	st, _, h, _ := setupTestEnv(t, nil)

	reg := doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/register", `{"username":"dynuser","password":"strongpassword1"}`, nil, nil)
	regData := decodeMap(t, reg, http.StatusCreated)
	userID := regData["user"].(map[string]any)["id"].(string)
	apiKey := regData["apiKey"].(string)
	cookies := reg.Result().Cookies()

	topup := decodeMap(t, doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/topups", `{"amount":100}`, cookies, nil), http.StatusCreated)
	decodeMap(t, doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/sandbox/confirm",
		fmt.Sprintf(`{"orderId":%q}`, topup["orderId"].(string)), cookies, nil), http.StatusOK)

	rec := doReq(h, http.MethodPost, "http://127.0.0.1:8080/v1/chat/completions",
		`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"short prompt"}]}`, nil, map[string]string{
			"Authorization": "Bearer " + apiKey,
		})
	decodeMap(t, rec, http.StatusOK)
	if rec.Header().Get("X-Launchpad-Credits-Reserved") != "8" ||
		rec.Header().Get("X-Launchpad-Credits-Charged") != "1" ||
		rec.Header().Get("X-Launchpad-Credits-Refunded") != "7" ||
		rec.Header().Get("X-Launchpad-Balance") != "99" {
		t.Fatalf("unexpected dynamic settlement headers: %v", rec.Header())
	}

	u, _ := st.GetUserByID(context.Background(), userID)
	sum, _ := st.SumLedger(context.Background(), userID)
	if u.Balance != 99 || sum != 99 {
		t.Fatalf("expected balance=99 and ledgerSum=99, got %d / %d", u.Balance, sum)
	}

	entries, _ := st.ListLedger(context.Background(), userID, 10)
	var sawSettleRefund bool
	for _, e := range entries {
		if e.Kind == "ai_settle_refund" && e.Delta == 7 {
			sawSettleRefund = true
		}
	}
	if !sawSettleRefund {
		t.Fatalf("expected ai_settle_refund (+7) in ledger, got %+v", entries)
	}

	// Verify Store SettleAIUsage / RefundAIUsage are idempotent if called twice on same usage row.
	bal1, err := st.ReserveAIUsage(context.Background(), "aiu_idem_1", "ldg_res_1", userID, "", "gpt-4o-mini", "mock-local", 8)
	if err != nil || bal1 != 91 {
		t.Fatalf("reserve failed: bal=%d err=%v", bal1, err)
	}
	sBal1, _ := st.SettleAIUsage(context.Background(), "aiu_idem_1", "ldg_s1", userID, "", 8, 2, 10, 10)
	sBal2, _ := st.SettleAIUsage(context.Background(), "aiu_idem_1", "ldg_s2", userID, "", 8, 2, 10, 10)
	rBal, _ := st.RefundAIUsage(context.Background(), "aiu_idem_1", "ldg_r1", userID, "", 8, "dup")
	if sBal1 != 97 || sBal2 != 97 || rBal != 97 {
		t.Fatalf("idempotent settle/refund violated balance: s1=%d s2=%d r=%d", sBal1, sBal2, rBal)
	}
}

func TestThemeAssetServedWithStrictCSP(t *testing.T) {
	_, _, h, _ := setupTestEnv(t, nil)

	rec := doReq(h, http.MethodGet, "http://127.0.0.1:8080/assets/theme.js", "", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for /assets/theme.js, got %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/javascript") {
		t.Fatalf("unexpected content type for theme.js: %q", ct)
	}
	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "script-src 'self'") || strings.Contains(csp, "unsafe-inline") {
		t.Fatalf("expected strict CSP without unsafe-inline, got %q", csp)
	}
	if !strings.Contains(rec.Body.String(), "startViewTransition") {
		t.Fatalf("expected View Transition logic inside theme.js asset")
	}
}

func TestQRAssetServedWithStrictCSP(t *testing.T) {
	_, _, h, _ := setupTestEnv(t, nil)

	rec := doReq(h, http.MethodGet, "http://127.0.0.1:8080/assets/qr.js", "", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for /assets/qr.js, got %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/javascript") {
		t.Fatalf("unexpected content type for qr.js: %q", ct)
	}
	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "script-src 'self'") || strings.Contains(csp, "unsafe-inline") {
		t.Fatalf("expected strict CSP without unsafe-inline, got %q", csp)
	}
	if !strings.Contains(rec.Body.String(), "LaunchpadQR") {
		t.Fatalf("expected LaunchpadQR inside qr.js asset")
	}
}

func TestSCSSessionRotationAndLogout(t *testing.T) {
	_, _, h, _ := setupTestEnv(t, nil)

	reg := doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/register", `{"username":"scsuser","password":"strongpassword1"}`, nil, nil)
	decodeMap(t, reg, http.StatusCreated)
	oldCookies := reg.Result().Cookies()
	if len(oldCookies) == 0 {
		t.Fatalf("expected scs session cookie after register")
	}

	login := doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/login", `{"username":"scsuser","password":"strongpassword1"}`, oldCookies, nil)
	decodeMap(t, login, http.StatusOK)
	newCookies := login.Result().Cookies()
	if len(newCookies) == 0 || newCookies[0].Value == oldCookies[0].Value {
		t.Fatalf("expected SCS session token rotation on login: old=%v new=%v", oldCookies, newCookies)
	}

	// Old session token must be invalidated by RenewToken.
	staleDash := doReq(h, http.MethodGet, "http://127.0.0.1:8080/api/dashboard", "", oldCookies, nil)
	if staleDash.Code != http.StatusUnauthorized {
		t.Fatalf("expected old session token to return 401 after rotation, got %d", staleDash.Code)
	}

	// New token accesses dashboard, then logout destroys it.
	decodeMap(t, doReq(h, http.MethodGet, "http://127.0.0.1:8080/api/dashboard", "", newCookies, nil), http.StatusOK)
	decodeMap(t, doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/logout", `{}`, newCookies, nil), http.StatusOK)

	afterLogout := doReq(h, http.MethodGet, "http://127.0.0.1:8080/api/dashboard", "", newCookies, nil)
	if afterLogout.Code != http.StatusUnauthorized {
		t.Fatalf("expected destroyed session to return 401 after logout, got %d", afterLogout.Code)
	}
}

func TestSumoPodWebhookEventTypesCaseInsensitiveAndTestIgnored(t *testing.T) {
	st, cfg, h, _ := setupTestEnv(t, nil)

	reg := doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/register", `{"username":"spwhuser","password":"strongpassword1"}`, nil, nil)
	userID := decodeMap(t, reg, http.StatusCreated)["user"].(map[string]any)["id"].(string)

	_, err := st.CreatePayment(context.Background(), store.Payment{
		ID:       "pay_sp_1",
		UserID:   userID,
		Provider: "sumopod",
		OrderID:  "ORD-SPWH-1",
		Amount:   10000,
		Status:   "pending",
	})
	if err != nil {
		t.Fatalf("create payment: %v", err)
	}

	signSvix := func(id string, body string) map[string]string {
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		sig, err := payment.SignSvixSignature(cfg.SumoPodPayWebhookSecret, id, ts, []byte(body))
		if err != nil {
			t.Fatalf("sign svix: %v", err)
		}
		return map[string]string{
			"svix-id":        id,
			"svix-timestamp": ts,
			"svix-signature": sig,
		}
	}

	// SumoPod Settings "Save & Test" sends payment.test without order_id -> must return 200 ignored.
	testPayload := `{"event_type":"payment.test","data":{"message":"ok"}}`
	recTest := doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/webhooks/sumopod", testPayload, nil, signSvix("msg_test_01", testPayload))
	mTest := decodeMap(t, recTest, http.StatusOK)
	if mTest["ignored"] != true || mTest["event"] != "payment.test" {
		t.Fatalf("expected payment.test to be ignored cleanly, got %+v", mTest)
	}

	// Case-insensitive event_type settles once and deduplicates replay.
	compPayload := `{"event_type":"PAYMENT.COMPLETED","data":{"payment_id":"sp_tx_1","order_id":"ORD-SPWH-1","amount":10000,"status":"COMPLETED"}}`
	m1 := decodeMap(t, doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/webhooks/sumopod", compPayload, nil, signSvix("msg_comp_01", compPayload)), http.StatusOK)
	if m1["applied"] != true || int64(m1["balance"].(float64)) != 10000 {
		t.Fatalf("expected PAYMENT.COMPLETED to credit 10000 once, got %+v", m1)
	}
	m2 := decodeMap(t, doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/webhooks/sumopod", compPayload, nil, signSvix("msg_comp_01", compPayload)), http.StatusOK)
	if m2["applied"] != false || int64(m2["balance"].(float64)) != 10000 {
		t.Fatalf("expected duplicate Svix delivery to be ignored, got %+v", m2)
	}
}

func TestSupabaseGoogleOAuthPKCEFlow(t *testing.T) {
	st, cfg, h, pool := setupTestEnv(t, nil)
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate ECDSA key: %v", err)
	}
	const kid = "srv-oauth-kid"
	var sbURL string
	var googleEnabled atomic.Bool
	googleEnabled.Store(true)
	sb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth/v1/settings":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"external": map[string]any{"google": googleEnabled.Load()},
			})
		case "/auth/v1/.well-known/jwks.json":
			xBytes := priv.PublicKey.X.FillBytes(make([]byte, 32))
			yBytes := priv.PublicKey.Y.FillBytes(make([]byte, 32))
			_ = json.NewEncoder(w).Encode(map[string]any{
				"keys": []map[string]any{{
					"kty": "EC", "crv": "P-256", "alg": "ES256", "use": "sig", "kid": kid,
					"x": base64.RawURLEncoding.EncodeToString(xBytes),
					"y": base64.RawURLEncoding.EncodeToString(yBytes),
				}},
			})
		case "/auth/v1/token":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["auth_code"] != "google-code-ok" {
				http.Error(w, "invalid code", http.StatusBadRequest)
				return
			}
			now := time.Now()
			claims := jwt.MapClaims{
				"iss": sbURL + "/auth/v1",
				"aud": "authenticated",
				"app_metadata": map[string]any{
					"provider": "google",
				},
				"sub":   "google-sub-uuid-777",
				"email": "Iqbal.SumoPod@Example.com",
				"exp":   now.Add(5 * time.Minute).Unix(),
				"iat":   now.Unix(),
				"user_metadata": map[string]any{
					"full_name": "Iqbal SumoPod",
				},
			}
			tok := jwt.NewWithClaims(jwt.SigningMethodES256, claims)
			tok.Header["kid"] = kid
			signed, _ := tok.SignedString(priv)
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": signed})
		default:
			http.NotFound(w, r)
		}
	}))
	defer sb.Close()
	sbURL = sb.URL

	// Build a server wired with the test Supabase server.
	_ = h
	cfg.SupabaseURL = sb.URL
	cfg.SupabaseAnonKey = "sb_publishable_test"
	cfg.StarterCredits = 50
	oauthSrv := server.New(cfg, st, runner.NewSimulated(), &ai.MockUpstream{AllowSimulatedFailure: true})
	t.Cleanup(oauthSrv.Close)
	oauthSrv.SetSupabaseAuthClient(&auth.SupabaseClient{
		BaseURL: sb.URL,
		AnonKey: "sb_publishable_test",
		Client:  sb.Client(),
	})
	oh := oauthSrv.Handler()

	// /healthz exposes googleAuth: true
	health := decodeMap(t, doReq(oh, http.MethodGet, "http://127.0.0.1:8080/healthz", "", nil, nil), http.StatusOK)
	if health["googleAuth"] != true {
		t.Fatalf("expected googleAuth=true in /healthz, got %+v", health)
	}

	// Start PKCE flow
	startRec := doReq(oh, http.MethodGet, "http://127.0.0.1:8080/api/auth/google/start", "", nil, nil)
	if startRec.Code != http.StatusFound {
		t.Fatalf("expected 302 from /api/auth/google/start, got %d", startRec.Code)
	}
	loc, err := url.Parse(startRec.Header().Get("Location"))
	if err != nil || loc.Query().Get("provider") != "google" || loc.Query().Get("code_challenge_method") != "s256" {
		t.Fatalf("unexpected OAuth start redirect: %q", startRec.Header().Get("Location"))
	}
	var pkceCookie *http.Cookie
	for _, c := range startRec.Result().Cookies() {
		if c.Name == "lp_pkce" {
			pkceCookie = c
		}
	}
	if pkceCookie == nil || pkceCookie.Value == "" {
		t.Fatalf("expected lp_pkce verifier cookie on OAuth start")
	}
	sum := sha256.Sum256([]byte(pkceCookie.Value))
	if loc.Query().Get("code_challenge") != base64.RawURLEncoding.EncodeToString(sum[:]) {
		t.Fatalf("PKCE challenge in redirect URL does not match verifier cookie")
	}

	// Missing PKCE cookie fails closed with authError redirect
	badCB := doReq(oh, http.MethodGet, "http://127.0.0.1:8080/api/auth/google/callback?code=google-code-ok", "", nil, nil)
	if badCB.Code != http.StatusSeeOther || badCB.Header().Get("Location") != "/?authError=pkce_invalid" {
		t.Fatalf("expected failed callback redirect without PKCE cookie, got code=%d loc=%q", badCB.Code, badCB.Header().Get("Location"))
	}

	// Valid callback creates user, issues SCS session cookie, and redirects to /#/overview
	cb1 := doReq(oh, http.MethodGet, "http://127.0.0.1:8080/api/auth/google/callback?code=google-code-ok", "", []*http.Cookie{pkceCookie}, nil)
	if cb1.Code != http.StatusSeeOther || cb1.Header().Get("Location") != "/#/overview" {
		t.Fatalf("expected 303 to /#/overview, got %d loc=%q", cb1.Code, cb1.Header().Get("Location"))
	}
	var sessCookies []*http.Cookie
	for _, c := range cb1.Result().Cookies() {
		if c.Name == cfg.CookieName() && c.Value != "" {
			sessCookies = append(sessCookies, c)
		}
	}
	if len(sessCookies) == 0 {
		t.Fatalf("expected session cookie after Google callback")
	}
	dash1 := decodeMap(t, doReq(oh, http.MethodGet, "http://127.0.0.1:8080/api/dashboard", "", sessCookies, nil), http.StatusOK)
	u1 := dash1["user"].(map[string]any)
	firstUserID := u1["id"].(string)
	if u1["username"] != "iqbal-sumopod" || u1["authProvider"] != "supabase_google" {
		t.Fatalf("unexpected OAuth user: %+v", u1)
	}
	if u1["balance"] != float64(50) {
		t.Fatalf("expected OAuth signup starter credits 50, got %v", u1["balance"])
	}

	// OAuth-only accounts cannot log in with a password (no bcrypt hash) and always get 401.
	decodeMap(t, doReq(oh, http.MethodPost, "http://127.0.0.1:8080/api/login",
		`{"username":"iqbal-sumopod","password":"!oauth-only!"}`, nil, nil), http.StatusUnauthorized)

	// Provider error param maps to a fixed authError code.
	deniedCB := doReq(oh, http.MethodGet, "http://127.0.0.1:8080/api/auth/google/callback?error=access_denied", "", []*http.Cookie{pkceCookie}, nil)
	if deniedCB.Header().Get("Location") != "/?authError=google_denied" {
		t.Fatalf("expected google_denied authError, got %q", deniedCB.Header().Get("Location"))
	}

	// Second Google login with same subject reuses the same account without duplicating identities.
	start2 := doReq(oh, http.MethodGet, "http://127.0.0.1:8080/api/auth/google/start", "", nil, nil)
	var pkce2 []*http.Cookie
	for _, c := range start2.Result().Cookies() {
		if c.Name == "lp_pkce" {
			pkce2 = append(pkce2, c)
		}
	}
	cb2 := doReq(oh, http.MethodGet, "http://127.0.0.1:8080/api/auth/google/callback?code=google-code-ok", "", pkce2, nil)
	if cb2.Code != http.StatusSeeOther || cb2.Header().Get("Location") != "/#/overview" {
		t.Fatalf("expected second OAuth login to succeed, got %d loc=%q", cb2.Code, cb2.Header().Get("Location"))
	}
	var count int
	if err := pool.QueryRow(context.Background(), `SELECT COUNT(*) FROM user_identities WHERE provider_sub = 'google-sub-uuid-777'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("expected exactly 1 identity row for user, got count=%d err=%v", count, err)
	}
	var usersCount int
	if err := pool.QueryRow(context.Background(), `SELECT COUNT(*) FROM users WHERE id = $1`, firstUserID).Scan(&usersCount); err != nil || usersCount != 1 {
		t.Fatalf("expected existing user reuse, got count=%d err=%v", usersCount, err)
	}
	// Starter credits are granted exactly once across repeated Google logins.
	var grants int
	if err := pool.QueryRow(context.Background(), `SELECT COUNT(*) FROM ledger_entries WHERE user_id = $1 AND kind = 'starter_grant'`, firstUserID).Scan(&grants); err != nil || grants != 1 {
		t.Fatalf("expected exactly 1 starter_grant ledger row, got %d err=%v", grants, err)
	}
	if again, _ := st.GetUserByID(context.Background(), firstUserID); again.Balance != 50 {
		t.Fatalf("expected balance to stay 50 after second login, got %d", again.Balance)
	}

	// A pre-existing account without a starter_grant row (signed up before the feature)
	// must not receive a retroactive grant on its next Google login.
	if _, err := pool.Exec(context.Background(), `DELETE FROM ledger_entries WHERE user_id = $1 AND kind = 'starter_grant'`, firstUserID); err != nil {
		t.Fatalf("simulate legacy account ledger: %v", err)
	}
	if _, err := pool.Exec(context.Background(), `UPDATE users SET balance = balance - 50 WHERE id = $1`, firstUserID); err != nil {
		t.Fatalf("simulate legacy account balance: %v", err)
	}
	start3 := doReq(oh, http.MethodGet, "http://127.0.0.1:8080/api/auth/google/start", "", nil, nil)
	var pkce3 []*http.Cookie
	for _, c := range start3.Result().Cookies() {
		if c.Name == "lp_pkce" {
			pkce3 = append(pkce3, c)
		}
	}
	if cb3 := doReq(oh, http.MethodGet, "http://127.0.0.1:8080/api/auth/google/callback?code=google-code-ok", "", pkce3, nil); cb3.Code != http.StatusSeeOther || cb3.Header().Get("Location") != "/#/overview" {
		t.Fatalf("expected legacy-account OAuth login to succeed, got %d loc=%q", cb3.Code, cb3.Header().Get("Location"))
	}
	if legacy, _ := st.GetUserByID(context.Background(), firstUserID); legacy.Balance != 0 {
		t.Fatalf("expected no retroactive starter grant for an existing account, got balance %d", legacy.Balance)
	}

	// When Google provider is disabled in Supabase /auth/v1/settings (after cache expiry),
	// /healthz exposes googleAuth=false and /api/auth/google/start redirects cleanly to authError.
	past := time.Now().Add(65 * time.Second)
	oauthSrv.SetSupabaseAuthClient(&auth.SupabaseClient{
		BaseURL: sb.URL,
		AnonKey: "sb_publishable_test",
		Client:  sb.Client(),
		Now:     func() time.Time { return past },
	})
	googleEnabled.Store(false)
	healthOff := decodeMap(t, doReq(oh, http.MethodGet, "http://127.0.0.1:8080/healthz", "", nil, nil), http.StatusOK)
	if healthOff["googleAuth"] != false {
		t.Fatalf("expected googleAuth=false when provider disabled in Supabase, got %+v", healthOff)
	}
	startOff := doReq(oh, http.MethodGet, "http://127.0.0.1:8080/api/auth/google/start", "", nil, nil)
	if startOff.Code != http.StatusSeeOther || startOff.Header().Get("Location") != "/?authError=google_disabled" {
		t.Fatalf("expected 303 redirect with authError when Google disabled, got code=%d loc=%q", startOff.Code, startOff.Header().Get("Location"))
	}
}

func TestRemoteRunnerServerHolesH1ThroughH9(t *testing.T) {
	const rSecret = "remote-server-test-secret-0123456789abcdef"

	var (
		mu             sync.Mutex
		startMode      = "ok"
		stopMode       = "ok"
		inspectHang    = false
		stopCalls      []string
		logsCalls      int
		inspectBatches int
	)

	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		sm := startMode
		stm := stopMode
		hang := inspectHang
		mu.Unlock()

		switch r.URL.Path {
		case "/v1/pods":
			var in runner.StartPodReq
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			switch sm {
			case "530":
				w.WriteHeader(530)
				_, _ = w.Write([]byte("internal secret error leak"))
				return
			case "ok":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(runner.StartPodResp{
					ContainerName: "launchpad-" + in.DepID,
					Hardening: runner.HardeningReport{
						Mode:                  "remote-docker",
						ReadOnlyRootfs:        true,
						NonRootUser:           "65534:65534",
						CapDropAll:            true,
						NoNewPrivileges:       true,
						NetworkMode:           "none",
						MemoryLimit:           "32m",
						CPUQuota:              "0.10",
						PIDsLimit:             16,
						AllowlistTemplateOnly: true,
					},
				})
			}
		case "/v1/pods/inspect":
			mu.Lock()
			inspectBatches++
			mu.Unlock()
			if hang {
				select {
				case <-r.Context().Done():
					return
				case <-time.After(4 * time.Second):
					return
				}
			}
			var in runner.InspectPodsReq
			_ = json.NewDecoder(r.Body).Decode(&in)
			states := make(map[string]runner.InspectState, len(in.Names))
			for _, n := range in.Names {
				states[n] = runner.InspectRunning
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(runner.InspectPodsResp{States: states})
		case "/v1/pods/logs":
			mu.Lock()
			logsCalls++
			mu.Unlock()
			if stm == "530" {
				w.WriteHeader(530)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(runner.LogsPodResp{Logs: "remote live tick=1"})
		case "/v1/pods/stop":
			var in runner.StopPodReq
			_ = json.NewDecoder(r.Body).Decode(&in)
			mu.Lock()
			stopCalls = append(stopCalls, in.Name)
			mu.Unlock()
			switch stm {
			case "530":
				w.WriteHeader(530)
				return
			case "400":
				w.WriteHeader(http.StatusBadRequest)
				return
			default:
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(runner.StopPodResp{Stopped: true})
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer stub.Close()

	var now atomic.Int64
	now.Store(time.Unix(1796800000, 0).UnixNano())
	nowFn := func() time.Time { return time.Unix(0, now.Load()) }

	rr := runner.NewRemote(runner.RemoteConfig{
		BaseURL:    stub.URL,
		Secret:     rSecret,
		Now:        nowFn,
		HTTPClient: stub.Client(),
	})

	st, _, h, pool, srv := setupTestEnvWithRunner(t, nil, rr)

	reg := doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/register", `{"username":"remuser","password":"strongpassword1"}`, nil, nil)
	regData := decodeMap(t, reg, http.StatusCreated)
	userID := regData["user"].(map[string]any)["id"].(string)
	cookies := reg.Result().Cookies()

	topup := decodeMap(t, doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/topups", `{"amount":100}`, cookies, nil), http.StatusCreated)
	decodeMap(t, doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/sandbox/confirm", fmt.Sprintf(`{"orderId":%q}`, topup["orderId"]), cookies, nil), http.StatusOK)

	getStopCalls := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string{}, stopCalls...)
	}
	clearStopCalls := func() {
		mu.Lock()
		stopCalls = nil
		mu.Unlock()
	}

	// H3 + H4 + H6: Start fails with 530 -> best-effort Stop attempted, single masked pod_refund, breaker opened.
	mu.Lock()
	startMode = "530"
	stopMode = "400"
	mu.Unlock()
	decodeMap(t, doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/projects", `{"name":"fail-pod","template":"heartbeat-worker"}`, cookies, nil), http.StatusServiceUnavailable)
	if len(getStopCalls()) == 0 {
		t.Fatalf("expected best-effort Stop attempt on failed Start (H3)")
	}
	var refundCount int
	var metaJSON string
	if err := pool.QueryRow(context.Background(), `SELECT COUNT(*) FROM ledger_entries WHERE user_id = $1 AND kind = 'pod_refund'`, userID).Scan(&refundCount); err != nil || refundCount != 1 {
		t.Fatalf("expected exactly 1 pod_refund after failed Start, got %d err=%v", refundCount, err)
	}
	if err := pool.QueryRow(context.Background(), `SELECT metadata::text FROM ledger_entries WHERE user_id = $1 AND kind = 'pod_refund' LIMIT 1`, userID).Scan(&metaJSON); err != nil {
		t.Fatalf("read refund metadata: %v", err)
	}
	if strings.Contains(metaJSON, "internal secret error leak") || !strings.Contains(metaJSON, "runner_unavailable") {
		t.Fatalf("expected fixed safe reason in ledger metadata (H4), got %s", metaJSON)
	}

	// Open breaker: next deploy fast-fails 503 BEFORE CreateDeploymentAtomically (balance unchanged, no extra refund/deploy rows).
	mu.Lock()
	startMode = "ok"
	stopMode = "ok"
	mu.Unlock()
	now.Store(time.Unix(1796800000, 0).UnixNano())
	// Re-trip breaker via 530 deploy:
	mu.Lock()
	startMode = "530"
	mu.Unlock()
	decodeMap(t, doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/projects", `{"name":"trip-pod","template":"heartbeat-worker"}`, cookies, nil), http.StatusServiceUnavailable)
	if !rr.IsBreakerOpen() {
		t.Fatal("expected breaker to open after 530")
	}
	var beforeDeploys int
	_ = pool.QueryRow(context.Background(), `SELECT COUNT(*) FROM deployments WHERE user_id = $1`, userID).Scan(&beforeDeploys)
	decodeMap(t, doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/projects", `{"name":"fastfail-pod","template":"heartbeat-worker"}`, cookies, nil), http.StatusServiceUnavailable)
	var afterDeploys int
	_ = pool.QueryRow(context.Background(), `SELECT COUNT(*) FROM deployments WHERE user_id = $1`, userID).Scan(&afterDeploys)
	if afterDeploys != beforeDeploys {
		t.Fatalf("expected breaker fast-fail 503 before CreateDeploymentAtomically (H6), deployments %d -> %d", beforeDeploys, afterDeploys)
	}

	// H1: Parallel double FailAndRefundDeployment on same starting pod credits user ONLY once.
	doubleID := "pod-deadbeef0001"
	_, _, err := st.CreateDeploymentAtomically(context.Background(), store.Deployment{
		ID:            doubleID,
		UserID:        userID,
		Name:          "double-refund",
		Template:      "heartbeat-worker",
		Runtime:       "remote-docker",
		ContainerName: "launchpad-" + doubleID,
		Status:        "starting",
		SecurityScore: 100,
		CostCredits:   10,
	}, "ldg_dbl_debit_1", 10)
	if err != nil {
		t.Fatalf("seed starting dep: %v", err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_ = st.FailAndRefundDeployment(context.Background(), userID, doubleID, fmt.Sprintf("ldg_dbl_ref_%d", idx), 10, "parallel_test")
		}(i)
	}
	wg.Wait()
	var doubleRefunds int
	_ = pool.QueryRow(context.Background(), `SELECT COUNT(*) FROM ledger_entries WHERE ref_id = $1 AND kind = 'pod_refund'`, doubleID).Scan(&doubleRefunds)
	if doubleRefunds != 1 {
		t.Fatalf("expected exactly 1 refund under concurrent FailAndRefundDeployment (H1), got %d", doubleRefunds)
	}

	// H2: SweepStaleStartingPods refunds and stops pods stuck in starting > 2m.
	staleID := "pod-deadbeef0002"
	_, _, err = st.CreateDeploymentAtomically(context.Background(), store.Deployment{
		ID:            staleID,
		UserID:        userID,
		Name:          "stale-pod",
		Template:      "heartbeat-worker",
		Runtime:       "remote-docker",
		ContainerName: "launchpad-" + staleID,
		Status:        "starting",
		SecurityScore: 100,
		CostCredits:   10,
	}, "ldg_stale_debit_1", 10)
	if err != nil {
		t.Fatalf("seed stale dep: %v", err)
	}
	if _, err := pool.Exec(context.Background(), `UPDATE deployments SET created_at = NOW() - INTERVAL '5 minutes' WHERE id = $1`, staleID); err != nil {
		t.Fatalf("age stale deployment: %v", err)
	}
	now.Add(35 * int64(time.Second))
	clearStopCalls()
	if err := srv.SweepStaleStartingPods(context.Background()); err != nil {
		t.Fatalf("SweepStaleStartingPods error: %v", err)
	}
	var staleRefunds int
	_ = pool.QueryRow(context.Background(), `SELECT COUNT(*) FROM ledger_entries WHERE ref_id = $1 AND kind = 'pod_refund'`, staleID).Scan(&staleRefunds)
	if sc := getStopCalls(); staleRefunds != 1 || len(sc) == 0 {
		t.Fatalf("expected stale sweeper to attempt Stop and insert 1 refund (H2), refunds=%d stops=%v", staleRefunds, sc)
	}

	// Advance cooldown and deploy two healthy remote pods
	now.Add(35 * int64(time.Second))
	mu.Lock()
	startMode = "ok"
	stopMode = "ok"
	mu.Unlock()
	dep1Res := decodeMap(t, doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/projects", `{"name":"live-pod-1","template":"heartbeat-worker"}`, cookies, nil), http.StatusCreated)
	pod1ID := dep1Res["deployment"].(map[string]any)["id"].(string)
	if dep1Res["deployment"].(map[string]any)["status"] != "running" {
		t.Fatalf("expected remote pod status running (H9), got %+v", dep1Res["deployment"])
	}
	dep2Res := decodeMap(t, doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/projects", `{"name":"live-pod-2","template":"sleep-sandbox"}`, cookies, nil), http.StatusCreated)
	pod2ID := dep2Res["deployment"].(map[string]any)["id"].(string)

	// H5: Dashboard with hanging runnerd completes < 2.5s, keeps both pods "running", and reports runnerOnline=false.
	mu.Lock()
	inspectHang = true
	inspectBatches = 0
	mu.Unlock()
	startDash := time.Now()
	dash := decodeMap(t, doReq(h, http.MethodGet, "http://127.0.0.1:8080/api/dashboard", "", cookies, nil), http.StatusOK)
	elapsed := time.Since(startDash)
	if elapsed > 2500*time.Millisecond {
		t.Fatalf("expected dashboard to bound hanging runnerd inspect <2.5s, took %v", elapsed)
	}
	mu.Lock()
	gotBatches := inspectBatches
	mu.Unlock()
	if gotBatches != 1 {
		t.Fatalf("expected single batched inspect call, got %d", gotBatches)
	}
	if cfgMap := dash["config"].(map[string]any); cfgMap["runnerOnline"] != false {
		t.Fatalf("expected config.runnerOnline=false when inspect hung, got %+v", cfgMap)
	}
	gotPod1 := decodeMap(t, doReq(h, http.MethodGet, "http://127.0.0.1:8080/api/projects/"+pod1ID, "", cookies, nil), http.StatusOK)
	if gotPod1["status"] != "running" {
		t.Fatalf("expected active pod to stay running when runner offline (H5), got %v", gotPod1["status"])
	}

	// H8: Logs offline returns 200 immediately without hitting runnerd while breaker open.
	mu.Lock()
	logsBefore := logsCalls
	mu.Unlock()
	logsRes := decodeMap(t, doReq(h, http.MethodGet, "http://127.0.0.1:8080/api/projects/"+pod1ID+"/logs", "", cookies, nil), http.StatusOK)
	mu.Lock()
	logsAfter := logsCalls
	mu.Unlock()
	if logsAfter != logsBefore || !strings.Contains(strings.ToLower(logsRes["logs"].(string)), "offline") {
		t.Fatalf("expected immediate offline logs message (H8), got calls=%d res=%+v", logsAfter-logsBefore, logsRes)
	}

	// H7: Stop offline returns 202 deferred + marks DB stopped.
	stopRes := decodeMap(t, doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/projects/"+pod1ID+"/stop", `{}`, cookies, nil), http.StatusAccepted)
	if stopRes["cleanup"] != "deferred" || stopRes["deployment"].(map[string]any)["status"] != "stopped" {
		t.Fatalf("expected 202 deferred stopped deployment (H7), got %+v", stopRes)
	}

	// H7: Stop rejected (4xx) returns 502 and leaves DB status running.
	now.Add(35 * int64(time.Second))
	mu.Lock()
	inspectHang = false
	stopMode = "400"
	mu.Unlock()
	decodeMap(t, doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/projects/"+pod2ID+"/stop", `{}`, cookies, nil), http.StatusBadGateway)
	stillRunning := decodeMap(t, doReq(h, http.MethodGet, "http://127.0.0.1:8080/api/projects/"+pod2ID, "", cookies, nil), http.StatusOK)
	if stillRunning["status"] != "running" {
		t.Fatalf("expected DB status unchanged (running) on 4xx runner reject -> 502, got %v", stillRunning["status"])
	}

	// H-B: Stopping a pod in 'starting' state returns 409 Conflict, and FinalizeDeploymentStart enforces AND status='starting'.
	startingID := "pod-deadbeef0003"
	_, _, err = st.CreateDeploymentAtomically(context.Background(), store.Deployment{
		ID:            startingID,
		UserID:        userID,
		Name:          "starting-pod",
		Template:      "heartbeat-worker",
		Runtime:       "remote-docker",
		ContainerName: "",
		Status:        "starting",
		SecurityScore: 100,
		CostCredits:   10,
	}, "ldg_start_debit_1", 10)
	if err != nil {
		t.Fatalf("seed starting pod for H-B: %v", err)
	}
	decodeMap(t, doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/projects/"+startingID+"/stop", `{}`, cookies, nil), http.StatusConflict)
	if _, err := st.FinalizeDeploymentStart(context.Background(), userID, doubleID, "launchpad-"+doubleID, "running", 100, nil); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected FinalizeDeploymentStart to fail closed when status != starting (H-B), got %v", err)
	}
}

func registerAndFund(t *testing.T, h http.Handler, username string, amount int64) (string, string, []*http.Cookie) {
	t.Helper()
	reg := doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/register", fmt.Sprintf(`{"username":%q,"password":"strongpassword1"}`, username), nil, nil)
	regData := decodeMap(t, reg, http.StatusCreated)
	cookies := reg.Result().Cookies()
	if amount > 0 {
		topup := decodeMap(t, doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/topups", fmt.Sprintf(`{"amount":%d}`, amount), cookies, nil), http.StatusCreated)
		decodeMap(t, doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/sandbox/confirm",
			fmt.Sprintf(`{"orderId":%q}`, topup["orderId"].(string)), cookies, nil), http.StatusOK)
	}
	return regData["user"].(map[string]any)["id"].(string), regData["apiKey"].(string), cookies
}

func TestStarterCreditsRegisterIdempotentAndExposed(t *testing.T) {
	st, _, h, pool := setupTestEnv(t, nil, func(c *config.Config) { c.StarterCredits = 50 })
	ctx := context.Background()

	reg := doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/register", `{"username":"starter","password":"strongpassword1"}`, nil, nil)
	regData := decodeMap(t, reg, http.StatusCreated)
	user := regData["user"].(map[string]any)
	userID := user["id"].(string)
	if user["balance"] != float64(50) {
		t.Fatalf("expected register response balance 50, got %v", user["balance"])
	}

	health := decodeMap(t, doReq(h, http.MethodGet, "http://127.0.0.1:8080/healthz", "", nil, nil), http.StatusOK)
	if health["starterCredits"] != float64(50) {
		t.Fatalf("expected /healthz starterCredits=50, got %v", health["starterCredits"])
	}
	dash := decodeMap(t, doReq(h, http.MethodGet, "http://127.0.0.1:8080/api/dashboard", "", reg.Result().Cookies(), nil), http.StatusOK)
	if dash["config"].(map[string]any)["starterCredits"] != float64(50) {
		t.Fatalf("expected dashboard config starterCredits=50, got %v", dash["config"])
	}

	// Repeated grants are no-ops.
	bal, inserted, err := st.GrantStarterCredits(ctx, "ldg_starter_dup", userID, 50)
	if err != nil || inserted || bal != 50 {
		t.Fatalf("expected duplicate grant no-op (50,false), got (%d,%v,%v)", bal, inserted, err)
	}
	// amount <= 0 returns the current balance without granting.
	bal, inserted, err = st.GrantStarterCredits(ctx, "ldg_starter_zero", userID, 0)
	if err != nil || inserted || bal != 50 {
		t.Fatalf("expected zero grant no-op (50,false), got (%d,%v,%v)", bal, inserted, err)
	}

	// 16 concurrent grants for a fresh user insert exactly once.
	fresh, err := st.CreateUser(ctx, "usr_starter_fresh", "starter-fresh", "$2a$10$placeholderplaceholderplaceholderplaceholde")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	var wg sync.WaitGroup
	var insertedCount atomic.Int32
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, ok, err := st.GrantStarterCredits(ctx, fmt.Sprintf("ldg_starter_par_%02d", i), fresh.ID, 50)
			if err != nil {
				t.Errorf("parallel grant %d: %v", i, err)
			}
			if ok {
				insertedCount.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if insertedCount.Load() != 1 {
		t.Fatalf("expected exactly 1 inserted starter grant, got %d", insertedCount.Load())
	}
	for _, id := range []string{userID, fresh.ID} {
		u, _ := st.GetUserByID(ctx, id)
		sum, _ := st.SumLedger(ctx, id)
		var grants int
		_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM ledger_entries WHERE user_id = $1 AND kind = 'starter_grant'`, id).Scan(&grants)
		if u.Balance != 50 || sum != 50 || grants != 1 {
			t.Fatalf("user %s: expected balance=ledgerSum=50 with 1 grant, got balance=%d sum=%d grants=%d", id, u.Balance, sum, grants)
		}
	}

	// Default STARTER_CREDITS=0 grants nothing.
	_, _, h0, _ := setupTestEnv(t, nil)
	zero := decodeMap(t, doReq(h0, http.MethodPost, "http://127.0.0.1:8080/api/register", `{"username":"nostarter","password":"strongpassword1"}`, nil, nil), http.StatusCreated)
	if zero["user"].(map[string]any)["balance"] != float64(0) {
		t.Fatalf("expected no starter credits by default, got %v", zero["user"])
	}
}

func TestWebhookCrossProviderAmountAndEventGuards(t *testing.T) {
	st, cfg, h, _ := setupTestEnv(t, nil)
	ctx := context.Background()
	userID, _, cookies := registerAndFund(t, h, "whguard", 0)

	topup := decodeMap(t, doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/topups", `{"amount":100}`, cookies, nil), http.StatusCreated)
	sandboxOrder := topup["orderId"].(string)
	if _, err := st.CreatePayment(ctx, store.Payment{ID: "pay_guard_sp", UserID: userID, Provider: "sumopod", OrderID: "ORD-GUARD-SP", Amount: 200, Status: "pending"}); err != nil {
		t.Fatalf("seed sumopod payment: %v", err)
	}

	sandboxWH := func(body string) *httptest.ResponseRecorder {
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		return doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/webhooks/sandbox", body, nil, map[string]string{
			"X-Launchpad-Timestamp": ts,
			"X-Launchpad-Signature": payment.SignLocalHMAC(cfg.WebhookSecret, ts, []byte(body)),
		})
	}
	svixWH := func(id, body string) *httptest.ResponseRecorder {
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		sig, err := payment.SignSvixSignature(cfg.SumoPodPayWebhookSecret, id, ts, []byte(body))
		if err != nil {
			t.Fatalf("sign svix: %v", err)
		}
		return doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/webhooks/sumopod", body, nil, map[string]string{
			"svix-id": id, "svix-timestamp": ts, "svix-signature": sig,
		})
	}

	// Cross-provider confusion: each signer can only settle its own provider's orders.
	decodeMap(t, sandboxWH(`{"event_id":"evt-x1","order_id":"ORD-GUARD-SP","amount":200,"status":"completed"}`), http.StatusNotFound)
	decodeMap(t, svixWH("msg_x2", fmt.Sprintf(`{"event":"payment.completed","data":{"order_id":%q,"amount":100}}`, sandboxOrder)), http.StatusNotFound)

	// Missing, zero, negative, or mismatched amounts never settle.
	for i, amt := range []string{``, `"amount":0,`, `"amount":-100,`, `"amount":99,`} {
		body := fmt.Sprintf(`{"event_id":"evt-amt-%d","order_id":%q,%s"status":"completed"}`, i, sandboxOrder, amt)
		decodeMap(t, sandboxWH(body), http.StatusConflict)
	}
	decodeMap(t, svixWH("msg_amt0", `{"event":"payment.completed","data":{"order_id":"ORD-GUARD-SP"}}`), http.StatusConflict)

	// Empty or non-completed status/event fails closed as ignored.
	for _, status := range []string{``, `"status":"",`, `"status":"pending",`} {
		body := fmt.Sprintf(`{"event_id":"evt-st","order_id":%q,"amount":100,%s"provider_tx_id":"tx"}`, sandboxOrder, status)
		m := decodeMap(t, sandboxWH(body), http.StatusOK)
		if m["ignored"] != true {
			t.Fatalf("expected ignored for status payload %s, got %v", body, m)
		}
	}
	m := decodeMap(t, svixWH("msg_noevent", `{"data":{"order_id":"ORD-GUARD-SP","amount":200}}`), http.StatusOK)
	if m["ignored"] != true {
		t.Fatalf("expected event-less SumoPod webhook to be ignored, got %v", m)
	}

	if u, _ := st.GetUserByID(ctx, userID); u.Balance != 0 {
		t.Fatalf("expected no credits applied by rejected webhooks, got balance %d", u.Balance)
	}

	// Store-level guard: provider mismatch is ErrNotFound, non-positive amount is ErrAmountMismatch.
	if _, _, err := st.ApplyPaymentWebhook(ctx, "ldg_g1", "sandbox", "ORD-GUARD-SP", "evt-g1", "", 200, nil); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for provider mismatch, got %v", err)
	}
	if _, _, err := st.ApplyPaymentWebhook(ctx, "ldg_g2", "sumopod", "ORD-GUARD-SP", "evt-g2", "", 0, nil); !errors.Is(err, store.ErrAmountMismatch) {
		t.Fatalf("expected ErrAmountMismatch for zero amount, got %v", err)
	}

	// Correct provider + matching amount + completed status settles.
	ok := decodeMap(t, sandboxWH(fmt.Sprintf(`{"event_id":"evt-ok","order_id":%q,"amount":100,"status":"COMPLETED"}`, sandboxOrder)), http.StatusOK)
	if ok["applied"] != true || ok["balance"] != float64(100) {
		t.Fatalf("expected valid sandbox webhook to apply 100, got %v", ok)
	}
}

type recordingUpstream struct {
	mu   sync.Mutex
	reqs []ai.ChatRequest
	err  error
}

func (*recordingUpstream) Name() string { return "recording-mock" }
func (u *recordingUpstream) ChatCompletion(_ context.Context, req ai.ChatRequest) (ai.ChatResponse, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.reqs = append(u.reqs, req)
	if u.err != nil {
		return ai.ChatResponse{}, u.err
	}
	return ai.ChatResponse{
		Model:   req.Model,
		Choices: []ai.ChatChoice{{Index: 0, Message: ai.ChatMessage{Role: "assistant", Content: "ok"}}},
		Usage:   ai.UsageInfo{PromptTokens: 1, CompletionTokens: 1, TotalTokens: 2},
	}, nil
}

func (u *recordingUpstream) last() ai.ChatRequest {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.reqs[len(u.reqs)-1]
}

func TestAIModelAllowlistAndParamClamping(t *testing.T) {
	up := &recordingUpstream{}
	st, _, h, _ := setupTestEnv(t, up, func(c *config.Config) {
		c.AIUpstreamModel = "primary-model"
		c.AIUpstreamFallbackModels = []string{"fallback-model"}
	})
	userID, apiKey, _ := registerAndFund(t, h, "allowlist", 100)
	call := func(body string, want int) map[string]any {
		t.Helper()
		return decodeMap(t, doReq(h, http.MethodPost, "http://127.0.0.1:8080/v1/chat/completions", body, nil, map[string]string{
			"Authorization": "Bearer " + apiKey,
		}), want)
	}

	for _, bad := range []string{
		`{"model":"gpt-4o","messages":[{"role":"user","content":"x"}]}`,
		`{"model":"primary-model","temperature":2.5,"messages":[{"role":"user","content":"x"}]}`,
		`{"model":"primary-model","temperature":-0.1,"messages":[{"role":"user","content":"x"}]}`,
		`{"model":"primary-model","reasoning_effort":"maximum","messages":[{"role":"user","content":"x"}]}`,
	} {
		call(bad, http.StatusBadRequest)
	}
	if res := call(`{"model":"evil/model","messages":[{"role":"user","content":"x"}]}`, http.StatusBadRequest); res["error"].(map[string]any)["message"] != "Unsupported model" {
		t.Fatalf("expected Unsupported model error, got %v", res)
	}
	if u, _ := st.GetUserByID(context.Background(), userID); u.Balance != 100 || len(up.reqs) != 0 {
		t.Fatalf("rejected requests must not reserve credits or reach upstream: balance=%d upstreamCalls=%d", u.Balance, len(up.reqs))
	}

	for _, alias := range []string{"", "default", "gpt-4o-mini", "GPT-4o-Mini"} {
		call(fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"x"}]}`, alias), http.StatusOK)
		if got := up.last().Model; got != "primary-model" {
			t.Fatalf("alias %q should map to primary-model, got %q", alias, got)
		}
	}
	call(`{"model":"fallback-model","messages":[{"role":"user","content":"x"}]}`, http.StatusOK)
	if up.last().Model != "fallback-model" {
		t.Fatalf("expected allowlisted fallback model forwarded, got %q", up.last().Model)
	}

	call(`{"model":"primary-model","max_tokens":999999,"max_completion_tokens":-5,"temperature":1.5,"reasoning_effort":"HIGH","messages":[{"role":"user","content":"x"}]}`, http.StatusOK)
	got := up.last()
	if got.MaxTokens != 4096 || got.MaxCompletionTokens != 0 || got.Temperature == nil || *got.Temperature != 1.5 || got.ReasoningEffort != "high" {
		t.Fatalf("unexpected clamped request: %+v", got)
	}
}

func TestPlaygroundRejectsDisabledRefundSimulation(t *testing.T) {
	up := &recordingUpstream{}
	st, _, h, _ := setupTestEnv(t, up, func(c *config.Config) {
		c.AllowSandboxSimulator = false
		c.StarterCredits = 50
	})
	reg := doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/register",
		`{"username":"refunddisabled","password":"strongpassword1"}`, nil, nil)
	userID := decodeMap(t, reg, http.StatusCreated)["user"].(map[string]any)["id"].(string)
	decodeMap(t, doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/ai",
		`{"prompt":"refund test","simulateError":true}`, reg.Result().Cookies(), nil), http.StatusForbidden)
	if len(up.reqs) != 0 {
		t.Fatalf("disabled simulation must not call upstream, got %d calls", len(up.reqs))
	}
	entries, err := st.ListLedger(context.Background(), userID, 10)
	if err != nil || len(entries) != 1 || entries[0].Kind != "starter_grant" || entries[0].BalanceAfter != 50 {
		t.Fatalf("disabled simulation must leave credits untouched: entries=%+v err=%v", entries, err)
	}
}

func TestAIRefundMetadataSanitizedAndReasons(t *testing.T) {
	up := &recordingUpstream{err: errors.New("upstream 500 from https://internal.example/v1?key=SECRET-LEAK")}
	st, _, h, _ := setupTestEnv(t, up)
	userID, apiKey, cookies := registerAndFund(t, h, "refundmeta", 100)

	decodeMap(t, doReq(h, http.MethodPost, "http://127.0.0.1:8080/v1/chat/completions",
		`{"messages":[{"role":"user","content":"x"}]}`, nil, map[string]string{"Authorization": "Bearer " + apiKey}), http.StatusBadGateway)
	up.err = fmt.Errorf("wrapped: %w", context.DeadlineExceeded)
	decodeMap(t, doReq(h, http.MethodPost, "http://127.0.0.1:8080/v1/chat/completions",
		`{"messages":[{"role":"user","content":"x"}]}`, nil, map[string]string{"Authorization": "Bearer " + apiKey}), http.StatusBadGateway)
	sim := decodeMap(t, doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/ai",
		`{"prompt":"x","simulateError":true}`, cookies, nil), http.StatusBadGateway)
	if sim["refunded"] != true || sim["balance"] != float64(100) {
		t.Fatalf("expected simulated outage refunded=true balance=100, got %v", sim)
	}

	entries, err := st.ListLedger(context.Background(), userID, 30)
	if err != nil {
		t.Fatalf("list ledger: %v", err)
	}
	var reasons []string
	for _, e := range entries {
		if strings.Contains(string(e.Metadata), "SECRET-LEAK") || strings.Contains(string(e.Metadata), "internal.example") {
			t.Fatalf("raw upstream error leaked into ledger metadata: %s", e.Metadata)
		}
		if e.Kind == "ai_refund" {
			var meta map[string]string
			_ = json.Unmarshal(e.Metadata, &meta)
			reasons = append(reasons, meta["reason"])
		}
	}
	want := map[string]bool{"upstream_error": true, "upstream_timeout": true, "simulated_outage": true}
	if len(reasons) != 3 {
		t.Fatalf("expected 3 ai_refund entries, got %v", reasons)
	}
	for _, r := range reasons {
		if !want[r] {
			t.Fatalf("unexpected refund reason %q (all: %v)", r, reasons)
		}
		delete(want, r)
	}
}

func TestSweepStaleReservedAIUsage(t *testing.T) {
	st, _, h, pool := setupTestEnv(t, nil)
	ctx := context.Background()
	userID, _, _ := registerAndFund(t, h, "sweeper", 100)

	if _, err := st.ReserveAIUsage(ctx, "aiu_stale_1", "ldg_stale_r1", userID, "", "gpt-4o-mini", "mock", 8); err != nil {
		t.Fatalf("reserve stale: %v", err)
	}
	if _, err := st.ReserveAIUsage(ctx, "aiu_fresh_1", "ldg_fresh_r1", userID, "", "gpt-4o-mini", "mock", 8); err != nil {
		t.Fatalf("reserve fresh: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE ai_usage SET created_at = NOW() - INTERVAL '20 minutes' WHERE id = 'aiu_stale_1'`); err != nil {
		t.Fatalf("backdate usage: %v", err)
	}

	n, err := st.SweepStaleReservedAIUsage(ctx, 10*time.Minute)
	if err != nil || n != 1 {
		t.Fatalf("expected 1 stale reservation swept, got n=%d err=%v", n, err)
	}
	if n2, err := st.SweepStaleReservedAIUsage(ctx, 10*time.Minute); err != nil || n2 != 0 {
		t.Fatalf("expected second sweep to be a no-op, got n=%d err=%v", n2, err)
	}

	var staleStatus, freshStatus string
	_ = pool.QueryRow(ctx, `SELECT status FROM ai_usage WHERE id = 'aiu_stale_1'`).Scan(&staleStatus)
	_ = pool.QueryRow(ctx, `SELECT status FROM ai_usage WHERE id = 'aiu_fresh_1'`).Scan(&freshStatus)
	if staleStatus != "refunded" || freshStatus != "reserved" {
		t.Fatalf("unexpected statuses stale=%q fresh=%q", staleStatus, freshStatus)
	}
	u, _ := st.GetUserByID(ctx, userID)
	sum, _ := st.SumLedger(ctx, userID)
	if u.Balance != 92 || sum != 92 {
		t.Fatalf("expected balance=ledgerSum=92 after sweep, got balance=%d sum=%d", u.Balance, sum)
	}
}

func TestCSRFHSTSAndFavicon(t *testing.T) {
	_, _, prod, _ := setupTestEnv(t, nil, func(c *config.Config) {
		c.AppEnv = "production"
		c.AppOrigin = "https://launchpad.rahardjo.dev"
	})
	base := "https://launchpad.rahardjo.dev"

	if hsts := doReq(prod, http.MethodGet, base+"/", "", nil, nil).Header().Get("Strict-Transport-Security"); hsts != "max-age=31536000; includeSubDomains" {
		t.Fatalf("expected HSTS on HTTPS origin, got %q", hsts)
	}

	// Cross-site fetch metadata is rejected on cookie-auth mutating routes.
	decodeMap(t, doReq(prod, http.MethodPost, base+"/api/logout", `{}`, nil, map[string]string{"Sec-Fetch-Site": "cross-site"}), http.StatusForbidden)
	// Missing Origin + non-JSON body (classic form CSRF) is rejected in production.
	decodeMap(t, doReq(prod, http.MethodPost, base+"/api/logout", `x=1`, nil, map[string]string{"Content-Type": "application/x-www-form-urlencoded"}), http.StatusForbidden)
	decodeMap(t, doReq(prod, http.MethodPost, base+"/api/logout", "", nil, nil), http.StatusForbidden)
	// Same-origin fetch metadata or JSON content type passes the CSRF gate.
	decodeMap(t, doReq(prod, http.MethodPost, base+"/api/logout", "", nil, map[string]string{"Sec-Fetch-Site": "same-origin"}), http.StatusOK)
	decodeMap(t, doReq(prod, http.MethodPost, base+"/api/logout", `{}`, nil, nil), http.StatusOK)
	// Foreign Origin still rejected.
	decodeMap(t, doReq(prod, http.MethodPost, base+"/api/logout", `{}`, nil, map[string]string{"Origin": "https://evil.example"}), http.StatusForbidden)
	// Webhooks and bearer API are exempt from browser CSRF checks.
	decodeMap(t, doReq(prod, http.MethodPost, base+"/api/webhooks/sandbox", `{}`, nil, map[string]string{"Sec-Fetch-Site": "cross-site"}), http.StatusUnauthorized)
	decodeMap(t, doReq(prod, http.MethodPost, base+"/v1/chat/completions", `{}`, nil, map[string]string{"Sec-Fetch-Site": "cross-site"}), http.StatusUnauthorized)

	_, _, dev, _ := setupTestEnv(t, nil)
	devRec := doReq(dev, http.MethodGet, "http://127.0.0.1:8080/", "", nil, nil)
	if devRec.Header().Get("Strict-Transport-Security") != "" {
		t.Fatalf("HSTS must not be sent on plain-HTTP origin")
	}
	decodeMap(t, doReq(dev, http.MethodPost, "http://127.0.0.1:8080/api/logout", `{}`, nil, map[string]string{"Sec-Fetch-Site": "cross-site"}), http.StatusForbidden)

	fav := doReq(prod, http.MethodGet, base+"/favicon.ico", "", nil, nil)
	if fav.Code != http.StatusOK || fav.Header().Get("Content-Type") != "image/svg+xml" || !strings.HasPrefix(fav.Body.String(), "<svg") {
		t.Fatalf("expected 200 image/svg+xml favicon, got code=%d ct=%q", fav.Code, fav.Header().Get("Content-Type"))
	}
}

func TestRateLimiterIgnoresSpoofedXFFAndCapsBuckets(t *testing.T) {
	_, _, h, _ := setupTestEnv(t, nil, func(c *config.Config) { c.DisableRateLimit = false })
	login := func(headers map[string]string) int {
		return doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/login", `{"username":"nobody","password":"badpassword"}`, nil, headers).Code
	}
	// Rotating the spoofable leftmost XFF hop must not mint fresh buckets.
	for i := 0; i < 20; i++ {
		if code := login(map[string]string{"X-Forwarded-For": fmt.Sprintf("10.9.%d.1, 203.0.113.9", i)}); code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: want 401, got %d", i+1, code)
		}
	}
	if code := login(map[string]string{"X-Forwarded-For": "1.1.1.1, 203.0.113.9"}); code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 despite rotated leftmost XFF, got %d", code)
	}
	// Client-supplied CF-Connecting-IP / X-Real-IP must not mint fresh buckets: production is not behind Cloudflare.
	for _, spoof := range []map[string]string{
		{"CF-Connecting-IP": "198.51.100.7", "X-Forwarded-For": "203.0.113.9"},
		{"X-Real-IP": "198.51.100.8", "X-Forwarded-For": "203.0.113.9"},
		{"CF-Connecting-IP": "not-an-ip", "X-Real-IP": "nope", "X-Forwarded-For": "203.0.113.9"},
	} {
		if code := login(spoof); code != http.StatusTooManyRequests {
			t.Fatalf("expected 429 despite spoofed client-IP headers %v, got %d", spoof, code)
		}
	}
	// The rightmost public hop appended by the edge proxy identifies a distinct client.
	if code := login(map[string]string{"X-Forwarded-For": "203.0.113.9, 198.51.100.7"}); code != http.StatusUnauthorized {
		t.Fatalf("expected distinct rightmost XFF client to be allowed, got %d", code)
	}

	lim := server.NewRateLimiter(2, time.Minute)
	now := time.Unix(1700000000, 0)
	for i := 0; i < 10000; i++ {
		key := fmt.Sprintf("key-%d", i)
		firstHit := now
		if i == 0 {
			firstHit = now.Add(-time.Second)
		}
		if !lim.Allow(key, firstHit) {
			t.Fatalf("key %d unexpectedly denied below cap", i)
		}
		if i != 9999 && !lim.Allow(key, now) {
			t.Fatalf("key %d unexpectedly denied before reaching its limit", i)
		}
	}
	if !lim.Allow("replacement", now) {
		t.Fatal("expected room from the bucket below its limit")
	}
	for i := 0; i < 9999; i++ {
		if lim.Allow(fmt.Sprintf("key-%d", i), now) {
			t.Fatalf("key %d lost its exhausted bucket", i)
		}
	}
	if !lim.Allow("replacement", now) {
		t.Fatal("expected the replacement bucket to reach its limit")
	}
	if !lim.Allow("new-client", now) {
		t.Fatal("expected a full map of exhausted buckets to admit a new client")
	}
	for i := 1; i < 9999; i++ {
		if lim.Allow(fmt.Sprintf("key-%d", i), now) {
			t.Fatalf("key %d lost its exhausted bucket instead of the earliest one", i)
		}
	}
	if lim.Allow("replacement", now) {
		t.Error("replacement lost its exhausted bucket instead of the earliest one")
	}
	if !lim.Allow("key-0", now) {
		t.Error("expected the earliest-reset exhausted bucket to be evicted")
	}
	if !lim.Allow("new-client", now.Add(time.Minute)) {
		t.Fatal("expected expired buckets to be pruned at the window boundary")
	}

	v6 := server.NewRateLimiter(1, time.Minute)
	if !v6.Allow("2001:db8:1:2::1", now) || v6.Allow("2001:db8:1:2::2", now) {
		t.Error("expected two IPv6 addresses in the same /64 to share a bucket")
	}
	if !v6.Allow("2001:db8:1:3::1", now) {
		t.Error("expected a distinct IPv6 /64 to have a separate bucket")
	}
}
