package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"webreader/cache"
	"webreader/config"
	"webreader/pool"
	"webreader/provider"
)

// Handler handles incoming HTTP requests.
type Handler struct {
	cfg             *config.Config
	registry        *provider.Registry
	directLimiter   *pool.Limiter
	staticLimiter   *pool.Limiter
	renderedLimiter *pool.Limiter
	cache           cache.Store
	history         *requestHistory
}

// NewHandler creates a new HTTP handler.
func NewHandler(cfg *config.Config, registry *provider.Registry, staticLimiter, renderedLimiter *pool.Limiter, cacheStore cache.Store) *Handler {
	return &Handler{
		cfg:             cfg,
		registry:        registry,
		directLimiter:   pool.NewLimiter(cfg.MaxConcurrentRequests, cfg.MaxStaticDirectRequestsPerMinute),
		staticLimiter:   staticLimiter,
		renderedLimiter: renderedLimiter,
		cache:           cacheStore,
		history:         newRequestHistory(cfg.DashboardHistoryLimit),
	}
}

// FetchMode specifies how a page should be fetched.
// "static" (default) fetches the raw HTML without JavaScript rendering (via Jina Reader).
// "static.direct" fetches HTML directly from the container and converts it locally.
// "rendered" fetches the page after JavaScript execution (via Firecrawl).
type FetchMode string

const (
	FetchModeStaticDirect FetchMode = "static.direct"
	FetchModeStatic       FetchMode = "static"
	FetchModeRendered     FetchMode = "rendered"
)

// MarkdownRequestBody represents the JSON request payload for POST /v1/markdown.
type MarkdownRequestBody struct {
	URL            string                   `json:"url"`
	Mode           FetchMode                `json:"mode,omitempty"`
	Language       string                   `json:"language,omitempty"`
	RemoveMedia    string                   `json:"remove_media,omitempty"`
	OCR            string                   `json:"ocr,omitempty"`
	TimeoutSeconds int                      `json:"timeout_seconds,omitempty"`
	Cache          string                   `json:"cache,omitempty"`
	CustomHeaders  map[string]string        `json:"custom_headers,omitempty"`
	Actions        []map[string]interface{} `json:"actions,omitempty"`
}

type cacheMode int

const (
	cacheUse cacheMode = iota
	cacheBypass
	cacheOverwrite
	cacheReadOnly
)

// ErrorResponse represents an error response JSON payload.
type ErrorResponse struct {
	Error   string `json:"error"`
	Details string `json:"details,omitempty"`
}

// ProvidersResponse represents the response for GET /v1/providers.
type ProvidersResponse struct {
	Default   string   `json:"default"`
	Providers []string `json:"providers"`
}

// StatusResponse reports separate queue metrics for each fetch mode.
type StatusResponse struct {
	StaticDirect pool.Stats `json:"static.direct"`
	Static       pool.Stats `json:"static"`
	Rendered     pool.Stats `json:"rendered"`
}

// HealthHandler handles health check requests.
func (h *Handler) HealthHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

// ProvidersHandler lists all registered providers.
func (h *Handler) ProvidersHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	defaultName, list := h.registry.ListNames()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(ProvidersResponse{
		Default:   defaultName,
		Providers: list,
	})
}

// MarkdownHandler handles POST requests for /v1/markdown.
func (h *Handler) MarkdownHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		h.writeJSONError(w, http.StatusMethodNotAllowed, "Method Not Allowed", "Only POST method is supported")
		return
	}

	var body MarkdownRequestBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		h.writeJSONError(w, http.StatusBadRequest, "Invalid JSON request body", err.Error())
		return
	}

	body.URL = strings.TrimSpace(body.URL)
	if body.URL == "" {
		h.writeJSONError(w, http.StatusBadRequest, "Field 'url' is required in request body", "")
		return
	}

	language := strings.TrimSpace(body.Language)
	if language == "" {
		language = h.cfg.DefaultLanguage
	}
	removeMedia, err := parseRemoveMediaMode(body.RemoveMedia)
	if err != nil {
		h.writeJSONError(w, http.StatusBadRequest, "Invalid 'remove_media' value", err.Error())
		return
	}
	ocrEngine, err := parseOCRMode(body.OCR)
	if err != nil {
		h.writeJSONError(w, http.StatusBadRequest, "Invalid 'ocr' value", err.Error())
		return
	}

	opts := provider.FetchOptions{
		URL:           body.URL,
		Language:      language,
		RemoveMedia:   removeMedia,
		OCR:           ocrEngine != "",
		OCREngine:     ocrEngine,
		CustomHeaders: body.CustomHeaders,
		Actions:       body.Actions,
	}

	mode := body.Mode
	if mode == "" {
		mode = FetchModeStatic
	}
	providerName, err := modeToProviderName(mode)
	if err != nil {
		h.writeJSONError(w, http.StatusBadRequest, "Invalid 'mode' value", err.Error())
		return
	}
	if mode == FetchModeStaticDirect && len(opts.Actions) > 0 {
		h.writeJSONError(w, http.StatusBadRequest, "Browser actions are not supported in static.direct mode", "")
		return
	}
	if ocrEngine != "" {
		if mode != FetchModeStaticDirect {
			h.writeJSONError(w, http.StatusBadRequest, "'ocr' is only supported in static.direct mode", "")
			return
		}
		switch ocrEngine {
		case provider.OCREngineKOCR:
			if h.cfg.KOCRURL == "" {
				h.writeJSONError(w, http.StatusBadRequest, "'ocr' is not available on this server", "KOCR_URL is not configured")
				return
			}
		case provider.OCREngineArondo:
			if !h.cfg.ArondoOCREnabled {
				h.writeJSONError(w, http.StatusBadRequest, "'ocr' value \"arondo\" is not available on this server", "arondo-cli is not configured (ARONDO_SERVER, ARONDO_CLIENT_TOKEN)")
				return
			}
		}
	}
	if err := validateURL(opts.URL); err != nil {
		h.writeJSONError(w, http.StatusBadRequest, "Invalid 'url' value", err.Error())
		return
	}
	cacheMode, err := parseCacheMode(body.Cache)
	if err != nil {
		h.writeJSONError(w, http.StatusBadRequest, "Invalid 'cache' value", err.Error())
		return
	}

	cacheAllowed := len(body.CustomHeaders) == 0
	cacheKey := cache.Key(h.cfg.CacheKeyPrefix, opts.URL, language, string(mode), opts.RemoveMedia, opts.OCREngine, opts.Actions)
	record := h.history.add(opts.URL, body)
	if cacheAllowed && cacheMode != cacheBypass && cacheMode != cacheOverwrite {
		entry, err := h.cache.Get(r.Context(), cacheKey)
		switch {
		case err == nil:
			setCacheMetadata(entry.Result, true, entry.CachedAt)
			log.Printf("[CACHE] URL=%s Status=HIT", opts.URL)
			h.history.complete(record, true, entry.Result)
			h.respondResult(w, entry.Result)
			return
		case !errors.Is(err, cache.ErrMiss):
			log.Printf("[WARN] cache read failed for %s: %v", opts.URL, err)
		default:
			log.Printf("[CACHE] URL=%s Status=MISS", opts.URL)
		}
	}

	timeoutSeconds := body.TimeoutSeconds
	if ocrEngine != "" && timeoutSeconds < h.cfg.OCRMinTimeoutSecs {
		// Image OCR is CPU heavy; avoid failing on the default page timeout.
		timeoutSeconds = h.cfg.OCRMinTimeoutSecs
	}
	result, err := h.executeFetch(r, mode, providerName, timeoutSeconds, opts, record)
	if err != nil {
		log.Printf("[ERROR] fetch failed for %s: %v", body.URL, err)
		h.history.fail(record, err)
		h.writeJSONError(w, http.StatusBadGateway, "Failed to scrape target URL", err.Error())
		return
	}
	setCacheMetadata(result, false, time.Time{})
	cached := false
	var cachedResult *provider.FetchResult
	if cacheAllowed && (cacheMode == cacheUse || cacheMode == cacheOverwrite) {
		entry := &cache.Entry{Result: result, CachedAt: time.Now().UTC()}
		if err := h.cache.Set(r.Context(), cacheKey, entry); err != nil {
			log.Printf("[WARN] cache write failed for %s: %v", opts.URL, err)
		} else {
			log.Printf("[CACHE] URL=%s Status=STORED", opts.URL)
			cached = true
			cachedResult = result
		}
	}
	h.history.complete(record, cached, cachedResult)

	h.respondResult(w, result)
}

// StatusHandler returns the current worker pool and rate limit metrics.
func (h *Handler) StatusHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(h.status())
}

// DashboardHandler serves the lightweight operational dashboard.
func (h *Handler) DashboardHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(dashboardHTML))
}

// DashboardDataHandler returns dashboard state for the auto-refreshing UI.
func (h *Handler) DashboardDataHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	history, queued := h.history.snapshot()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		Status         StatusResponse  `json:"status"`
		QueuedRequests []RequestRecord `json:"queued_requests"`
		History        []RequestRecord `json:"history"`
	}{
		Status: h.status(), QueuedRequests: queued, History: history,
	})
}

// modeToProviderName maps a client-facing FetchMode to an internal provider name.
// This decouples the API surface from backend implementation details,
// so callers never need to know which backend serves a given mode.
// An empty mode defaults to FetchModeStatic.
func modeToProviderName(mode FetchMode) (string, error) {
	if mode == "" {
		mode = FetchModeStatic
	}
	switch mode {
	case FetchModeStaticDirect:
		return "direct", nil
	case FetchModeStatic:
		return "jina", nil
	case FetchModeRendered:
		return "firecrawl", nil
	default:
		return "", fmt.Errorf("unknown mode %q: valid values are %q, %q and %q", mode, FetchModeStatic, FetchModeRendered, FetchModeStaticDirect)
	}
}

func (h *Handler) status() StatusResponse {
	return StatusResponse{StaticDirect: h.directLimiter.GetStats(), Static: h.staticLimiter.GetStats(), Rendered: h.renderedLimiter.GetStats()}
}

func (h *Handler) limiterForMode(mode FetchMode) (*pool.Limiter, error) {
	switch mode {
	case FetchModeStaticDirect:
		return h.directLimiter, nil
	case FetchModeStatic:
		return h.staticLimiter, nil
	case FetchModeRendered:
		return h.renderedLimiter, nil
	default:
		return nil, fmt.Errorf("unknown fetch mode %q", mode)
	}
}

func (h *Handler) executeFetch(r *http.Request, mode FetchMode, providerName string, timeoutSecs int, opts provider.FetchOptions, record *RequestRecord) (*provider.FetchResult, error) {
	p, err := h.registry.Get(providerName)
	if err != nil {
		return nil, err
	}

	timeout := h.cfg.GetTimeout(timeoutSecs)
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	limiter, err := h.limiterForMode(mode)
	if err != nil {
		return nil, err
	}
	// Acquire a slot from this mode's independent worker pool and rate limiter queue.
	release, err := limiter.Acquire(ctx)
	if err != nil {
		log.Printf("[QUEUE] URL=%s Error acquiring worker slot: %v", opts.URL, err)
		return nil, fmt.Errorf("queue or rate limit error: %w", err)
	}
	defer release()
	h.history.setRunning(record)

	start := time.Now()
	res, err := p.Fetch(ctx, opts)
	duration := time.Since(start)

	if err != nil {
		log.Printf("[FETCH] URL=%s Provider=%s Duration=%s Status=ERROR Error=%v", opts.URL, p.Name(), duration, err)
		return nil, err
	}

	log.Printf("[FETCH] URL=%s Provider=%s Duration=%s Status=OK", opts.URL, p.Name(), duration)
	return res, nil
}

func validateURL(rawURL string) error {
	parsedURL, err := url.ParseRequestURI(rawURL)
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") {
		return fmt.Errorf("invalid URL: must be an absolute http or https URL")
	}
	return nil
}

func parseCacheMode(value string) (cacheMode, error) {
	switch value {
	case "on":
		return cacheUse, nil
	case "off":
		return cacheBypass, nil
	case "refresh":
		return cacheOverwrite, nil
	case "":
		return cacheReadOnly, nil
	default:
		return 0, fmt.Errorf("must be \"on\", \"off\", or \"refresh\"")
	}
}

func parseRemoveMediaMode(value string) (bool, error) {
	switch value {
	case "", "off":
		return false, nil
	case "on":
		return true, nil
	default:
		return false, fmt.Errorf("must be \"on\" or \"off\"")
	}
}

// parseOCRMode maps the request's ocr value to an OCR engine name. An empty
// result means OCR is disabled.
func parseOCRMode(value string) (string, error) {
	switch value {
	case "", "off":
		return "", nil
	case "kocr":
		return provider.OCREngineKOCR, nil
	case "arondo":
		return provider.OCREngineArondo, nil
	default:
		return "", fmt.Errorf("must be \"kocr\", \"arondo\", or \"off\"")
	}
}

func setCacheMetadata(result *provider.FetchResult, cached bool, cachedAt time.Time) {
	if result.Metadata == nil {
		result.Metadata = make(map[string]interface{})
	}
	result.Metadata["cached"] = cached
	if cached {
		result.Metadata["cached_at"] = cachedAt.UTC().Format(time.RFC3339)
		return
	}
	delete(result.Metadata, "cached_at")
}

func (h *Handler) respondResult(w http.ResponseWriter, result *provider.FetchResult) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(result)
}

func (h *Handler) writeJSONError(w http.ResponseWriter, statusCode int, message string, details string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(ErrorResponse{
		Error:   message,
		Details: details,
	})
}
