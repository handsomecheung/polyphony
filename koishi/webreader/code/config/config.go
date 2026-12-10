package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config holds runtime configuration for the webreader service.
type Config struct {
	Port                             string
	DefaultLanguage                  string
	JinaAPIKey                       string
	FirecrawlAPIKey                  string
	RedisURL                         string
	RedisCacheTTLSecs                int
	CacheKeyPrefix                   string
	DefaultTimeoutSecs               int
	MaxTimeoutSecs                   int
	MaxConcurrentRequests            int
	MaxStaticDirectRequestsPerMinute int
	MaxStaticRequestsPerMinute       int
	MaxRenderedRequestsPerMinute     int
	DashboardHistoryLimit            int
	KOCRURL                          string
	OCRMaxImages                     int
	OCRMinImageDimension             int
	OCRMaxImageBytes                 int
	OCRLanguages                     string
	OCRMinTimeoutSecs                int
	// Arondo OCR delegates images to an LLM through arondo-cli.
	ArondoCLIPath    string
	ArondoServer     string
	ArondoToken      string
	ArondoRunnerID   string
	ArondoRunnerName string
	ArondoAgent      string
	// ArondoOCREnabled is set at startup once arondo-cli is verified usable.
	ArondoOCREnabled bool
}

// LoadConfig loads configuration from environment variables with sensible defaults.
// It returns an error if any required configuration is missing.
func LoadConfig() (*Config, error) {
	port := getEnv("PORT", "8080")
	defaultLanguage := getEnv("DEFAULT_LANGUAGE", getEnv("LANGUAGE", ""))
	if strings.TrimSpace(defaultLanguage) == "" {
		return nil, fmt.Errorf("environment variable DEFAULT_LANGUAGE is required")
	}

	jinaAPIKey := getEnv("JINA_API_KEY", "")
	firecrawlAPIKey := getEnv("FIRECRAWL_APIKEY", "")
	if strings.TrimSpace(firecrawlAPIKey) == "" {
		return nil, fmt.Errorf("environment variable FIRECRAWL_APIKEY is required")
	}
	redisURL := getEnv("REDIS_URL", "")
	if strings.TrimSpace(redisURL) == "" {
		return nil, fmt.Errorf("environment variable REDIS_URL is required")
	}
	redisCacheTTLSecs, err := getRequiredPositiveInt("REDIS_CACHE_TTL_SECONDS")
	if err != nil {
		return nil, err
	}
	cacheKeyPrefix := strings.TrimSpace(getEnv("CACHE_KEY_PREFIX", "webreader"))
	if cacheKeyPrefix == "" {
		return nil, fmt.Errorf("environment variable CACHE_KEY_PREFIX must not be empty")
	}

	defaultTimeout := getEnvAsInt("DEFAULT_TIMEOUT_SECONDS", 45)
	maxTimeout := getEnvAsInt("MAX_TIMEOUT_SECONDS", 600)
	maxConcurrent := getEnvAsInt("MAX_CONCURRENT_REQUESTS", 1)
	maxStaticDirectRPM := getEnvAsInt("MAX_STATICDIRECT_REQUESTS_PER_MINUTE", getEnvAsInt("MAX_DIRECT_REQUESTS_PER_MINUTE", 60))
	maxStaticRPM := getEnvAsInt("MAX_STATIC_REQUESTS_PER_MINUTE", 60)
	maxRenderedRPM := getEnvAsInt("MAX_RENDERED_REQUESTS_PER_MINUTE", 60)
	dashboardHistoryLimit := getEnvAsInt("DASHBOARD_HISTORY_LIMIT", 20)
	kocrURL := strings.TrimSpace(getEnv("KOCR_URL", ""))
	ocrMaxImages := getEnvAsInt("OCR_MAX_IMAGES", 8)
	ocrMinImageDimension := getEnvAsInt("OCR_MIN_IMAGE_DIMENSION", 200)
	ocrMaxImageBytes := getEnvAsInt("OCR_MAX_IMAGE_BYTES", 8<<20)
	ocrLanguages := strings.TrimSpace(getEnv("OCR_LANGUAGES", "jpn+eng"))
	ocrMinTimeout := getEnvAsInt("OCR_MIN_TIMEOUT_SECONDS", 400)

	return &Config{
		Port:                             port,
		DefaultLanguage:                  defaultLanguage,
		JinaAPIKey:                       jinaAPIKey,
		FirecrawlAPIKey:                  firecrawlAPIKey,
		RedisURL:                         redisURL,
		RedisCacheTTLSecs:                redisCacheTTLSecs,
		CacheKeyPrefix:                   cacheKeyPrefix,
		DefaultTimeoutSecs:               defaultTimeout,
		MaxTimeoutSecs:                   maxTimeout,
		MaxConcurrentRequests:            maxConcurrent,
		MaxStaticDirectRequestsPerMinute: maxStaticDirectRPM,
		MaxStaticRequestsPerMinute:       maxStaticRPM,
		MaxRenderedRequestsPerMinute:     maxRenderedRPM,
		DashboardHistoryLimit:            dashboardHistoryLimit,
		KOCRURL:                          kocrURL,
		OCRMaxImages:                     ocrMaxImages,
		OCRMinImageDimension:             ocrMinImageDimension,
		OCRMaxImageBytes:                 ocrMaxImageBytes,
		OCRLanguages:                     ocrLanguages,
		OCRMinTimeoutSecs:                ocrMinTimeout,
		ArondoCLIPath:                    strings.TrimSpace(getEnv("ARONDO_CLI_PATH", "arondo-cli")),
		ArondoServer:                     strings.TrimSpace(getEnv("ARONDO_SERVER", "")),
		ArondoToken:                      strings.TrimSpace(getEnv("ARONDO_CLIENT_TOKEN", "")),
		ArondoRunnerID:                   strings.TrimSpace(getEnv("ARONDO_OCR_RUNNER_ID", "")),
		ArondoRunnerName:                 strings.TrimSpace(getEnv("ARONDO_OCR_RUNNER_NAME", "")),
		ArondoAgent:                      strings.TrimSpace(getEnv("ARONDO_OCR_AGENT", "auto")),
	}, nil
}

func getRequiredPositiveInt(key string) (int, error) {
	value := strings.TrimSpace(getEnv(key, ""))
	if value == "" {
		return 0, fmt.Errorf("environment variable %s is required", key)
	}
	parsed, err := strconv.Atoi(value)
	if err != nil || parsed <= 0 {
		return 0, fmt.Errorf("environment variable %s must be a positive integer", key)
	}
	return parsed, nil
}

// GetTimeout returns the effective timeout duration based on request parameter and server bounds.
func (c *Config) GetTimeout(reqTimeoutSeconds int) time.Duration {
	if reqTimeoutSeconds <= 0 {
		return time.Duration(c.DefaultTimeoutSecs) * time.Second
	}
	if reqTimeoutSeconds > c.MaxTimeoutSecs {
		return time.Duration(c.MaxTimeoutSecs) * time.Second
	}
	return time.Duration(reqTimeoutSeconds) * time.Second
}

func getEnv(key, defaultVal string) string {
	if val, ok := os.LookupEnv(key); ok && val != "" {
		return val
	}
	return defaultVal
}

func getEnvAsInt(key string, defaultVal int) int {
	valStr := getEnv(key, "")
	if val, err := strconv.Atoi(valStr); err == nil && val > 0 {
		return val
	}
	return defaultVal
}
