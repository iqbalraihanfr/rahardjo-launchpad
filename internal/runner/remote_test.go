package runner

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testRemoteSecret = "0123456789abcdef0123456789abcdef_runner_test_key"

func TestSigningGoldenVectorAndVerification(t *testing.T) {
	secret := "super-secret-runner-signing-key-32bytes!!"
	method := http.MethodPost
	path := "/v1/pods"
	ts := "1796800000"
	nonce := "00112233445566778899aabbccddeeff"
	body := []byte(`{"depId":"pod-0123456789ab","ownerId":"usr_0123456789abcdef01234567","template":"heartbeat-worker"}`)

	bodySum := sha256.Sum256(body)
	wantCanon := "LPR1\nPOST\n/v1/pods\n1796800000\n00112233445566778899aabbccddeeff\n" + hex.EncodeToString(bodySum[:])
	if gotCanon := CanonicalSigningString(method, path, ts, nonce, body); gotCanon != wantCanon {
		t.Fatalf("canonical signing string mismatch:\ngot:  %q\nwant: %q", gotCanon, wantCanon)
	}

	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(wantCanon))
	wantSig := "v1=" + hex.EncodeToString(mac.Sum(nil))
	if gotSig := SignPayload(secret, method, path, ts, nonce, body); gotSig != wantSig {
		t.Fatalf("golden signature mismatch:\ngot:  %s\nwant: %s", gotSig, wantSig)
	}

	boot := time.Unix(1796799900, 0)
	now := time.Unix(1796800000, 0)

	makeReq := func(rTs, rNonce, rSig string) *http.Request {
		req := httptest.NewRequest(method, "https://runner.example.com"+path, nil)
		req.Header.Set(HeaderTimestamp, rTs)
		req.Header.Set(HeaderNonce, rNonce)
		req.Header.Set(HeaderSignature, rSig)
		return req
	}

	nonces := NewNonceCache(NonceTTL, 100)
	if code, err := VerifySignedRequest(makeReq(ts, nonce, wantSig), body, secret, boot, now, nonces); err != nil || code != http.StatusOK {
		t.Fatalf("valid signature rejected: code=%d err=%v", code, err)
	}

	// Replay same nonce must fail with 401
	if code, err := VerifySignedRequest(makeReq(ts, nonce, wantSig), body, secret, boot, now.Add(5*time.Second), nonces); err == nil || code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on nonce replay, got code=%d err=%v", code, err)
	}

	// Bad signature must return 401
	badSig := "v1=" + strings.Repeat("0", 64)
	if code, err := VerifySignedRequest(makeReq(ts, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", badSig), body, secret, boot, now, nonces); err == nil || code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on bad signature, got code=%d err=%v", code, err)
	}

	// +31s / -31s skew rejected
	tsFuture := "1796800031"
	nFuture := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	if code, _ := VerifySignedRequest(makeReq(tsFuture, nFuture, SignPayload(secret, method, path, tsFuture, nFuture, body)), body, secret, boot, now, nonces); code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on +31s skew, got %d", code)
	}
	tsPast := "1796799969"
	nPast := "cccccccccccccccccccccccccccccccc"
	if code, _ := VerifySignedRequest(makeReq(tsPast, nPast, SignPayload(secret, method, path, tsPast, nPast, body)), body, secret, boot, now, nonces); code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on -31s skew, got %d", code)
	}

	// Timestamp older than process boot rejected even within +/-30s
	tsPreBoot := "1796799990"
	nPreBoot := "dddddddddddddddddddddddddddddddd"
	if code, _ := VerifySignedRequest(makeReq(tsPreBoot, nPreBoot, SignPayload(secret, method, path, tsPreBoot, nPreBoot, body)), body, secret, time.Unix(1796799995, 0), now, nonces); code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on ts < boot, got %d", code)
	}

	// Saturated nonce cache returns 503 after valid HMAC
	tinyNonces := NewNonceCache(NonceTTL, 1)
	n1 := "11111111111111111111111111111111"
	n2 := "22222222222222222222222222222222"
	if code, _ := VerifySignedRequest(makeReq(ts, n1, SignPayload(secret, method, path, ts, n1, body)), body, secret, boot, now, tinyNonces); code != http.StatusOK {
		t.Fatalf("expected 200 on first nonce, got %d", code)
	}
	if code, _ := VerifySignedRequest(makeReq(ts, n2, SignPayload(secret, method, path, ts, n2, body)), body, secret, boot, now, tinyNonces); code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 on saturated nonce cache, got %d", code)
	}
}

func TestRegexValidationTable(t *testing.T) {
	cases := []struct {
		name string
		fn   func() bool
		want bool
	}{
		{"valid dep", func() bool { return ValidateDepID("pod-0123456789ab") }, true},
		{"dep path traversal", func() bool { return ValidateDepID("pod-../etc") }, false},
		{"dep uppercase", func() bool { return ValidateDepID("pod-0123456789AB") }, false},
		{"dep short", func() bool { return ValidateDepID("pod-123") }, false},
		{"valid owner", func() bool { return ValidateOwnerID("usr_0123456789abcdef01234567") }, true},
		{"owner flag injection", func() bool { return ValidateOwnerID("--privileged") }, false},
		{"owner hyphen", func() bool { return ValidateOwnerID("usr-0123456789abcdef01234567") }, false},
		{"valid cname", func() bool { return ValidateContainerName("launchpad-pod-0123456789ab") }, true},
		{"cname flag", func() bool { return ValidateContainerName("-v=/:/host") }, false},
		{"cname foreign", func() bool { return ValidateContainerName("postgres") }, false},
		{"pair match", func() bool { return ValidateStartPair("pod-0123456789ab", "launchpad-pod-0123456789ab", "usr_0123456789abcdef01234567") }, true},
		{"pair mismatch", func() bool { return ValidateStartPair("pod-0123456789ab", "launchpad-pod-ffffffffffff", "usr_0123456789abcdef01234567") }, false},
	}
	for _, tc := range cases {
		if got := tc.fn(); got != tc.want {
			t.Errorf("%s: got %v want %v", tc.name, got, tc.want)
		}
	}
}

func TestLocalDockerOwnerAndLabelGuards(t *testing.T) {
	r := NewLocalDocker()
	var dockerCmds [][]string
	r.ExecDocker = func(_ context.Context, args ...string) ([]byte, error) {
		dockerCmds = append(dockerCmds, args)
		if len(args) >= 2 && args[0] == "container" && args[1] == "inspect" {
			target := args[len(args)-1]
			switch target {
			case "launchpad-pod-aaaaaaaaaaaa":
				return []byte("cid-foreign-label\ttrue\tother-app\tusr_0123456789abcdef01234567\n"), nil
			case "launchpad-pod-bbbbbbbbbbbb":
				return []byte("cid-wrong-owner\ttrue\tdemo\tusr_999999999999999999999999\n"), nil
			case "launchpad-pod-cccccccccccc":
				return []byte("cid-right-owner\ttrue\tdemo\tusr_0123456789abcdef01234567\n"), nil
			}
		}
		if len(args) >= 2 && args[0] == "rm" {
			return []byte(args[len(args)-1]), nil
		}
		if len(args) >= 2 && args[0] == "logs" {
			return []byte("hello tick=1"), nil
		}
		return nil, fmt.Errorf("unexpected cmd: %v", args)
	}

	ctx := context.Background()
	owner := "usr_0123456789abcdef01234567"

	// Foreign label & wrong owner must fail with ErrRunnerNotFound and NEVER run logs/rm
	for _, cname := range []string{"launchpad-pod-aaaaaaaaaaaa", "launchpad-pod-bbbbbbbbbbbb"} {
		if _, err := r.Logs(ctx, owner, cname); !errors.Is(err, ErrRunnerNotFound) {
			t.Fatalf("Logs(%s): expected ErrRunnerNotFound, got %v", cname, err)
		}
		if err := r.Stop(ctx, owner, cname); !errors.Is(err, ErrRunnerNotFound) {
			t.Fatalf("Stop(%s): expected ErrRunnerNotFound, got %v", cname, err)
		}
	}
	for _, cmd := range dockerCmds {
		if cmd[0] != "container" || cmd[1] != "inspect" {
			t.Fatalf("should only execute container inspect for foreign/wrong-owner pods, ran %v", cmd)
		}
	}

	// Owner-matching demo pod runs logs and rm -f by exact resolved .Id (not container name)
	dockerCmds = nil
	logs, err := r.Logs(ctx, owner, "launchpad-pod-cccccccccccc")
	if err != nil || logs != "hello tick=1" {
		t.Fatalf("Logs owned pod failed: logs=%q err=%v", logs, err)
	}
	if err := r.Stop(ctx, owner, "launchpad-pod-cccccccccccc"); err != nil {
		t.Fatalf("Stop owned pod failed: %v", err)
	}
	if len(dockerCmds) != 4 || dockerCmds[1][0] != "logs" || dockerCmds[1][3] != "cid-right-owner" || dockerCmds[3][0] != "rm" || dockerCmds[3][2] != "cid-right-owner" {
		t.Fatalf("expected logs and rm by resolved container ID, got %+v", dockerCmds)
	}
}

func TestLocalDockerParallelCapSix(t *testing.T) {
	r := NewLocalDocker()
	var mu sync.Mutex
	containers := map[string]string{}

	r.ExecDocker = func(_ context.Context, args ...string) ([]byte, error) {
		mu.Lock()
		defer mu.Unlock()

		switch args[0] {
		case "container":
			cname := args[len(args)-1]
			owner, exists := containers[cname]
			if !exists {
				return []byte("Error: No such container: " + cname), errors.New("exit 1")
			}
			return []byte("cid-" + cname + "\ttrue\tdemo\t" + owner), nil
		case "ps":
			var lines []string
			for k := range containers {
				lines = append(lines, "cid-"+k)
			}
			return []byte(strings.Join(lines, "\n")), nil
		case "run":
			var cname, owner string
			for i := 0; i < len(args)-1; i++ {
				if args[i] == "--name" {
					cname = args[i+1]
				}
				if args[i] == "--label" && strings.HasPrefix(args[i+1], "dev.rahardjo.owner=") {
					owner = strings.TrimPrefix(args[i+1], "dev.rahardjo.owner=")
				}
			}
			containers[cname] = owner
			return []byte("cid-" + cname), nil
		default:
			return nil, fmt.Errorf("unexpected cmd %v", args)
		}
	}

	var okCount, capCount atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			depID := fmt.Sprintf("pod-0000000000%02x", idx)
			_, _, err := r.Start(context.Background(), "usr_0123456789abcdef01234567", depID, "sleep-sandbox")
			if err == nil {
				okCount.Add(1)
			} else if errors.Is(err, ErrRunnerCapacity) {
				capCount.Add(1)
			} else {
				t.Errorf("unexpected Start error: %v", err)
			}
		}(i)
	}
	wg.Wait()
	if okCount.Load() != 6 || capCount.Load() != 4 {
		t.Fatalf("expected 6 succeeded and 4 capacity errors under parallel load, got ok=%d cap=%d", okCount.Load(), capCount.Load())
	}
}

func TestLocalDockerReapExpired(t *testing.T) {
	now := time.Unix(1796800000, 0).UTC()
	r := NewLocalDocker()
	r.Now = func() time.Time { return now }

	var removed []string
	r.ExecDocker = func(_ context.Context, args ...string) ([]byte, error) {
		switch args[0] {
		case "ps":
			return []byte("cid_old\ncid_fresh\n"), nil
		case "container":
			switch args[len(args)-1] {
			case "cid_old":
				return []byte("cid_old\t" + now.Add(-20*time.Minute).Format(time.RFC3339) + "\tdemo"), nil
			case "cid_fresh":
				return []byte("cid_fresh\t" + now.Add(-5*time.Minute).Format(time.RFC3339) + "\tdemo"), nil
			}
		case "rm":
			removed = append(removed, args[len(args)-1])
			return []byte(args[len(args)-1]), nil
		}
		return nil, fmt.Errorf("unexpected cmd %v", args)
	}

	count, err := r.ReapExpired(context.Background(), PodMaxAge)
	if err != nil || count != 1 || len(removed) != 1 || removed[0] != "cid_old" {
		t.Fatalf("expected only cid_old reaped, got count=%d removed=%v err=%v", count, removed, err)
	}
}

func TestRemoteRunnerBreakerRedirectAndErrorMasking(t *testing.T) {
	var now atomic.Int64
	now.Store(time.Unix(1796800000, 0).UnixNano())
	nowFn := func() time.Time { return time.Unix(0, now.Load()) }

	var hits atomic.Int32
	mode := "redirect"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("CF-Access-Client-Id") != "cf-id" || r.Header.Get("CF-Access-Client-Secret") != "cf-sec" {
			t.Errorf("missing CF Access service token headers")
		}
		switch mode {
		case "redirect":
			http.Redirect(w, r, "https://evil.example/steal", http.StatusFound)
		case "530":
			w.WriteHeader(530)
			_, _ = w.Write([]byte("sensitive tunnel origin detail"))
		case "ok":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"logs":"safe-ok"}`))
		}
	}))
	defer ts.Close()

	rr := NewRemote(RemoteConfig{
		BaseURL:              ts.URL,
		Secret:               testRemoteSecret,
		CFAccessClientID:     "cf-id",
		CFAccessClientSecret: "cf-sec",
		Now:                  nowFn,
		HTTPClient:           ts.Client(),
	})

	// 1. Redirect blocked without following and opens breaker
	_, err := rr.Logs(context.Background(), "usr_0123456789abcdef01234567", "launchpad-pod-0123456789ab")
	if !errors.Is(err, ErrRunnerUnavailable) || !rr.IsBreakerOpen() {
		t.Fatalf("expected ErrRunnerUnavailable and open breaker on redirect, got err=%v open=%v", err, rr.IsBreakerOpen())
	}

	// 2. While breaker is open, no HTTP calls are sent
	beforeHits := hits.Load()
	if _, err := rr.Logs(context.Background(), "usr_0123456789abcdef01234567", "launchpad-pod-0123456789ab"); !errors.Is(err, ErrRunnerUnavailable) {
		t.Fatalf("expected ErrRunnerUnavailable while breaker open, got %v", err)
	}
	if hits.Load() != beforeHits {
		t.Fatalf("expected 0 HTTP calls while breaker open, got %d extra", hits.Load()-beforeHits)
	}

	// 3. Advance clock past cooldown; 530 masks body and re-opens breaker
	now.Add(31 * int64(time.Second))
	mode = "530"
	_, err = rr.Logs(context.Background(), "usr_0123456789abcdef01234567", "launchpad-pod-0123456789ab")
	if !errors.Is(err, ErrRunnerUnavailable) || strings.Contains(err.Error(), "sensitive") || !rr.IsBreakerOpen() {
		t.Fatalf("expected masked ErrRunnerUnavailable and re-opened breaker on 530, got err=%v", err)
	}

	// 4. Advance clock past cooldown; healthy 200 closes breaker
	now.Add(31 * int64(time.Second))
	mode = "ok"
	logs, err := rr.Logs(context.Background(), "usr_0123456789abcdef01234567", "launchpad-pod-0123456789ab")
	if err != nil || logs != "safe-ok" || rr.IsBreakerOpen() {
		t.Fatalf("expected recovery on 200 ok, got logs=%q err=%v open=%v", logs, err, rr.IsBreakerOpen())
	}

	adv := ComputeSecurityAdvisor("production", rr.Mode())
	if adv.Score != 100 || adv.OpenIssues != 0 {
		t.Fatalf("expected production remote-docker security advisor to pass 100/100, got %+v", adv)
	}
}

func TestOpusAuditRegressions(t *testing.T) {
	secret := "super-secret-runner-signing-key-32bytes!!"
	path := "/v1/pods"
	body := []byte(`{"depId":"pod-0123456789ab","ownerId":"usr_0123456789abcdef01234567","template":"heartbeat-worker"}`)
	boot := time.Unix(1796800000, 0)
	now := boot
	tsSameSecond := "1796800000"
	nonceSameSecond := "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	req := httptest.NewRequest(http.MethodPost, "https://runner.example.com"+path, nil)
	req.Header.Set(HeaderTimestamp, tsSameSecond)
	req.Header.Set(HeaderNonce, nonceSameSecond)
	req.Header.Set(HeaderSignature, SignPayload(secret, http.MethodPost, path, tsSameSecond, nonceSameSecond, body))
	if code, err := VerifySignedRequest(req, body, secret, boot, now, NewNonceCache(NonceTTL, 10)); err == nil || code != http.StatusUnauthorized {
		t.Fatalf("expected ts == bootTime.Unix() to be rejected with 401, got code=%d err=%v", code, err)
	}

	// Trailing empty owner tab must not be treated as malformed daemon output (no 503), and must fail closed as ErrRunnerNotFound.
	var rmTargets []string
	var psCalls int
	r := NewLocalDocker()
	r.ExecDocker = func(_ context.Context, args ...string) ([]byte, error) {
		switch args[0] {
		case "container":
			cname := args[len(args)-1]
			if cname == "launchpad-pod-aaaaaaaaaaaa" {
				return []byte("cid-no-owner\ttrue\tdemo\t\n"), nil
			}
			return []byte("Error: No such container"), errors.New("exit 1")
		case "ps":
			psCalls++
			if len(args) > 1 && args[1] == "-a" {
				return []byte("launchpad-pod-111111111111\trunning\nlaunchpad-pod-222222222222\texited\n"), nil
			}
			return []byte(""), nil
		case "run":
			return []byte("docker run timeout"), context.DeadlineExceeded
		case "rm":
			rmTargets = append(rmTargets, args[len(args)-1])
			return []byte(args[len(args)-1]), nil
		case "image":
			return []byte(""), errors.New("no such image")
		}
		return nil, fmt.Errorf("unexpected cmd: %v", args)
	}

	if err := r.VerifyImagePresent(context.Background()); err == nil {
		t.Fatal("expected VerifyImagePresent error when image missing")
	}
	if _, err := r.Logs(context.Background(), "usr_0123456789abcdef01234567", "launchpad-pod-aaaaaaaaaaaa"); !errors.Is(err, ErrRunnerNotFound) {
		t.Fatalf("expected ErrRunnerNotFound when owner label empty/trailing tab, got %v", err)
	}
	if err := r.Stop(context.Background(), "", "launchpad-pod-aaaaaaaaaaaa"); !errors.Is(err, ErrRunnerRejected) {
		t.Fatalf("expected ErrRunnerRejected when ownerID empty on Stop, got %v", err)
	}

	// Single docker ps -a call for InspectBatch
	states, err := r.InspectBatch(context.Background(), []string{"launchpad-pod-111111111111", "launchpad-pod-222222222222", "launchpad-pod-333333333333"})
	if err != nil || psCalls != 1 || states["launchpad-pod-111111111111"] != InspectRunning || states["launchpad-pod-222222222222"] != InspectAbsent || states["launchpad-pod-333333333333"] != InspectAbsent {
		t.Fatalf("expected single docker ps -a batch call, got psCalls=%d states=%+v err=%v", psCalls, states, err)
	}

	// H-A: Failed docker run triggers immediate rm -f cleanup
	rmTargets = nil
	if _, _, err := r.Start(context.Background(), "usr_0123456789abcdef01234567", "pod-0123456789ab", "sleep-sandbox"); !errors.Is(err, ErrRunnerUnavailable) {
		t.Fatalf("expected ErrRunnerUnavailable on docker run failure, got %v", err)
	}
	if len(rmTargets) != 1 || rmTargets[0] != "launchpad-pod-0123456789ab" {
		t.Fatalf("expected H-A immediate rm -f cleanup after docker run error, got %v", rmTargets)
	}

	// RemoteRunner treats 401 and 403 as ErrRunnerUnavailable and opens breaker
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(code)
		}))
		rr := NewRemote(RemoteConfig{BaseURL: srv.URL, Secret: testRemoteSecret, HTTPClient: srv.Client()})
		if err := rr.Stop(context.Background(), "usr_0123456789abcdef01234567", "launchpad-pod-0123456789ab"); !errors.Is(err, ErrRunnerUnavailable) || !rr.IsBreakerOpen() {
			srv.Close()
			t.Fatalf("status %d: expected ErrRunnerUnavailable + open breaker, got err=%v open=%v", code, err, rr.IsBreakerOpen())
		}
		srv.Close()
	}
}

func TestLocalDockerStartAppliesSwapAndLogCaps(t *testing.T) {
	r := NewLocalDocker()
	var runArgs []string
	r.ExecDocker = func(_ context.Context, args ...string) ([]byte, error) {
		switch args[0] {
		case "container":
			if runArgs == nil {
				return []byte("Error: No such container"), errors.New("exit 1")
			}
			return []byte("cid-1\ttrue\tdemo\tusr_0123456789abcdef01234567"), nil
		case "ps":
			return nil, nil
		case "run":
			runArgs = append([]string{}, args...)
			return []byte("cid-1"), nil
		}
		return nil, fmt.Errorf("unexpected cmd %v", args)
	}
	if _, _, err := r.Start(context.Background(), "usr_0123456789abcdef01234567", "pod-0123456789ab", "sleep-sandbox"); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	joined := strings.Join(runArgs, " ")
	for _, want := range []string{"--memory=32m", "--memory-swap=32m", "--log-opt max-size=1m", "--log-opt max-file=1", "--read-only", "--network=none", "--cap-drop=ALL"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("docker run args missing %q: %v", want, runArgs)
		}
	}
	imgIdx := -1
	for i, a := range runArgs {
		if a == r.image() {
			imgIdx = i
		}
	}
	if logIdx := strings.Index(joined, "--log-opt"); imgIdx < 0 || logIdx > strings.Index(joined, r.image()) {
		t.Fatalf("docker flags must precede the image: %v", runArgs)
	}
}
