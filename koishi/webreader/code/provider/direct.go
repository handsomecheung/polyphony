package provider

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	markdown "github.com/JohannesKaufmann/html-to-markdown"
	"github.com/JohannesKaufmann/html-to-markdown/plugin"
	"github.com/PuerkitoBio/goquery"
	"golang.org/x/net/html/charset"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/japanese"

	"webreader/ocr"
)

const (
	maxDirectBodyBytes          = 10 << 20
	defaultOCRMaxImages         = 8
	defaultOCRMinImageDimension = 200
	defaultOCRMaxImageBytes     = 8 << 20
	defaultOCRConcurrency       = 2
	defaultOCRLanguages         = "jpn+eng"
	maxOCRImagePixels           = 60_000_000
)

// OCRLimits controls how many images are OCR-ed and which ones are skipped.
type OCRLimits struct {
	MaxImages         int
	MinImageDimension int
	MaxImageBytes     int64
	Concurrency       int
	Languages         string
}

func (l OCRLimits) withDefaults() OCRLimits {
	if l.MaxImages <= 0 {
		l.MaxImages = defaultOCRMaxImages
	}
	if l.MinImageDimension <= 0 {
		l.MinImageDimension = defaultOCRMinImageDimension
	}
	if l.MaxImageBytes <= 0 {
		l.MaxImageBytes = defaultOCRMaxImageBytes
	}
	if l.Concurrency <= 0 {
		l.Concurrency = defaultOCRConcurrency
	}
	if l.Languages == "" {
		l.Languages = defaultOCRLanguages
	}
	return l
}

// DirectProvider fetches and converts HTML within the service, without a hosted reader.
type DirectProvider struct {
	httpClient   *http.Client
	ocrClient    *ocr.Client
	arondoClient *ocr.ArondoClient
	ocrLimits    OCRLimits
}

// NewDirectProvider creates a provider without image OCR support.
func NewDirectProvider() *DirectProvider {
	return newDirectProvider(nil, OCRLimits{})
}

// NewDirectProviderWithOCR creates a provider that OCRs page images through kocr.
func NewDirectProviderWithOCR(client *ocr.Client, limits OCRLimits) *DirectProvider {
	return newDirectProvider(client, limits)
}

// WithArondoOCR enables the "arondo" OCR engine, which delegates images to an
// LLM agent through arondo-cli. It returns the provider for chaining.
func (d *DirectProvider) WithArondoOCR(client *ocr.ArondoClient) *DirectProvider {
	d.arondoClient = client
	return d
}

// recognizer returns the OCR backend selected by the request options.
func (d *DirectProvider) recognizer(opts FetchOptions) (ocr.Recognizer, error) {
	switch opts.OCREngine {
	case "", OCREngineKOCR:
		if !d.ocrClient.Enabled() {
			return nil, fmt.Errorf("OCR requested but KOCR_URL is not configured")
		}
		return d.ocrClient, nil
	case OCREngineArondo:
		if !d.arondoClient.Enabled() {
			return nil, fmt.Errorf("arondo OCR requested but arondo-cli is not configured (need ARONDO_SERVER, ARONDO_CLIENT_TOKEN and the arondo-cli binary)")
		}
		return d.arondoClient, nil
	default:
		return nil, fmt.Errorf("unknown OCR engine %q", opts.OCREngine)
	}
}

func newDirectProvider(client *ocr.Client, limits OCRLimits) *DirectProvider {
	// Ignore proxy environment variables so this mode uses the container's own route.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &DirectProvider{
		httpClient: &http.Client{Transport: transport},
		ocrClient:  client,
		ocrLimits:  limits.withDefaults(),
	}
}

func (d *DirectProvider) Name() string { return "direct" }

func (d *DirectProvider) Fetch(ctx context.Context, opts FetchOptions) (*FetchResult, error) {
	if len(opts.Actions) > 0 {
		return nil, fmt.Errorf("browser actions are not supported in static.direct mode")
	}
	if opts.OCR {
		if _, err := d.recognizer(opts); err != nil {
			return nil, err
		}
	}
	start := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, opts.URL, nil)
	if err != nil {
		return nil, fmt.Errorf("create direct request: %w", err)
	}
	req.Header.Set("User-Agent", DefaultUserAgent)
	req.Header.Set("Accept", "text/html, application/xhtml+xml, text/plain;q=0.9, image/*;q=0.8")
	if opts.Language != "" {
		req.Header.Set("Accept-Language", opts.Language)
	}
	for k, v := range opts.CustomHeaders {
		req.Header.Set(k, v)
	}
	resp, err := d.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("direct request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("target returned HTTP status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxDirectBodyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read direct response: %w", err)
	}
	if len(body) > maxDirectBodyBytes {
		return nil, fmt.Errorf("direct response exceeds %d bytes", maxDirectBodyBytes)
	}
	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = http.DetectContentType(body)
	}
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return nil, fmt.Errorf("invalid target content type: %w", err)
	}
	if !strings.HasPrefix(mediaType, "image/") {
		// Some CDNs serve images as application/octet-stream; sniff the bytes
		// before rejecting the response.
		if sniffed := http.DetectContentType(body); strings.HasPrefix(sniffed, "image/") {
			mediaType = sniffed
		}
	}
	if strings.HasPrefix(mediaType, "image/") {
		return d.fetchImageURL(ctx, body, contentType, mediaType, resp.Request.URL, resp.StatusCode, opts, start)
	}
	if mediaType != "text/html" && mediaType != "application/xhtml+xml" && mediaType != "text/plain" {
		return nil, fmt.Errorf("unsupported direct content type %q: expected HTML, plain text, or an image", mediaType)
	}
	result := &FetchResult{URL: resp.Request.URL.String(), Provider: d.Name(), StatusCode: resp.StatusCode, Metadata: map[string]interface{}{"content_type": contentType}}
	if mediaType == "text/plain" {
		decoded, err := decodeMarkup(body, contentType)
		if err != nil {
			return nil, err
		}
		result.Content = string(decoded)
	} else {
		decoded, err := decodeMarkup(body, contentType)
		if err != nil {
			return nil, err
		}
		doc, err := goquery.NewDocumentFromReader(bytes.NewReader(decoded))
		if err != nil {
			return nil, fmt.Errorf("parse target HTML: %w", err)
		}
		result.Title = strings.TrimSpace(doc.Find("title").First().Text())
		result.Description, _ = doc.Find(`meta[name="description"]`).First().Attr("content")
		documentURL := resp.Request.URL
		baseURL := documentURL
		if href, ok := doc.Find("base[href]").First().Attr("href"); ok {
			if base, err := url.Parse(strings.TrimSpace(href)); err == nil {
				baseURL = baseURL.ResolveReference(base)
			}
		}
		doc.Find("head, script, style, noscript, template").Remove()
		doc.Find("[href], [src]").Each(func(_ int, s *goquery.Selection) {
			for _, attr := range []string{"href", "src"} {
				if value, ok := s.Attr(attr); ok {
					if ref, err := url.Parse(strings.TrimSpace(value)); err == nil {
						s.SetAttr(attr, baseURL.ResolveReference(ref).String())
					}
				}
			}
		})
		if opts.OCR {
			stats := d.applyOCR(ctx, doc, documentURL, baseURL, opts)
			result.Metadata["ocr"] = stats
		}
		if opts.RemoveMedia {
			doc.Find("img").Each(func(_ int, s *goquery.Selection) {
				alt, _ := s.Attr("alt")
				s.BeforeHtml("<span></span>")
				s.Prev().SetText(alt)
				s.Remove()
			})
			doc.Find("video, audio, iframe, embed, object, picture source, svg").Remove()
		}
		converter := markdown.NewConverter("", true, nil)
		converter.Use(plugin.GitHubFlavored())
		result.Content = converter.Convert(doc.Selection)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	result.Metadata["duration_ms"] = time.Since(start).Milliseconds()
	return result, nil
}

// fetchImageURL returns a Markdown image link and, when OCR is enabled, the
// text recognized in the image. It reuses the already-downloaded bytes instead
// of fetching the image a second time.
func (d *DirectProvider) fetchImageURL(ctx context.Context, data []byte, contentType, mediaType string, finalURL *url.URL, statusCode int, opts FetchOptions, start time.Time) (*FetchResult, error) {
	filename := path.Base(finalURL.Path)
	if filename == "." || filename == "/" || filename == "" {
		filename = "image"
	}

	parts := make([]string, 0, 2)
	if !opts.RemoveMedia {
		alt := strings.ReplaceAll(filename, "]", "\\]")
		parts = append(parts, fmt.Sprintf("![%s](%s)", alt, finalURL.String()))
	}

	metadata := map[string]interface{}{"content_type": contentType}
	if opts.OCR {
		stats := &ocrStats{images: 1}
		ocrStart := time.Now()
		rec, err := d.recognizer(opts)
		if err != nil {
			return nil, err
		}
		text, err := d.recognizeImageData(ctx, rec, data, mediaType, filename, d.ocrLimits.Languages, false)
		switch {
		case errors.Is(err, errOCRSkip):
			stats.skipped++
		case err != nil:
			stats.failed++
			log.Printf("[OCR] image=%s error=%v", finalURL.String(), err)
		case strings.TrimSpace(text) == "":
			stats.empty++
		default:
			stats.succeeded++
			parts = append(parts, "**OCR**\n"+normalizeOCRText(text))
		}
		metadata["ocr"] = stats.metadata(time.Since(ocrStart).Milliseconds())
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	result := &FetchResult{
		URL:        finalURL.String(),
		Title:      filename,
		Content:    strings.Join(parts, "\n\n"),
		Provider:   d.Name(),
		StatusCode: statusCode,
		Metadata:   metadata,
	}
	result.Metadata["duration_ms"] = time.Since(start).Milliseconds()
	return result, nil
}

// decodeMarkup decodes HTML/plain text into UTF-8. When a page declares neither
// an HTTP charset nor a meta charset and is not valid UTF-8, Shift_JIS or
// EUC-JP is used if the decoded result looks like Japanese text.
func decodeMarkup(body []byte, contentType string) ([]byte, error) {
	_, name, certain := charset.DetermineEncoding(body, contentType)
	if !certain && !utf8.Valid(body) && (name == "windows-1252" || name == "iso-8859-1") {
		if decoded, ok := decodeJapanese(body); ok {
			return decoded, nil
		}
	}
	reader, err := charset.NewReader(bytes.NewReader(body), contentType)
	if err != nil {
		return nil, fmt.Errorf("decode direct response: %w", err)
	}
	decoded, err := io.ReadAll(reader)
	if err != nil {
		return nil, fmt.Errorf("decode direct response: %w", err)
	}
	return bytes.TrimPrefix(decoded, []byte("\xef\xbb\xbf")), nil
}

func decodeJapanese(body []byte) ([]byte, bool) {
	var best []byte
	bestKana := 0
	for _, encoding := range []encoding.Encoding{japanese.ShiftJIS, japanese.EUCJP} {
		decoded, err := encoding.NewDecoder().Bytes(body)
		if err != nil {
			continue
		}
		if kana := countKana(decoded); kana > bestKana {
			bestKana = kana
			best = decoded
		}
	}
	if best == nil || bestKana < 5 {
		return nil, false
	}
	nonASCII := 0
	for _, r := range string(best) {
		if r >= 0x80 {
			nonASCII++
		}
	}
	// Japanese prose contains a meaningful share of kana; a mis-decoded
	// Western page yields almost none.
	if nonASCII == 0 || bestKana*10 < nonASCII {
		return nil, false
	}
	return best, true
}

func countKana(data []byte) int {
	kana := 0
	for _, r := range string(data) {
		if (r >= 0x3041 && r <= 0x309F) || (r >= 0x30A1 && r <= 0x30FF) {
			kana++
		}
	}
	return kana
}

type ocrTarget struct {
	url string
	sel *goquery.Selection
}

func (d *DirectProvider) applyOCR(ctx context.Context, doc *goquery.Document, documentURL, baseURL *url.URL, opts FetchOptions) map[string]interface{} {
	targets := collectOCRTargets(doc, baseURL, d.ocrLimits)
	stats := &ocrStats{images: len(targets)}
	if len(targets) == 0 {
		return stats.metadata(0)
	}

	start := time.Now()
	texts := make([]string, len(targets))
	sem := make(chan struct{}, d.ocrLimits.Concurrency)
	var wg sync.WaitGroup
	var mu sync.Mutex

	for i, target := range targets {
		wg.Add(1)
		go func(index int, target ocrTarget) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			text, err := d.recognizeImage(ctx, target, documentURL, opts)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case errors.Is(err, errOCRSkip):
				stats.skipped++
			case err != nil:
				stats.failed++
				log.Printf("[OCR] image=%s error=%v", target.url, err)
			case strings.TrimSpace(text) == "":
				stats.empty++
			default:
				stats.succeeded++
				texts[index] = text
			}
		}(i, target)
	}
	wg.Wait()

	for i, target := range targets {
		if texts[i] != "" {
			insertOCRText(target.sel, texts[i])
		}
	}
	return stats.metadata(time.Since(start).Milliseconds())
}

type ocrStats struct {
	images    int
	succeeded int
	empty     int
	skipped   int
	failed    int
}

func (s *ocrStats) metadata(durationMS int64) map[string]interface{} {
	return map[string]interface{}{
		"images":      s.images,
		"texts":       s.succeeded,
		"empty":       s.empty,
		"skipped":     s.skipped,
		"failed":      s.failed,
		"duration_ms": durationMS,
	}
}

var errOCRSkip = errors.New("image skipped")

func (d *DirectProvider) recognizeImage(ctx context.Context, target ocrTarget, documentURL *url.URL, opts FetchOptions) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.url, nil)
	if err != nil {
		return "", err
	}
	userAgent := getHeaderCaseInsensitive(opts.CustomHeaders, "User-Agent")
	if userAgent == "" {
		userAgent = DefaultUserAgent
	}
	referer := getHeaderCaseInsensitive(opts.CustomHeaders, "Referer")
	if referer == "" && documentURL != nil {
		referer = documentURL.String()
	}
	acceptLanguage := getHeaderCaseInsensitive(opts.CustomHeaders, "Accept-Language")
	if acceptLanguage == "" {
		acceptLanguage = opts.Language
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "image/webp,image/png,image/jpeg,image/*;q=0.8")
	if referer != "" {
		req.Header.Set("Referer", referer)
	}
	if acceptLanguage != "" {
		req.Header.Set("Accept-Language", acceptLanguage)
	}
	// Do not forward other caller-supplied headers (cookies, authorization,
	// etc.) to image hosts, which are often third-party CDNs.

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetch image: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("image returned HTTP status %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, d.ocrLimits.MaxImageBytes+1))
	if err != nil {
		return "", fmt.Errorf("read image: %w", err)
	}
	if int64(len(data)) > d.ocrLimits.MaxImageBytes {
		return "", fmt.Errorf("image exceeds %d bytes", d.ocrLimits.MaxImageBytes)
	}

	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = http.DetectContentType(data)
	}
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil || !strings.HasPrefix(mediaType, "image/") {
		// Some CDNs serve images as application/octet-stream; sniff the bytes
		// before rejecting the response.
		if sniffed, _, sniffErr := mime.ParseMediaType(http.DetectContentType(data)); sniffErr == nil && strings.HasPrefix(sniffed, "image/") {
			mediaType = sniffed
		} else {
			return "", fmt.Errorf("unsupported image content type %q", mediaType)
		}
	}
	filename := path.Base(parseURLPath(target.url))
	if filename == "." || filename == "/" || filename == "" {
		filename = "image"
	}
	rec, err := d.recognizer(opts)
	if err != nil {
		return "", err
	}
	return d.recognizeImageData(ctx, rec, data, mediaType, filename, d.ocrLimits.Languages, true)
}

func (d *DirectProvider) recognizeImageData(ctx context.Context, rec ocr.Recognizer, data []byte, mediaType, filename, lang string, enforceMinDimension bool) (string, error) {
	switch mediaType {
	case "image/svg+xml", "image/gif":
		return "", errOCRSkip
	}
	if int64(len(data)) > d.ocrLimits.MaxImageBytes {
		return "", fmt.Errorf("image exceeds %d bytes", d.ocrLimits.MaxImageBytes)
	}
	if cfg, _, err := image.DecodeConfig(bytes.NewReader(data)); err == nil {
		if enforceMinDimension && maxInt(cfg.Width, cfg.Height) < d.ocrLimits.MinImageDimension {
			return "", errOCRSkip
		}
		if cfg.Width*cfg.Height > maxOCRImagePixels {
			return "", errOCRSkip
		}
	}
	return rec.RecognizeImage(ctx, data, filename, lang)
}

func collectOCRTargets(doc *goquery.Document, baseURL *url.URL, limits OCRLimits) []ocrTarget {
	seen := make(map[string]bool)
	targets := make([]ocrTarget, 0, limits.MaxImages)

	add := func(rawURL string, sel *goquery.Selection) {
		if len(targets) >= limits.MaxImages {
			return
		}
		rawURL = strings.TrimSpace(rawURL)
		if rawURL == "" {
			return
		}
		parsed, err := url.Parse(rawURL)
		if err != nil {
			return
		}
		if baseURL != nil {
			parsed = baseURL.ResolveReference(parsed)
		}
		if parsed.Scheme != "http" && parsed.Scheme != "https" {
			return
		}
		resolved := parsed.String()
		if seen[resolved] {
			return
		}
		seen[resolved] = true
		targets = append(targets, ocrTarget{url: resolved, sel: sel})
	}

	// Visit image links and inline images in document order. Images wrapped by
	// an image link are skipped: the link target is the full-size version and
	// produces the same OCR text.
	doc.Find("a[href], img").Each(func(_ int, s *goquery.Selection) {
		if isPageChrome(s) {
			return
		}
		switch goquery.NodeName(s) {
		case "a":
			href, _ := s.Attr("href")
			if isImageURL(href) {
				add(href, s)
			}
		case "img":
			if parent := s.Parent(); parent.Length() > 0 && goquery.NodeName(parent) == "a" {
				if href, ok := parent.Attr("href"); ok && isImageURL(href) {
					return
				}
			}
			if tooSmallByAttributes(s, limits.MinImageDimension) {
				return
			}
			add(imageSource(s), s)
		}
	})

	return targets
}

// isPageChrome reports whether the element lives in navigation, branding, or
// footer areas whose images are rarely worth OCR-ing.
func isPageChrome(s *goquery.Selection) bool {
	return s.Closest("header, nav, footer, aside").Length() > 0
}

func isImageURL(rawURL string) bool {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	switch strings.ToLower(path.Ext(parsed.Path)) {
	case ".jpg", ".jpeg", ".png", ".webp", ".bmp", ".tif", ".tiff":
		return true
	default:
		return false
	}
}

func imageSource(s *goquery.Selection) string {
	src := strings.TrimSpace(s.AttrOr("src", ""))
	var bestWidthURL string
	bestWidth := 0
	var bestScaleURL string
	bestScale := 0.0
	var fallback string

	for _, candidate := range strings.Split(s.AttrOr("srcset", ""), ",") {
		fields := strings.Fields(strings.TrimSpace(candidate))
		if len(fields) == 0 {
			continue
		}
		candidateURL := fields[0]
		if strings.HasPrefix(strings.ToLower(candidateURL), "data:") {
			continue
		}
		if fallback == "" {
			fallback = candidateURL
		}
		if len(fields) < 2 {
			continue
		}
		descriptor := strings.ToLower(fields[1])
		switch {
		case strings.HasSuffix(descriptor, "w"):
			var width int
			if _, err := fmt.Sscanf(descriptor, "%dw", &width); err == nil && width > bestWidth {
				bestWidth = width
				bestWidthURL = candidateURL
			}
		case strings.HasSuffix(descriptor, "x"):
			var scale float64
			if _, err := fmt.Sscanf(descriptor, "%fx", &scale); err == nil && scale > bestScale {
				bestScale = scale
				bestScaleURL = candidateURL
			}
		}
	}

	if bestWidthURL != "" {
		return bestWidthURL
	}
	if bestScaleURL != "" {
		return bestScaleURL
	}
	if src != "" && !strings.HasPrefix(strings.ToLower(src), "data:") {
		return src
	}
	if fallback != "" {
		return fallback
	}
	return src
}

func tooSmallByAttributes(s *goquery.Selection, minDimension int) bool {
	width, okWidth := attrDimension(s, "width")
	height, okHeight := attrDimension(s, "height")
	if !okWidth || !okHeight {
		return width == 1 || height == 1
	}
	if width >= minDimension || height >= minDimension {
		return false
	}
	// A 1x1 placeholder can still advertise the real image through srcset.
	return !srcsetMayBeLarge(s, minDimension)
}

func srcsetMayBeLarge(s *goquery.Selection, minDimension int) bool {
	for _, candidate := range strings.Split(s.AttrOr("srcset", ""), ",") {
		fields := strings.Fields(strings.TrimSpace(candidate))
		if len(fields) == 0 || strings.HasPrefix(strings.ToLower(fields[0]), "data:") {
			continue
		}
		if len(fields) == 1 {
			return true
		}
		descriptor := strings.ToLower(fields[1])
		if strings.HasSuffix(descriptor, "x") {
			return true
		}
		var width int
		if _, err := fmt.Sscanf(descriptor, "%dw", &width); err == nil && width >= minDimension {
			return true
		}
	}
	return false
}

func attrDimension(s *goquery.Selection, name string) (int, bool) {
	value, ok := s.Attr(name)
	if !ok {
		return 0, false
	}
	var parsed int
	if _, err := fmt.Sscanf(strings.TrimSpace(value), "%d", &parsed); err != nil {
		return 0, false
	}
	return parsed, true
}

func insertOCRText(sel *goquery.Selection, text string) {
	text = normalizeOCRText(text)
	if text == "" {
		return
	}
	block := sel.Closest("p, li, td, th, dd, dt, blockquote, figure, figcaption, div, section, article, h1, h2, h3, h4, h5, h6")
	if block.Length() == 0 {
		block = sel.Parent()
	}
	block = block.First()
	escaped := strings.ReplaceAll(html.EscapeString(text), "\n", "<br>")
	marker := "<strong>OCR</strong><br>" + escaped
	switch goquery.NodeName(block) {
	case "td", "th", "li":
		block.AppendHtml("<br>" + marker)
	default:
		block.AppendHtml("<div>" + marker + "</div>")
	}
}

func normalizeOCRText(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	text = strings.ReplaceAll(text, "\t", " ")
	lines := make([]string, 0, 16)
	blank := 0
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			blank++
			if blank > 1 {
				continue
			}
		} else {
			blank = 0
		}
		lines = append(lines, line)
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func parseURLPath(rawURL string) string {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return parsed.Path
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
