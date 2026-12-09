package runner

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	SignaturePrefix     = "v1="
	SigningDomain       = "LPR1"
	HeaderTimestamp     = "X-Launchpad-Timestamp"
	HeaderNonce         = "X-Launchpad-Nonce"
	HeaderSignature     = "X-Launchpad-Signature"
	MaxSignedSkew       = 30 * time.Second
	NonceTTL            = 90 * time.Second
	MaxNonceEntries     = 10000
	MaxRunnerdBodyBytes = 4096
	MaxInspectBatch     = 5
	MaxRemoteRespBytes  = 64 * 1024
	GlobalPodCap        = 6
	PodMaxAge           = 15 * time.Minute
	PinnedSampleImage   = "busybox@sha256:a7dbc319b1438115a207e11930dc4bb3e643dcb3ec0bdd694bb36cd8fad289ec"
)

var (
	// Fixed sentinel errors so control-plane responses and ledger metadata never leak raw runnerd errors.
	ErrRunnerUnavailable = errors.New("runner unavailable")
	ErrRunnerRejected    = errors.New("runner rejected request")
	ErrRunnerNotFound    = errors.New("runner container not found")
	ErrRunnerCapacity    = errors.New("runner capacity limit reached")
	ErrUnauthorizedSig   = errors.New("unauthorized runner request")
	ErrNonceStoreFull    = errors.New("runner nonce cache full")
)

var (
	depIDRE         = regexp.MustCompile(`^pod-[0-9a-f]{12}$`)
	ownerIDRE       = regexp.MustCompile(`^usr_[0-9a-f]{24}$`)
	containerNameRE = regexp.MustCompile(`^launchpad-pod-[0-9a-f]{12}$`)
	nonceRE         = regexp.MustCompile(`^[0-9a-f]{32}$`)
	signatureRE     = regexp.MustCompile(`^v1=[0-9a-f]{64}$`)
	digitsRE        = regexp.MustCompile(`^[0-9]{1,12}$`)
)

type InspectState string

const (
	InspectRunning InspectState = "running"
	InspectAbsent  InspectState = "absent"
)

type StartPodReq struct {
	DepID    string `json:"depId"`
	OwnerID  string `json:"ownerId"`
	Template string `json:"template"`
}

type StartPodResp struct {
	ContainerName string          `json:"containerName"`
	Hardening     HardeningReport `json:"hardening"`
}

type InspectPodsReq struct {
	Names []string `json:"names"`
}

type InspectPodsResp struct {
	States map[string]InspectState `json:"states"`
}

type LogsPodReq struct {
	Name    string `json:"name"`
	OwnerID string `json:"ownerId"`
}

type LogsPodResp struct {
	Logs string `json:"logs"`
}

type StopPodReq struct {
	Name    string `json:"name"`
	OwnerID string `json:"ownerId"`
}

type StopPodResp struct {
	Stopped bool `json:"stopped"`
}

type HealthResp struct {
	Status     string `json:"status"`
	Mode       string `json:"mode"`
	Containers int    `json:"containers"`
	MaxPods    int    `json:"maxPods"`
}

// ValidateDepID reports whether depID matches the canonical Launchpad deployment identifier format.
func ValidateDepID(depID string) bool {
	return depIDRE.MatchString(depID)
}

// ValidateOwnerID reports whether ownerID matches the canonical Launchpad user identifier format.
func ValidateOwnerID(ownerID string) bool {
	return ownerIDRE.MatchString(ownerID)
}

// ValidateContainerName reports whether name matches the strict launchpad pod container naming scheme.
func ValidateContainerName(name string) bool {
	return containerNameRE.MatchString(name)
}

// ValidateStartPair verifies that a deployment ID, container name, and owner ID form a valid bound tuple.
func ValidateStartPair(depID, containerName, ownerID string) bool {
	return ValidateDepID(depID) && ValidateOwnerID(ownerID) && containerName == "launchpad-"+depID
}

// CanonicalSigningString builds the domain-separated HMAC input for runnerd wire requests.
func CanonicalSigningString(method, escapedPath, ts, nonce string, body []byte) string {
	sum := sha256.Sum256(body)
	return SigningDomain + "\n" +
		method + "\n" +
		escapedPath + "\n" +
		ts + "\n" +
		nonce + "\n" +
		hex.EncodeToString(sum[:])
}

// SignPayload computes the v1 HMAC-SHA256 header signature for an outgoing runner request.
func SignPayload(secret, method, escapedPath, ts, nonce string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(CanonicalSigningString(method, escapedPath, ts, nonce, body)))
	return SignaturePrefix + hex.EncodeToString(mac.Sum(nil))
}

// NonceCache enforces single-use request nonces within a bounded TTL window.
type NonceCache struct {
	mu         sync.Mutex
	ttl        time.Duration
	maxEntries int
	seen       map[string]int64
}

// NewNonceCache initializes a bounded replay cache with the configured TTL and entry cap.
func NewNonceCache(ttl time.Duration, maxEntries int) *NonceCache {
	if ttl <= 0 {
		ttl = NonceTTL
	}
	if maxEntries <= 0 {
		maxEntries = MaxNonceEntries
	}
	return &NonceCache{
		ttl:        ttl,
		maxEntries: maxEntries,
		seen:       make(map[string]int64, 256),
	}
}

// Insert records a nonce after HMAC verification, reporting duplicates or cache saturation.
func (c *NonceCache) Insert(nonce string, now time.Time) (dup bool, full bool) {
	nowUnix := now.Unix()
	ttlSec := int64(c.ttl.Seconds())
	if ttlSec <= 0 {
		ttlSec = int64(NonceTTL.Seconds())
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	for k, exp := range c.seen {
		if exp <= nowUnix {
			delete(c.seen, k)
		}
	}
	if _, exists := c.seen[nonce]; exists {
		return true, false
	}
	if len(c.seen) >= c.maxEntries {
		return false, true
	}
	c.seen[nonce] = nowUnix + ttlSec
	return false, false
}

// VerifySignedRequest validates timestamp skew, boot floor, HMAC-SHA256, and single-use nonce in strict order.
func VerifySignedRequest(r *http.Request, body []byte, secret string, bootTime, now time.Time, nonces *NonceCache) (int, error) {
	if len(secret) < 32 {
		return http.StatusUnauthorized, ErrUnauthorizedSig
	}

	tsStr := r.Header.Get(HeaderTimestamp)
	nonce := r.Header.Get(HeaderNonce)
	sig := r.Header.Get(HeaderSignature)

	if !digitsRE.MatchString(tsStr) || !nonceRE.MatchString(nonce) || !signatureRE.MatchString(sig) {
		return http.StatusUnauthorized, ErrUnauthorizedSig
	}

	ts, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil {
		return http.StatusUnauthorized, ErrUnauthorizedSig
	}

	nowUnix := now.Unix()
	diff := nowUnix - ts
	if diff < 0 {
		diff = -diff
	}
	if diff > int64(MaxSignedSkew.Seconds()) || ts <= bootTime.Unix() {
		return http.StatusUnauthorized, ErrUnauthorizedSig
	}

	gotHex := strings.TrimPrefix(sig, SignaturePrefix)
	gotMAC, err := hex.DecodeString(gotHex)
	if err != nil {
		return http.StatusUnauthorized, ErrUnauthorizedSig
	}

	wantSig := SignPayload(secret, r.Method, r.URL.EscapedPath(), tsStr, nonce, body)
	wantHex := strings.TrimPrefix(wantSig, SignaturePrefix)
	wantMAC, _ := hex.DecodeString(wantHex)
	if !hmac.Equal(gotMAC, wantMAC) {
		return http.StatusUnauthorized, ErrUnauthorizedSig
	}

	if nonces != nil {
		dup, full := nonces.Insert(nonce, now)
		if dup {
			return http.StatusUnauthorized, ErrUnauthorizedSig
		}
		if full {
			return http.StatusServiceUnavailable, ErrNonceStoreFull
		}
	}

	return http.StatusOK, nil
}
