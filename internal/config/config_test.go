package config

import "testing"

func TestConfigValidateRemoteRunnerMatrix(t *testing.T) {
	strongSecret := "0123456789abcdef0123456789abcdef_strong"

	base := func() Config {
		return Config{
			Port:          "8080",
			AppEnv:        "production",
			AppOrigin:     "https://launchpad.rahardjo.dev",
			DatabaseURL:   "postgres://u:p@postgres:5432/launchpad?sslmode=disable",
			WebhookSecret: "webhook-secret-distinct-32-bytes!",
			AIRequestCost: 8,
		}
	}

	cases := []struct {
		name    string
		mutate  func(*Config)
		wantErr bool
	}{
		{
			name: "valid production without remote runner",
			mutate: func(c *Config) {
			},
		},
		{
			name: "valid production with remote runner https",
			mutate: func(c *Config) {
				c.RemoteRunnerURL = "https://runner.rahardjo.dev"
				c.RemoteRunnerSecret = strongSecret
			},
		},
		{
			name: "prod local docker forbidden",
			mutate: func(c *Config) {
				c.LocalDocker = true
			},
			wantErr: true,
		},
		{
			name: "prod http remote runner forbidden",
			mutate: func(c *Config) {
				c.RemoteRunnerURL = "http://runner.rahardjo.dev"
				c.RemoteRunnerSecret = strongSecret
			},
			wantErr: true,
		},
		{
			name: "short remote runner secret forbidden",
			mutate: func(c *Config) {
				c.RemoteRunnerURL = "https://runner.rahardjo.dev"
				c.RemoteRunnerSecret = "too-short"
			},
			wantErr: true,
		},
		{
			name: "remote runner secret matching webhook secret forbidden",
			mutate: func(c *Config) {
				c.RemoteRunnerURL = "https://runner.rahardjo.dev"
				c.RemoteRunnerSecret = c.WebhookSecret
			},
			wantErr: true,
		},
		{
			name: "remote runner url plus local docker forbidden",
			mutate: func(c *Config) {
				c.AppEnv = "development"
				c.AppOrigin = "http://127.0.0.1:8080"
				c.LocalDocker = true
				c.RemoteRunnerURL = "http://127.0.0.1:8787"
				c.RemoteRunnerSecret = strongSecret
			},
			wantErr: true,
		},
		{
			name: "remote runner secret without url forbidden",
			mutate: func(c *Config) {
				c.RemoteRunnerSecret = strongSecret
			},
			wantErr: true,
		},
		{
			name: "prod remote runner same host as app origin forbidden",
			mutate: func(c *Config) {
				c.RemoteRunnerURL = "https://launchpad.rahardjo.dev"
				c.RemoteRunnerSecret = strongSecret
			},
			wantErr: true,
		},
		{
			name: "remote runner url with path query or userinfo forbidden",
			mutate: func(c *Config) {
				c.RemoteRunnerURL = "https://user:pass@runner.rahardjo.dev/api?x=1"
				c.RemoteRunnerSecret = strongSecret
			},
			wantErr: true,
		},
		{
			name: "dev non-loopback http remote runner forbidden",
			mutate: func(c *Config) {
				c.AppEnv = "development"
				c.AppOrigin = "http://127.0.0.1:8080"
				c.RemoteRunnerURL = "http://192.168.1.50:8787"
				c.RemoteRunnerSecret = strongSecret
			},
			wantErr: true,
		},
		{
			name: "dev loopback http remote runner allowed",
			mutate: func(c *Config) {
				c.AppEnv = "development"
				c.AppOrigin = "http://127.0.0.1:8080"
				c.RemoteRunnerURL = "http://127.0.0.1:8787"
				c.RemoteRunnerSecret = strongSecret
			},
		},
		{
			name: "prod short webhook secret forbidden",
			mutate: func(c *Config) {
				c.WebhookSecret = "too-short-webhook-secret"
			},
			wantErr: true,
		},
		{
			name: "prod default dev webhook secret forbidden",
			mutate: func(c *Config) {
				c.WebhookSecret = "dev-local-webhook-secret"
			},
			wantErr: true,
		},
		{
			name: "dev short webhook secret allowed",
			mutate: func(c *Config) {
				c.AppEnv = "development"
				c.AppOrigin = "http://127.0.0.1:8080"
				c.WebhookSecret = "dev-local-webhook-secret"
			},
		},
		{
			name: "starter credits within bounds allowed",
			mutate: func(c *Config) {
				c.StarterCredits = 1000
			},
		},
		{
			name: "negative starter credits forbidden",
			mutate: func(c *Config) {
				c.StarterCredits = -1
			},
			wantErr: true,
		},
		{
			name: "starter credits above 1000 forbidden",
			mutate: func(c *Config) {
				c.StarterCredits = 1001
			},
			wantErr: true,
		},
		{
			name: "half configured cf access id without secret forbidden",
			mutate: func(c *Config) {
				c.RemoteRunnerURL = "https://runner.rahardjo.dev"
				c.RemoteRunnerSecret = strongSecret
				c.RemoteRunnerCFAccessID = "only-id-set"
			},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base()
			tc.mutate(&cfg)
			err := cfg.Validate()
			if tc.wantErr && err == nil {
				t.Fatalf("expected Validate() error, got nil")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("expected valid config, got %v", err)
			}
		})
	}
}

func TestAllowedAIModelsUniqueNonEmpty(t *testing.T) {
	c := Config{AIUpstreamModel: "gemini-a", AIUpstreamFallbackModels: []string{"gemini-b", " ", "gemini-a", "gemini-b", "gemini-c"}}
	got := c.AllowedAIModels()
	want := []string{"gemini-a", "gemini-b", "gemini-c"}
	if len(got) != len(want) {
		t.Fatalf("AllowedAIModels() = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("AllowedAIModels() = %v, want %v", got, want)
		}
	}
	if got := (Config{}).AllowedAIModels(); len(got) != 0 {
		t.Fatalf("expected empty allowlist for empty config, got %v", got)
	}
}

func TestLoadStarterCreditsDefaultAndEnv(t *testing.T) {
	t.Setenv("STARTER_CREDITS", "")
	if got := Load().StarterCredits; got != 0 {
		t.Fatalf("expected default STARTER_CREDITS=0, got %d", got)
	}
	t.Setenv("STARTER_CREDITS", "50")
	if got := Load().StarterCredits; got != 50 {
		t.Fatalf("expected STARTER_CREDITS=50, got %d", got)
	}
}
