package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"rahardjo.dev/launchpad/internal/runner"
)

func main() {
	listenAddr := envOr("RUNNERD_LISTEN", "127.0.0.1:8787")
	secret := os.Getenv("REMOTE_RUNNER_SECRET")
	image := envOr("RUNNERD_IMAGE", runner.PinnedSampleImage)

	if err := validateRunnerdConfig(listenAddr, secret, image); err != nil {
		log.Fatalf("runnerd config invalid: %v", err)
	}

	r := runner.NewLocalDocker()
	r.Image = image

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := r.VerifyImagePresent(ctx); err != nil {
		log.Fatalf("runnerd image preflight failed (%s): %v — run: docker pull %s", image, err, image)
	}

	if reaped, err := r.ReapExpired(ctx, runner.PodMaxAge); err != nil {
		log.Printf("runnerd boot reap warning: %v", err)
	} else if reaped > 0 {
		log.Printf("runnerd boot reaped expired pods=%d", reaped)
	}

	reapDone := make(chan struct{})
	go func() {
		defer close(reapDone)
		ticker := time.NewTicker(60 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
				reaped, err := r.ReapExpired(rctx, runner.PodMaxAge)
				cancel()
				if err != nil && ctx.Err() == nil {
					log.Printf("runnerd reaper error: %v", err)
				} else if reaped > 0 {
					log.Printf("runnerd reaped expired pods=%d", reaped)
				}
			}
		}
	}()

	bootTime := time.Now()
	srv := &http.Server{
		Addr:              listenAddr,
		Handler:           NewHandler(r, secret, bootTime, time.Now),
		ReadHeaderTimeout: 2 * time.Second,
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      20 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    8192,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Printf("runnerd listening on %s (image=%s)", listenAddr, image)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		log.Println("runnerd shutting down...")
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		<-reapDone
	case err := <-errCh:
		if err != nil {
			log.Fatalf("runnerd server error: %v", err)
		}
	}
}

func validateRunnerdConfig(listenAddr, secret, image string) error {
	if err := validateListenAddr(listenAddr); err != nil {
		return err
	}
	if len(secret) < 32 {
		return errors.New("REMOTE_RUNNER_SECRET must be at least 32 bytes")
	}
	if strings.TrimSpace(image) == "" || !strings.Contains(image, "@sha256:") {
		return errors.New("RUNNERD_IMAGE must be pinned by @sha256 digest")
	}
	return nil
}

func validateListenAddr(addr string) error {
	host, portStr, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return fmt.Errorf("invalid RUNNERD_LISTEN address: %w", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return errors.New("invalid RUNNERD_LISTEN port")
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return errors.New("RUNNERD_LISTEN must bind strictly to a loopback IP (e.g. 127.0.0.1:8787)")
	}
	return nil
}

// NewHandler constructs the authenticated runnerd HTTP handler with bounded concurrency, strict payload caps, and zero secret logging.
func NewHandler(r *runner.LocalDockerRunner, secret string, bootTime time.Time, now func() time.Time) http.Handler {
	if now == nil {
		now = time.Now
	}
	nonces := runner.NewNonceCache(runner.NonceTTL, runner.MaxNonceEntries)
	inFlight := make(chan struct{}, 16)
	execSem := make(chan struct{}, 4)

	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		select {
		case inFlight <- struct{}{}:
			defer func() { <-inFlight }()
		default:
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}

		if req.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if req.URL.RawQuery != "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		req.Body = http.MaxBytesReader(w, req.Body, runner.MaxRunnerdBodyBytes)
		body, err := io.ReadAll(req.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		if status, err := runner.VerifySignedRequest(req, body, secret, bootTime, now(), nonces); err != nil {
			w.WriteHeader(status)
			return
		}

		select {
		case execSem <- struct{}{}:
			defer func() { <-execSem }()
		case <-req.Context().Done():
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}

		path := req.URL.EscapedPath()
		switch path {
		case "/v1/healthz":
			var empty struct{}
			if !decodeStrictJSON(body, &empty) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			count, err := r.CountDemoContainers(req.Context())
			if err != nil {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			maxPods := r.MaxContainers
			if maxPods <= 0 {
				maxPods = runner.GlobalPodCap
			}
			writeJSON(w, http.StatusOK, runner.HealthResp{
				Status:     "ok",
				Mode:       r.Mode(),
				Containers: count,
				MaxPods:    maxPods,
			})

		case "/v1/pods":
			var in runner.StartPodReq
			if !decodeStrictJSON(body, &in) || !runner.ValidateDepID(in.DepID) || !runner.ValidateOwnerID(in.OwnerID) || !runner.IsAllowedTemplate(in.Template) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			cname, hardening, err := r.Start(req.Context(), in.OwnerID, in.DepID, in.Template)
			if err != nil {
				writeRunnerError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, runner.StartPodResp{
				ContainerName: cname,
				Hardening:     hardening,
			})

		case "/v1/pods/inspect":
			var in runner.InspectPodsReq
			if !decodeStrictJSON(body, &in) || len(in.Names) == 0 || len(in.Names) > runner.MaxInspectBatch {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			for _, name := range in.Names {
				if !runner.ValidateContainerName(name) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
			}
			states, err := r.InspectBatch(req.Context(), in.Names)
			if err != nil {
				writeRunnerError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, runner.InspectPodsResp{States: states})

		case "/v1/pods/logs":
			var in runner.LogsPodReq
			if !decodeStrictJSON(body, &in) || !runner.ValidateContainerName(in.Name) || !runner.ValidateOwnerID(in.OwnerID) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			logsText, err := r.Logs(req.Context(), in.OwnerID, in.Name)
			if err != nil {
				writeRunnerError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, runner.LogsPodResp{Logs: logsText})

		case "/v1/pods/stop":
			var in runner.StopPodReq
			if !decodeStrictJSON(body, &in) || !runner.ValidateContainerName(in.Name) || !runner.ValidateOwnerID(in.OwnerID) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if err := r.Stop(req.Context(), in.OwnerID, in.Name); err != nil {
				writeRunnerError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, runner.StopPodResp{Stopped: true})

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

func decodeStrictJSON(body []byte, dst any) bool {
	if len(bytes.TrimSpace(body)) == 0 {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return false
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeRunnerError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, runner.ErrRunnerCapacity):
		w.WriteHeader(http.StatusTooManyRequests)
	case errors.Is(err, runner.ErrRunnerNotFound):
		w.WriteHeader(http.StatusNotFound)
	case errors.Is(err, runner.ErrRunnerRejected):
		w.WriteHeader(http.StatusBadRequest)
	default:
		w.WriteHeader(http.StatusServiceUnavailable)
	}
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}
