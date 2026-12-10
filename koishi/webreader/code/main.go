package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"webreader/cache"
	"webreader/config"
	"webreader/handler"
	"webreader/ocr"
	"webreader/pool"
	"webreader/provider"
)

func main() {
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	log.Println("[INFO] Starting webreader service...")

	cfg, err := config.LoadConfig()
	if err != nil {
		log.Fatalf("[FATAL] Configuration error: %v", err)
	}
	log.Printf("[INFO] Config loaded: port=%s, default_language=%s, timeout=%ds (max %ds), concurrency=%d, static_rpm_limit=%d, rendered_rpm_limit=%d, staticdirect_rpm_limit=%d, cache_ttl=%ds, cache_key_prefix=%s",
		cfg.Port, cfg.DefaultLanguage, cfg.DefaultTimeoutSecs, cfg.MaxTimeoutSecs, cfg.MaxConcurrentRequests, cfg.MaxStaticRequestsPerMinute, cfg.MaxRenderedRequestsPerMinute, cfg.MaxStaticDirectRequestsPerMinute, cfg.RedisCacheTTLSecs, cfg.CacheKeyPrefix)

	registry := provider.NewRegistry("jina")

	// Register providers
	var ocrClient *ocr.Client
	if cfg.KOCRURL != "" {
		ocrClient = ocr.NewClient(cfg.KOCRURL)
		log.Printf("[INFO] Image OCR enabled via %s (languages=%s, max_images=%d)",
			cfg.KOCRURL, cfg.OCRLanguages, cfg.OCRMaxImages)
	}
	arondoClient := ocr.NewArondoClient(ocr.ArondoConfig{
		Binary:      cfg.ArondoCLIPath,
		Server:      cfg.ArondoServer,
		ClientToken: cfg.ArondoToken,
		RunnerID:    cfg.ArondoRunnerID,
		RunnerName:  cfg.ArondoRunnerName,
		Agent:       cfg.ArondoAgent,
	})
	cfg.ArondoOCREnabled = arondoClient.Enabled()
	if cfg.ArondoOCREnabled {
		log.Printf("[INFO] Arondo LLM OCR enabled via %s (agent=%s, runner_id=%q, runner_name=%q)",
			cfg.ArondoServer, cfg.ArondoAgent, cfg.ArondoRunnerID, cfg.ArondoRunnerName)
	} else if cfg.ArondoServer != "" || cfg.ArondoToken != "" {
		log.Printf("[WARN] Arondo LLM OCR disabled: need ARONDO_SERVER, ARONDO_CLIENT_TOKEN and %q in PATH", cfg.ArondoCLIPath)
	}
	registry.Register(provider.NewDirectProviderWithOCR(ocrClient, provider.OCRLimits{
		MaxImages:         cfg.OCRMaxImages,
		MinImageDimension: cfg.OCRMinImageDimension,
		MaxImageBytes:     int64(cfg.OCRMaxImageBytes),
		Languages:         cfg.OCRLanguages,
	}).WithArondoOCR(arondoClient))
	jinaProvider := provider.NewJinaProvider(cfg.JinaAPIKey)
	registry.Register(jinaProvider)

	firecrawlProvider := provider.NewFirecrawlProvider(cfg.FirecrawlAPIKey)
	registry.Register(firecrawlProvider)

	// Initialize independent worker pools and rate limiters for each fetch mode.
	staticLimiter := pool.NewLimiter(cfg.MaxConcurrentRequests, cfg.MaxStaticRequestsPerMinute)
	renderedLimiter := pool.NewLimiter(cfg.MaxConcurrentRequests, cfg.MaxRenderedRequestsPerMinute)
	cacheStore, err := cache.NewRedisStore(cfg.RedisURL, time.Duration(cfg.RedisCacheTTLSecs)*time.Second)
	if err != nil {
		log.Fatalf("[FATAL] Cache configuration error: %v", err)
	}
	defer cacheStore.Close()

	h := handler.NewHandler(cfg, registry, staticLimiter, renderedLimiter, cacheStore)

	mux := http.NewServeMux()

	// Probes / Health endpoint
	mux.HandleFunc("/health", h.HealthHandler)

	// API endpoints
	mux.HandleFunc("/v1/status", h.StatusHandler)
	mux.HandleFunc("/v1/dashboard", h.DashboardDataHandler)
	mux.HandleFunc("/v1/providers", h.ProvidersHandler)
	mux.HandleFunc("/v1/markdown", h.MarkdownHandler)
	mux.HandleFunc("/dashboard", h.DashboardHandler)

	// Top-level root redirects / helps
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"service":"webreader","version":"1.0.0","status":"running","docs":"POST /v1/markdown with JSON body {\"url\": \"...\"}"}`)
	})

	server := &http.Server{
		Addr:         ":" + cfg.Port,
		Handler:      loggingMiddleware(mux),
		ReadTimeout:  15 * time.Second,
		WriteTimeout: time.Duration(cfg.MaxTimeoutSecs+10) * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	// Server run context for graceful shutdown
	serverCtx, serverStopCtx := context.WithCancel(context.Background())

	// Listen for syscall signals for process to interrupt/quit
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM, syscall.SIGQUIT)
	go func() {
		<-sig

		// Shutdown signal with grace period of 30 seconds
		shutdownCtx, cancel := context.WithTimeout(serverCtx, 30*time.Second)
		defer cancel()

		go func() {
			<-shutdownCtx.Done()
			if shutdownCtx.Err() == context.DeadlineExceeded {
				log.Fatal("[FATAL] Graceful shutdown timed out.. forcing exit.")
			}
		}()

		log.Println("[INFO] Shutting down webreader HTTP server...")
		err := server.Shutdown(shutdownCtx)
		if err != nil {
			log.Fatalf("[ERROR] Server shutdown error: %v", err)
		}
		serverStopCtx()
	}()

	log.Printf("[INFO] webreader is listening on :%s", cfg.Port)
	err = server.ListenAndServe()
	if err != nil && err != http.ErrServerClosed {
		log.Fatalf("[FATAL] ListenAndServe error: %v", err)
	}

	// Wait for server context to be stopped
	<-serverCtx.Done()
	log.Println("[INFO] Server exited successfully.")
}

func loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		if r.URL.Path != "/health" {
			log.Printf("[REQ] %s %s from %s in %s", r.Method, r.URL.RequestURI(), r.RemoteAddr, time.Since(start))
		}
	})
}
