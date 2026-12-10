package config

import (
	"os"
	"testing"
)

func TestLoadConfigSuccess(t *testing.T) {
	_ = os.Setenv("DEFAULT_LANGUAGE", "en")
	defer os.Unsetenv("DEFAULT_LANGUAGE")
	_ = os.Setenv("FIRECRAWL_APIKEY", "test-key")
	defer os.Unsetenv("FIRECRAWL_APIKEY")
	_ = os.Setenv("REDIS_URL", "redis://localhost:6379")
	defer os.Unsetenv("REDIS_URL")
	_ = os.Setenv("REDIS_CACHE_TTL_SECONDS", "60")
	defer os.Unsetenv("REDIS_CACHE_TTL_SECONDS")

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}

	if cfg.DefaultLanguage != "en" {
		t.Errorf("expected default language 'en', got '%s'", cfg.DefaultLanguage)
	}
	if cfg.FirecrawlAPIKey != "test-key" {
		t.Errorf("expected firecrawl api key 'test-key', got '%s'", cfg.FirecrawlAPIKey)
	}
	if cfg.CacheKeyPrefix != "webreader" {
		t.Errorf("expected default cache key prefix 'webreader', got %q", cfg.CacheKeyPrefix)
	}
	if cfg.MaxStaticRequestsPerMinute != 60 || cfg.MaxRenderedRequestsPerMinute != 60 {
		t.Errorf("expected default per-mode RPM limits of 60, got static=%d rendered=%d", cfg.MaxStaticRequestsPerMinute, cfg.MaxRenderedRequestsPerMinute)
	}
}

func TestLoadConfigPerModeRequestLimits(t *testing.T) {
	t.Setenv("DEFAULT_LANGUAGE", "en")
	t.Setenv("FIRECRAWL_APIKEY", "test-key")
	t.Setenv("REDIS_URL", "redis://localhost:6379")
	t.Setenv("REDIS_CACHE_TTL_SECONDS", "60")
	t.Setenv("MAX_STATICDIRECT_REQUESTS_PER_MINUTE", "12")
	t.Setenv("MAX_STATIC_REQUESTS_PER_MINUTE", "10")
	t.Setenv("MAX_RENDERED_REQUESTS_PER_MINUTE", "5")

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
	if cfg.MaxStaticDirectRequestsPerMinute != 12 || cfg.MaxStaticRequestsPerMinute != 10 || cfg.MaxRenderedRequestsPerMinute != 5 {
		t.Fatalf("unexpected per-mode RPM limits: staticdirect=%d static=%d rendered=%d", cfg.MaxStaticDirectRequestsPerMinute, cfg.MaxStaticRequestsPerMinute, cfg.MaxRenderedRequestsPerMinute)
	}
}

func TestLoadConfigStaticDirectRPMFallback(t *testing.T) {
	t.Setenv("DEFAULT_LANGUAGE", "en")
	t.Setenv("FIRECRAWL_APIKEY", "test-key")
	t.Setenv("REDIS_URL", "redis://localhost:6379")
	t.Setenv("REDIS_CACHE_TTL_SECONDS", "60")
	t.Setenv("MAX_DIRECT_REQUESTS_PER_MINUTE", "15")

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
	if cfg.MaxStaticDirectRequestsPerMinute != 15 {
		t.Fatalf("expected fallback staticdirect RPM 15, got: %d", cfg.MaxStaticDirectRequestsPerMinute)
	}
}

func TestLoadConfigCustomCacheKeyPrefix(t *testing.T) {
	t.Setenv("DEFAULT_LANGUAGE", "en")
	t.Setenv("FIRECRAWL_APIKEY", "test-key")
	t.Setenv("REDIS_URL", "redis://localhost:6379")
	t.Setenv("REDIS_CACHE_TTL_SECONDS", "60")
	t.Setenv("CACHE_KEY_PREFIX", "webreader-test")

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
	if cfg.CacheKeyPrefix != "webreader-test" {
		t.Errorf("expected custom cache key prefix, got %q", cfg.CacheKeyPrefix)
	}
}

func TestLoadConfigMissingCacheTTLError(t *testing.T) {
	_ = os.Setenv("DEFAULT_LANGUAGE", "en")
	defer os.Unsetenv("DEFAULT_LANGUAGE")
	_ = os.Setenv("FIRECRAWL_APIKEY", "test-key")
	defer os.Unsetenv("FIRECRAWL_APIKEY")
	_ = os.Setenv("REDIS_URL", "redis://localhost:6379")
	defer os.Unsetenv("REDIS_URL")
	_ = os.Unsetenv("REDIS_CACHE_TTL_SECONDS")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("expected error when REDIS_CACHE_TTL_SECONDS is missing")
	}
}

func TestLoadConfigMissingLanguageError(t *testing.T) {
	_ = os.Unsetenv("DEFAULT_LANGUAGE")
	_ = os.Unsetenv("LANGUAGE")
	_ = os.Setenv("FIRECRAWL_APIKEY", "test-key")
	defer os.Unsetenv("FIRECRAWL_APIKEY")

	cfg, err := LoadConfig()
	if err == nil {
		t.Fatalf("expected error when DEFAULT_LANGUAGE is missing, got cfg: %+v", cfg)
	}
}

func TestLoadConfigMissingFirecrawlKeyError(t *testing.T) {
	_ = os.Setenv("DEFAULT_LANGUAGE", "en")
	defer os.Unsetenv("DEFAULT_LANGUAGE")
	_ = os.Unsetenv("FIRECRAWL_APIKEY")

	cfg, err := LoadConfig()
	if err == nil {
		t.Fatalf("expected error when FIRECRAWL_APIKEY is missing, got cfg: %+v", cfg)
	}
}

func TestLoadConfigArondoOCR(t *testing.T) {
	for k, v := range map[string]string{
		"DEFAULT_LANGUAGE":        "en",
		"FIRECRAWL_APIKEY":        "k",
		"REDIS_URL":               "redis://localhost:6379",
		"REDIS_CACHE_TTL_SECONDS": "60",
		"ARONDO_SERVER":           " http://arondo-prod ",
		"ARONDO_CLIENT_TOKEN":     "tok",
		"ARONDO_OCR_RUNNER_NAME":  "devbox",
	} {
		t.Setenv(k, v)
	}
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ArondoServer != "http://arondo-prod" || cfg.ArondoToken != "tok" || cfg.ArondoRunnerName != "devbox" {
		t.Fatalf("unexpected arondo config: %+v", cfg)
	}
	if cfg.ArondoCLIPath != "arondo-cli" || cfg.ArondoAgent != "auto" {
		t.Fatalf("unexpected arondo defaults: path=%q agent=%q", cfg.ArondoCLIPath, cfg.ArondoAgent)
	}
}
