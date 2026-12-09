package server_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"rahardjo.dev/launchpad/internal/ai"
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
		WebhookSecret:           "test-local-webhook-secret",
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

	srv := server.New(cfg, st, runner.NewSimulated(), up)
	return st, cfg, srv.Handler(), pool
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
	topup2 := decodeMap(t, doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/topups", `{"amount":50}`, cookies, nil), http.StatusCreated)
	orderID2 := topup2["orderId"].(string)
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
	_, _, h, _ := setupTestEnv(t, liveUp, func(c *config.Config) {
		c.AIUpstreamURL = "https://generativelanguage.googleapis.com/v1beta/openai"
		c.AIUpstreamKey = "test-google-key"
		c.AIUpstreamModel = "gemini-4-hydrogen"
		c.SumoPodPayWebhookSecret = "whtok_testtoken123"
	})

	reg := doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/register", `{"username":"gemuser","password":"strongpassword1"}`, nil, nil)
	regData := decodeMap(t, reg, http.StatusCreated)
	apiKey := regData["apiKey"].(string)
	cookies := reg.Result().Cookies()

	// Create top-up & settle via whtok_ webhook token.
	topup := decodeMap(t, doReq(h, http.MethodPost, "http://127.0.0.1:8080/api/topups", `{"amount":100}`, cookies, nil), http.StatusCreated)
	orderID := topup["orderId"].(string)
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

	// Explicit reasoning_effort "xhigh" is preserved.
	decodeMap(t, doReq(h, http.MethodPost, "http://127.0.0.1:8080/v1/chat/completions",
		`{"model":"gemini-4-hydrogen","reasoning_effort":"xhigh","messages":[{"role":"user","content":"ping2"}]}`, nil, map[string]string{
			"Authorization": "Bearer " + apiKey,
		}), http.StatusOK)

	if len(seenBodies) != 2 {
		t.Fatalf("expected 2 upstream requests, got %d", len(seenBodies))
	}
	if seenBodies[0]["model"] != "gemini-4-hydrogen" || seenBodies[0]["reasoning_effort"] != "low" {
		t.Fatalf("unexpected req 0 forwarded payload: %v", seenBodies[0])
	}
	if seenBodies[1]["reasoning_effort"] != "xhigh" {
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
