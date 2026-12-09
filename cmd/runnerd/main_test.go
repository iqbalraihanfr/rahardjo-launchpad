package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"rahardjo.dev/launchpad/internal/runner"
)

const testDaemonSecret = "0123456789abcdef0123456789abcdef_runnerd_test"

func TestRunnerdConfigAndLoopbackGuards(t *testing.T) {
	if err := validateRunnerdConfig("127.0.0.1:8787", testDaemonSecret, runner.PinnedSampleImage); err != nil {
		t.Fatalf("valid loopback config rejected: %v", err)
	}
	if err := validateRunnerdConfig("[::1]:8787", testDaemonSecret, runner.PinnedSampleImage); err != nil {
		t.Fatalf("valid ipv6 loopback config rejected: %v", err)
	}
	for _, badAddr := range []string{"0.0.0.0:8787", ":8787", "localhost:8787", "10.0.0.5:8787", "127.0.0.1:0"} {
		if err := validateRunnerdConfig(badAddr, testDaemonSecret, runner.PinnedSampleImage); err == nil {
			t.Errorf("expected non-loopback/invalid addr %q to be rejected", badAddr)
		}
	}
	if err := validateRunnerdConfig("127.0.0.1:8787", "short-secret", runner.PinnedSampleImage); err == nil {
		t.Fatal("expected short secret to be rejected")
	}
	if err := validateRunnerdConfig("127.0.0.1:8787", testDaemonSecret, "busybox:1.37"); err == nil {
		t.Fatal("expected unpinned image without @sha256 digest to be rejected")
	}
}

func TestRunnerdHandlerAuthRoutesAndGuards(t *testing.T) {
	var mu sync.Mutex
	containers := map[string]string{
		"launchpad-pod-aaaaaaaaaaaa": "other-app\tusr_0123456789abcdef01234567",
		"launchpad-pod-bbbbbbbbbbbb": "demo\tusr_999999999999999999999999",
	}

	r := runner.NewLocalDocker()
	r.ExecDocker = func(_ context.Context, args ...string) ([]byte, error) {
		mu.Lock()
		defer mu.Unlock()
		switch args[0] {
		case "container":
			cname := args[len(args)-1]
			val, ok := containers[cname]
			if !ok {
				return []byte("Error: No such container: " + cname), errors.New("exit 1")
			}
			return []byte("cid-" + cname + "\ttrue\t" + val), nil
		case "ps":
			isAll := len(args) > 1 && args[1] == "-a"
			var lines []string
			for k, v := range containers {
				if strings.HasPrefix(v, "demo\t") {
					if isAll {
						lines = append(lines, k+"\trunning")
					} else {
						lines = append(lines, "cid-"+k)
					}
				}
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
			containers[cname] = "demo\t" + owner
			return []byte("cid-" + cname), nil
		case "logs":
			return []byte("pod-heartbeat tick=7"), nil
		case "rm":
			target := strings.TrimPrefix(args[len(args)-1], "cid-")
			delete(containers, target)
			return []byte(target), nil
		default:
			return nil, fmt.Errorf("unexpected command: %v", args)
		}
	}

	now := time.Unix(1796800000, 0)
	boot := now.Add(-60 * time.Second)
	h := NewHandler(r, testDaemonSecret, boot, func() time.Time { return now })
	srv := httptest.NewServer(h)
	defer srv.Close()

	client := runner.NewRemote(runner.RemoteConfig{
		BaseURL:    srv.URL,
		Secret:     testDaemonSecret,
		Now:        func() time.Time { return now },
		HTTPClient: srv.Client(),
	})

	owner := "usr_0123456789abcdef01234567"

	// Query parameters rejected with 400
	qReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/healthz?foo=bar", bytes.NewReader([]byte(`{}`)))
	qResp, err := srv.Client().Do(qReq)
	if err != nil || qResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on query param, got resp=%v err=%v", qResp, err)
	}
	_ = qResp.Body.Close()

	// Oversized body (>4096 bytes) rejected with 400
	bigBody := bytes.Repeat([]byte("a"), 5000)
	bigReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/pods", bytes.NewReader(bigBody))
	bigResp, err := srv.Client().Do(bigReq)
	if err != nil || bigResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on oversized body, got resp=%v err=%v", bigResp, err)
	}
	_ = bigResp.Body.Close()

	// Bad signature rejected with bare 401
	unauthReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/healthz", bytes.NewReader([]byte(`{}`)))
	unauthReq.Header.Set(runner.HeaderTimestamp, "1796800000")
	unauthReq.Header.Set(runner.HeaderNonce, "00000000000000000000000000000001")
	unauthReq.Header.Set(runner.HeaderSignature, "v1="+strings.Repeat("f", 64))
	unauthResp, err := srv.Client().Do(unauthReq)
	if err != nil || unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on invalid sig, got resp=%v err=%v", unauthResp, err)
	}
	_ = unauthResp.Body.Close()

	// Foreign label & wrong owner return 404 (ErrRunnerNotFound)
	if _, err := client.Logs(context.Background(), owner, "launchpad-pod-aaaaaaaaaaaa"); !errors.Is(err, runner.ErrRunnerNotFound) {
		t.Fatalf("expected ErrRunnerNotFound (404) for foreign label pod, got %v", err)
	}
	if err := client.Stop(context.Background(), owner, "launchpad-pod-bbbbbbbbbbbb"); !errors.Is(err, runner.ErrRunnerNotFound) {
		t.Fatalf("expected ErrRunnerNotFound (404) for wrong owner pod, got %v", err)
	}

	// Health, Start, InspectBatch, Logs, Stop end-to-end
	health, err := client.Health(context.Background())
	if err != nil || health.Status != "ok" || health.Containers != 1 {
		t.Fatalf("unexpected health response: %+v err=%v", health, err)
	}

	cname, _, err := client.Start(context.Background(), owner, "pod-cccccccccccc", "heartbeat-worker")
	if err != nil || cname != "launchpad-pod-cccccccccccc" {
		t.Fatalf("Start failed: cname=%q err=%v", cname, err)
	}
	states, err := client.InspectBatch(context.Background(), []string{cname, "launchpad-pod-aaaaaaaaaaaa", "launchpad-pod-dddddddddddd"})
	if err != nil || states[cname] != runner.InspectRunning || states["launchpad-pod-aaaaaaaaaaaa"] != runner.InspectAbsent || states["launchpad-pod-dddddddddddd"] != runner.InspectAbsent {
		t.Fatalf("unexpected InspectBatch states: %+v err=%v", states, err)
	}
	logs, err := client.Logs(context.Background(), owner, cname)
	if err != nil || logs != "pod-heartbeat tick=7" {
		t.Fatalf("Logs failed: %q err=%v", logs, err)
	}
	if err := client.Stop(context.Background(), owner, cname); err != nil {
		t.Fatalf("Stop failed: %v", err)
	}

	// Cap 6 under concurrent Starts via runnerd handler (launchpad-pod-bbbbbbbbbbbb already occupies 1 demo slot)
	var okCount, capCount atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			depID := fmt.Sprintf("pod-1000000000%02x", idx)
			_, _, err := client.Start(context.Background(), owner, depID, "sleep-sandbox")
			if err == nil {
				okCount.Add(1)
			} else if errors.Is(err, runner.ErrRunnerCapacity) {
				capCount.Add(1)
			} else {
				t.Errorf("unexpected error under concurrent Starts: %v", err)
			}
		}(i)
	}
	wg.Wait()
	if okCount.Load() != 5 || capCount.Load() != 3 {
		t.Fatalf("expected 5 new + 1 existing = 6 cap and 3 rejected, got ok=%d cap=%d", okCount.Load(), capCount.Load())
	}
}
