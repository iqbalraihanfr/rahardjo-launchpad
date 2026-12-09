package runner

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	remoteBreakerCooldown = 30 * time.Second
	remoteDefaultTimeout  = 3 * time.Second
	remoteStartTimeout    = 12 * time.Second
	remoteInspectTimeout  = 1500 * time.Millisecond
)

type RemoteConfig struct {
	BaseURL              string
	Secret               string
	CFAccessClientID     string
	CFAccessClientSecret string
	Now                  func() time.Time
	HTTPClient           *http.Client
}

// RemoteRunner calls a hardened runnerd daemon over HMAC-authenticated HTTPS without exposing docker.sock to the control plane.
type RemoteRunner struct {
	baseURL        string
	secret         string
	cfAccessID     string
	cfAccessSecret string
	client         *http.Client
	now            func() time.Time
	downUntilNano  atomic.Int64
}

// NewRemote constructs a fail-closed RemoteRunner client with short timeouts, redirect blocking, and a 30s breaker.
func NewRemote(cfg RemoteConfig) *RemoteRunner {
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	var client *http.Client
	if cfg.HTTPClient != nil {
		c := *cfg.HTTPClient
		if c.CheckRedirect == nil {
			c.CheckRedirect = func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			}
		}
		client = &c
	} else {
		client = &http.Client{
			Timeout: 15 * time.Second,
			Transport: &http.Transport{
				DialContext: (&net.Dialer{Timeout: 2 * time.Second}).DialContext,
			},
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}

	return &RemoteRunner{
		baseURL:        strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/"),
		secret:         cfg.Secret,
		cfAccessID:     strings.TrimSpace(cfg.CFAccessClientID),
		cfAccessSecret: strings.TrimSpace(cfg.CFAccessClientSecret),
		client:         client,
		now:            nowFn,
	}
}

func (r *RemoteRunner) Mode() string { return "remote-docker" }
func (r *RemoteRunner) IsReal() bool { return true }

func (r *RemoteRunner) IsBreakerOpen() bool {
	return r.now().UnixNano() < r.downUntilNano.Load()
}

func (r *RemoteRunner) openBreaker() {
	r.downUntilNano.Store(r.now().Add(remoteBreakerCooldown).UnixNano())
}

func (r *RemoteRunner) Templates() []Template {
	return append([]Template{}, allowlistedTemplates...)
}

func (r *RemoteRunner) Start(ctx context.Context, ownerID, depID, templateID string) (string, HardeningReport, error) {
	if !ValidateDepID(depID) || !ValidateOwnerID(ownerID) || !IsAllowedTemplate(templateID) {
		return "", HardeningReport{}, ErrRunnerRejected
	}
	var resp StartPodResp
	if err := r.post(ctx, "/v1/pods", remoteStartTimeout, false, StartPodReq{
		DepID:    depID,
		OwnerID:  ownerID,
		Template: templateID,
	}, &resp); err != nil {
		return "", HardeningReport{}, err
	}
	if !ValidateStartPair(depID, resp.ContainerName, ownerID) {
		r.openBreaker()
		return "", HardeningReport{}, ErrRunnerUnavailable
	}
	resp.Hardening.Mode = r.Mode()
	return resp.ContainerName, resp.Hardening, nil
}

func (r *RemoteRunner) Inspect(ctx context.Context, containerName string) (bool, error) {
	states, err := r.InspectBatch(ctx, []string{containerName})
	if err != nil {
		return false, err
	}
	return states[containerName] == InspectRunning, nil
}

func (r *RemoteRunner) InspectBatch(ctx context.Context, containerNames []string) (map[string]InspectState, error) {
	if len(containerNames) == 0 {
		return map[string]InspectState{}, nil
	}
	if len(containerNames) > MaxInspectBatch {
		return nil, ErrRunnerRejected
	}
	for _, n := range containerNames {
		if !ValidateContainerName(n) {
			return nil, ErrRunnerRejected
		}
	}

	var resp InspectPodsResp
	if err := r.post(ctx, "/v1/pods/inspect", remoteInspectTimeout, false, InspectPodsReq{Names: containerNames}, &resp); err != nil {
		return nil, err
	}
	out := make(map[string]InspectState, len(containerNames))
	for _, n := range containerNames {
		if resp.States[n] == InspectRunning {
			out[n] = InspectRunning
		} else {
			out[n] = InspectAbsent
		}
	}
	return out, nil
}

func (r *RemoteRunner) Logs(ctx context.Context, ownerID, containerName string) (string, error) {
	if !ValidateOwnerID(ownerID) || !ValidateContainerName(containerName) {
		return "", ErrRunnerRejected
	}
	var resp LogsPodResp
	if err := r.post(ctx, "/v1/pods/logs", remoteDefaultTimeout, false, LogsPodReq{
		Name:    containerName,
		OwnerID: ownerID,
	}, &resp); err != nil {
		return "", err
	}
	return resp.Logs, nil
}

func (r *RemoteRunner) Stop(ctx context.Context, ownerID, containerName string) error {
	return r.stopWithPolicy(ctx, ownerID, containerName, false)
}

// StopBypassBreaker sends a best-effort stop request even when the circuit breaker just opened after a failed Start.
func (r *RemoteRunner) StopBypassBreaker(ctx context.Context, ownerID, containerName string) error {
	return r.stopWithPolicy(ctx, ownerID, containerName, true)
}

func (r *RemoteRunner) stopWithPolicy(ctx context.Context, ownerID, containerName string, bypassBreaker bool) error {
	if !ValidateOwnerID(ownerID) || !ValidateContainerName(containerName) {
		return ErrRunnerRejected
	}
	var resp StopPodResp
	return r.post(ctx, "/v1/pods/stop", remoteDefaultTimeout, bypassBreaker, StopPodReq{
		Name:    containerName,
		OwnerID: ownerID,
	}, &resp)
}

func (r *RemoteRunner) Health(ctx context.Context) (HealthResp, error) {
	var resp HealthResp
	if err := r.post(ctx, "/v1/healthz", remoteDefaultTimeout, false, struct{}{}, &resp); err != nil {
		return HealthResp{}, err
	}
	return resp, nil
}

func (r *RemoteRunner) post(ctx context.Context, path string, reqTimeout time.Duration, bypassBreaker bool, reqBody any, respBody any) error {
	if !bypassBreaker && r.IsBreakerOpen() {
		return ErrRunnerUnavailable
	}

	raw, err := json.Marshal(reqBody)
	if err != nil {
		return ErrRunnerRejected
	}

	nonceBytes := make([]byte, 16)
	if _, err := rand.Read(nonceBytes); err != nil {
		return ErrRunnerUnavailable
	}
	nonce := hex.EncodeToString(nonceBytes)
	ts := strconv.FormatInt(r.now().Unix(), 10)
	sig := SignPayload(r.secret, http.MethodPost, path, ts, nonce, raw)

	cctx, cancel := context.WithTimeout(ctx, reqTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(cctx, http.MethodPost, r.baseURL+path, bytes.NewReader(raw))
	if err != nil {
		return ErrRunnerRejected
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(HeaderTimestamp, ts)
	req.Header.Set(HeaderNonce, nonce)
	req.Header.Set(HeaderSignature, sig)
	if r.cfAccessID != "" && r.cfAccessSecret != "" {
		req.Header.Set("CF-Access-Client-Id", r.cfAccessID)
		req.Header.Set("CF-Access-Client-Secret", r.cfAccessSecret)
	}

	resp, err := r.client.Do(req)
	if err != nil {
		r.openBreaker()
		return ErrRunnerUnavailable
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxRemoteRespBytes+1))
	if err != nil || len(body) > MaxRemoteRespBytes {
		r.openBreaker()
		return ErrRunnerUnavailable
	}

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		r.openBreaker()
		return ErrRunnerUnavailable
	}
	if resp.StatusCode == 530 || resp.StatusCode >= 500 || resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		r.openBreaker()
		return ErrRunnerUnavailable
	}

	if !bypassBreaker {
		r.downUntilNano.Store(0)
	}

	switch resp.StatusCode {
	case http.StatusOK:
		if respBody != nil {
			if err := json.Unmarshal(body, respBody); err != nil {
				r.openBreaker()
				return ErrRunnerUnavailable
			}
		}
		return nil
	case http.StatusTooManyRequests:
		return ErrRunnerCapacity
	case http.StatusNotFound:
		return ErrRunnerNotFound
	default:
		return ErrRunnerRejected
	}
}
