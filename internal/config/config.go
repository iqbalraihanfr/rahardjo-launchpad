package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
)

// Config holds runtime configuration and safety boundaries for Rahardjo Launchpad.
type Config struct {
	Port                        string
	AppEnv                      string
	AppOrigin                   string
	DatabaseURL                 string
	WebhookSecret               string
	AllowSandboxSimulator       bool
	SumoPodPayBaseURL           string
	SumoPodPayAPIKey            string
	SumoPodPayWebhookSecret     string
	SumoPodMinTopup             int64
	LocalDocker                 bool
	RemoteRunnerURL             string
	RemoteRunnerSecret          string
	RemoteRunnerCFAccessID      string
	RemoteRunnerCFAccessSecret  string
	AIUpstreamURL               string
	AIUpstreamKey               string
	AIUpstreamModel             string
	AIUpstreamFallbackModels    []string
	AIReasoningEffort           string
	PodDeployCost               int64
	AIRequestCost               int64
	DisableRateLimit            bool
	SupabaseURL                 string
	SupabaseAnonKey             string
	StarterCredits              int64
}

// Load reads configuration from process environment variables with safe local defaults.
func Load() Config {
	port := envOr("PORT", "8080")
	appEnv := strings.ToLower(envOr("APP_ENV", "development"))
	defaultOrigin := "http://127.0.0.1:" + port
	origin := strings.TrimRight(envOr("APP_ORIGIN", defaultOrigin), "/")

	return Config{
		Port:                       port,
		AppEnv:                     appEnv,
		AppOrigin:                  origin,
		DatabaseURL:                strings.TrimSpace(os.Getenv("DATABASE_URL")),
		WebhookSecret:              envOr("WEBHOOK_SECRET", "dev-local-webhook-secret"),
		AllowSandboxSimulator:      os.Getenv("ALLOW_SANDBOX_SIMULATOR") == "1",
		SumoPodPayBaseURL:          strings.TrimRight(envOr("SUMOPOD_PAY_BASE_URL", "https://api-pay-sandbox.sumopod.com/api/v1"), "/"),
		SumoPodPayAPIKey:           strings.TrimSpace(os.Getenv("SUMOPOD_PAY_API_KEY")),
		SumoPodPayWebhookSecret:    strings.TrimSpace(os.Getenv("SUMOPOD_PAY_WEBHOOK_SECRET")),
		SumoPodMinTopup:            envInt64("SUMOPOD_MIN_TOPUP", 1000),
		LocalDocker:                os.Getenv("LAUNCHPAD_LOCAL_DOCKER") == "1",
		RemoteRunnerURL:            strings.TrimRight(strings.TrimSpace(os.Getenv("REMOTE_RUNNER_URL")), "/"),
		RemoteRunnerSecret:         strings.TrimSpace(os.Getenv("REMOTE_RUNNER_SECRET")),
		RemoteRunnerCFAccessID:     strings.TrimSpace(os.Getenv("REMOTE_RUNNER_CF_ACCESS_ID")),
		RemoteRunnerCFAccessSecret: strings.TrimSpace(os.Getenv("REMOTE_RUNNER_CF_ACCESS_SECRET")),
		AIUpstreamURL:              strings.TrimRight(strings.TrimSpace(os.Getenv("AI_UPSTREAM_URL")), "/"),
		AIUpstreamKey:              strings.TrimSpace(os.Getenv("AI_UPSTREAM_KEY")),
		AIUpstreamModel:            envOr("AI_UPSTREAM_MODEL", "gpt-4o-mini"),
		AIUpstreamFallbackModels:   envCSV("AI_UPSTREAM_FALLBACK_MODELS"),
		AIReasoningEffort:          strings.TrimSpace(os.Getenv("AI_REASONING_EFFORT")),
		PodDeployCost:              envInt64("POD_DEPLOY_COST", 10),
		AIRequestCost:              envInt64("AI_REQUEST_COST", 8),
		DisableRateLimit:           os.Getenv("DISABLE_RATE_LIMIT") == "1",
		SupabaseURL:                strings.TrimRight(strings.TrimSpace(os.Getenv("SUPABASE_URL")), "/"),
		SupabaseAnonKey:            strings.TrimSpace(os.Getenv("SUPABASE_ANON_KEY")),
		StarterCredits:             envInt64("STARTER_CREDITS", 0),
	}
}

// Validate enforces fail-closed security invariants before the HTTP server starts.
func (c Config) Validate() error {
	if c.IsProduction() && c.LocalDocker {
		return errors.New("LAUNCHPAD_LOCAL_DOCKER=1 is forbidden in production")
	}
	if c.LocalDocker && c.RemoteRunnerURL != "" {
		return errors.New("LAUNCHPAD_LOCAL_DOCKER and REMOTE_RUNNER_URL cannot both be enabled")
	}
	if c.RemoteRunnerSecret != "" && c.RemoteRunnerURL == "" {
		return errors.New("REMOTE_RUNNER_SECRET requires REMOTE_RUNNER_URL")
	}
	if (c.RemoteRunnerCFAccessID == "") != (c.RemoteRunnerCFAccessSecret == "") {
		return errors.New("REMOTE_RUNNER_CF_ACCESS_ID and REMOTE_RUNNER_CF_ACCESS_SECRET must both be set or both empty")
	}
	if strings.TrimSpace(c.DatabaseURL) == "" {
		return errors.New("DATABASE_URL is required")
	}
	u, err := url.Parse(c.AppOrigin)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("invalid APP_ORIGIN: %q", c.AppOrigin)
	}
	if c.RemoteRunnerURL != "" {
		if len(c.RemoteRunnerSecret) < 32 {
			return errors.New("REMOTE_RUNNER_SECRET must be at least 32 bytes")
		}
		if c.WebhookSecret != "" && c.RemoteRunnerSecret == c.WebhookSecret {
			return errors.New("REMOTE_RUNNER_SECRET must differ from WEBHOOK_SECRET")
		}
		ru, err := url.Parse(c.RemoteRunnerURL)
		if err != nil || ru.Host == "" || ru.User != nil || (ru.Path != "" && ru.Path != "/") || ru.RawQuery != "" || ru.Fragment != "" {
			return errors.New("REMOTE_RUNNER_URL must be an origin URL without path, query, fragment, or userinfo")
		}
		if c.IsProduction() {
			if ru.Scheme != "https" {
				return errors.New("REMOTE_RUNNER_URL must use https in production")
			}
			if strings.EqualFold(ru.Hostname(), u.Hostname()) {
				return errors.New("REMOTE_RUNNER_URL host must differ from APP_ORIGIN")
			}
		} else if ru.Scheme != "https" && !(ru.Scheme == "http" && isLoopbackHostname(ru.Hostname())) {
			return errors.New("REMOTE_RUNNER_URL must use https or loopback http in development")
		}
	}
	if c.PodDeployCost < 0 {
		return errors.New("POD_DEPLOY_COST must be >= 0")
	}
	if c.AIRequestCost <= 0 {
		return errors.New("AI_REQUEST_COST must be > 0")
	}
	if c.StarterCredits < 0 || c.StarterCredits > 1000 {
		return errors.New("STARTER_CREDITS must be between 0 and 1000")
	}
	if c.IsProduction() && (len(c.WebhookSecret) < 32 || c.WebhookSecret == "dev-local-webhook-secret") {
		return errors.New("WEBHOOK_SECRET must be a non-default value of at least 32 bytes in production")
	}
	return nil
}

func isLoopbackHostname(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// IsProduction reports whether APP_ENV is production.
func (c Config) IsProduction() bool {
	return strings.EqualFold(c.AppEnv, "production")
}

// IsHTTPS reports whether APP_ORIGIN uses HTTPS.
func (c Config) IsHTTPS() bool {
	return strings.HasPrefix(strings.ToLower(c.AppOrigin), "https://")
}

// CookieName returns __Host-lp_session when served over HTTPS, otherwise lp_session.
func (c Config) CookieName() string {
	if c.IsHTTPS() {
		return "__Host-lp_session"
	}
	return "lp_session"
}

// AllowedHosts returns the allowlisted Host header values for HTTP requests.
func (c Config) AllowedHosts() map[string]bool {
	hosts := map[string]bool{}
	if u, err := url.Parse(c.AppOrigin); err == nil && u.Host != "" {
		hosts[strings.ToLower(u.Host)] = true
	}
	if !c.IsProduction() {
		hosts["127.0.0.1:"+c.Port] = true
		hosts["localhost:"+c.Port] = true
		hosts["127.0.0.1"] = true
		hosts["localhost"] = true
	}
	return hosts
}

// AllowedAIModels returns the unique, non-empty upstream model IDs clients may request.
func (c Config) AllowedAIModels() []string {
	out := make([]string, 0, 1+len(c.AIUpstreamFallbackModels))
	seen := make(map[string]bool, 1+len(c.AIUpstreamFallbackModels))
	for _, m := range append([]string{c.AIUpstreamModel}, c.AIUpstreamFallbackModels...) {
		m = strings.TrimSpace(m)
		if m != "" && !seen[m] {
			seen[m] = true
			out = append(out, m)
		}
	}
	return out
}

// HasSumoPodSandbox reports whether SumoPod Managed Payment Sandbox credentials are configured.
func (c Config) HasSumoPodSandbox() bool {
	return c.SumoPodPayAPIKey != ""
}

// HasLiveAIUpstream reports whether an external OpenAI-compatible AI upstream is configured.
func (c Config) HasLiveAIUpstream() bool {
	return c.AIUpstreamURL != "" && c.AIUpstreamKey != ""
}

// HasSupabaseAuth reports whether Supabase Auth PKCE Google OAuth is configured.
func (c Config) HasSupabaseAuth() bool {
	return c.SupabaseURL != "" && c.SupabaseAnonKey != ""
}

// HasRemoteRunner reports whether an external HMAC-authenticated runnerd worker is configured.
func (c Config) HasRemoteRunner() bool {
	return c.RemoteRunnerURL != "" && len(c.RemoteRunnerSecret) >= 32
}

// EffectiveReasoningEffort returns the configured reasoning effort, defaulting to "low" for Google AI Studio.
func (c Config) EffectiveReasoningEffort() string {
	if strings.TrimSpace(c.AIReasoningEffort) != "" {
		return strings.TrimSpace(c.AIReasoningEffort)
	}
	if strings.Contains(strings.ToLower(c.AIUpstreamURL), "generativelanguage.googleapis.com") {
		return "low"
	}
	return ""
}

// MinTopupAmount returns the minimum allowed top-up in credits/IDR based on the active payment provider.
func (c Config) MinTopupAmount() int64 {
	if c.HasSumoPodSandbox() {
		if c.SumoPodMinTopup > 0 {
			return c.SumoPodMinTopup
		}
		return 1000
	}
	return 10
}

// DefaultTopupAmount returns the default top-up amount suited to the active payment provider.
func (c Config) DefaultTopupAmount() int64 {
	if c.HasSumoPodSandbox() {
		if min := c.MinTopupAmount(); min > 10000 {
			return min
		}
		return 10000
	}
	return 100
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envInt64(key string, fallback int64) int64 {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return fallback
	}
	return n
}

func envCSV(key string) []string {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}
