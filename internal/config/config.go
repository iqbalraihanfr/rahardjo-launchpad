package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
)

// Config holds runtime configuration and safety boundaries for Rahardjo Launchpad.
type Config struct {
	Port                    string
	AppEnv                  string
	AppOrigin               string
	DatabaseURL             string
	WebhookSecret           string
	AllowSandboxSimulator   bool
	SumoPodPayBaseURL       string
	SumoPodPayAPIKey        string
	SumoPodPayWebhookSecret string
	LocalDocker             bool
	AIUpstreamURL           string
	AIUpstreamKey           string
	AIUpstreamModel         string
	PodDeployCost           int64
	AIRequestCost           int64
	DisableRateLimit        bool
}

// Load reads configuration from process environment variables with safe local defaults.
func Load() Config {
	port := envOr("PORT", "8080")
	appEnv := strings.ToLower(envOr("APP_ENV", "development"))
	defaultOrigin := "http://127.0.0.1:" + port
	origin := strings.TrimRight(envOr("APP_ORIGIN", defaultOrigin), "/")

	return Config{
		Port:                    port,
		AppEnv:                  appEnv,
		AppOrigin:               origin,
		DatabaseURL:             strings.TrimSpace(os.Getenv("DATABASE_URL")),
		WebhookSecret:           envOr("WEBHOOK_SECRET", "dev-local-webhook-secret"),
		AllowSandboxSimulator:   os.Getenv("ALLOW_SANDBOX_SIMULATOR") == "1",
		SumoPodPayBaseURL:       strings.TrimRight(envOr("SUMOPOD_PAY_BASE_URL", "https://api-pay-sandbox.sumopod.com/api/v1"), "/"),
		SumoPodPayAPIKey:        strings.TrimSpace(os.Getenv("SUMOPOD_PAY_API_KEY")),
		SumoPodPayWebhookSecret: strings.TrimSpace(os.Getenv("SUMOPOD_PAY_WEBHOOK_SECRET")),
		LocalDocker:             os.Getenv("LAUNCHPAD_LOCAL_DOCKER") == "1",
		AIUpstreamURL:           strings.TrimRight(strings.TrimSpace(os.Getenv("AI_UPSTREAM_URL")), "/"),
		AIUpstreamKey:           strings.TrimSpace(os.Getenv("AI_UPSTREAM_KEY")),
		AIUpstreamModel:         envOr("AI_UPSTREAM_MODEL", "gpt-4o-mini"),
		PodDeployCost:           envInt64("POD_DEPLOY_COST", 10),
		AIRequestCost:           envInt64("AI_REQUEST_COST", 8),
		DisableRateLimit:        os.Getenv("DISABLE_RATE_LIMIT") == "1",
	}
}

// Validate enforces fail-closed security invariants before the HTTP server starts.
func (c Config) Validate() error {
	if c.IsProduction() && c.LocalDocker {
		return errors.New("LAUNCHPAD_LOCAL_DOCKER=1 is forbidden in production")
	}
	if strings.TrimSpace(c.DatabaseURL) == "" {
		return errors.New("DATABASE_URL is required")
	}
	u, err := url.Parse(c.AppOrigin)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("invalid APP_ORIGIN: %q", c.AppOrigin)
	}
	if c.PodDeployCost < 0 {
		return errors.New("POD_DEPLOY_COST must be >= 0")
	}
	if c.AIRequestCost <= 0 {
		return errors.New("AI_REQUEST_COST must be > 0")
	}
	return nil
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

// HasSumoPodSandbox reports whether SumoPod Managed Payment Sandbox credentials are configured.
func (c Config) HasSumoPodSandbox() bool {
	return c.SumoPodPayAPIKey != ""
}

// HasLiveAIUpstream reports whether an external OpenAI-compatible AI upstream is configured.
func (c Config) HasLiveAIUpstream() bool {
	return c.AIUpstreamURL != "" && c.AIUpstreamKey != ""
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
