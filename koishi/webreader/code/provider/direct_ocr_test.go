package provider

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/PuerkitoBio/goquery"

	"webreader/ocr"
)

func makePNG(t *testing.T, width, height int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			img.Set(x, y, color.White)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

type fakeOCR struct {
	server *httptest.Server
	mu     sync.Mutex
	langs  []string
}

func newFakeOCR(t *testing.T, text string) *fakeOCR {
	t.Helper()
	fake := &fakeOCR{}
	fake.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ocr/image" {
			t.Errorf("unexpected OCR path %q", r.URL.Path)
		}
		if err := r.ParseMultipartForm(8 << 20); err != nil {
			t.Errorf("parse multipart: %v", err)
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		file, _, err := r.FormFile("file")
		if err != nil {
			t.Errorf("missing file: %v", err)
			http.Error(w, "no file", http.StatusBadRequest)
			return
		}
		file.Close()
		fake.mu.Lock()
		fake.langs = append(fake.langs, r.FormValue("lang"))
		fake.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"text_base64":   base64.StdEncoding.EncodeToString([]byte(text)),
			"ocr_performed": true,
		})
	}))
	t.Cleanup(fake.server.Close)
	return fake
}

func (f *fakeOCR) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.langs)
}

func TestDirectOCRImagesAndLinks(t *testing.T) {
	poster := makePNG(t, 300, 400)
	var referers []string
	var refererMu sync.Mutex
	imageServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refererMu.Lock()
		referers = append(referers, r.Header.Get("Referer"))
		refererMu.Unlock()
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(poster)
	}))
	defer imageServer.Close()

	pageServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<html><head><title>イベント</title></head><body>
<p><img src="%s/a.png" width="300" height="400" alt="ポスター"></p>
<table><tr><td>11/3</td><td>公演 <a href="%s/b.png ">詳細</a></td></tr></table>
<p><img src="%s/icon.png" width="16" height="16" alt="icon"></p>
</body></html>`, imageServer.URL, imageServer.URL, imageServer.URL)
	}))
	defer pageServer.Close()

	fake := newFakeOCR(t, "2026年11月3日 開演 14:00")
	p := NewDirectProviderWithOCR(ocr.NewClient(fake.server.URL), OCRLimits{
		MaxImages:         4,
		MinImageDimension: 200,
		Languages:         "jpn+eng",
	})
	result, err := p.Fetch(context.Background(), FetchOptions{URL: pageServer.URL, Language: "ja", OCR: true})
	if err != nil {
		t.Fatalf("Fetch() error = %v", err)
	}
	if !strings.Contains(result.Content, "**OCR**") || !strings.Contains(result.Content, "開演 14:00") {
		t.Fatalf("OCR text missing from content:\n%s", result.Content)
	}
	if fake.calls() != 2 {
		t.Fatalf("expected two OCR requests (image + link, icon skipped), got %d", fake.calls())
	}
	refererMu.Lock()
	defer refererMu.Unlock()
	for _, referer := range referers {
		if referer != pageServer.URL {
			t.Fatalf("unexpected Referer %q", referer)
		}
	}
	stats, ok := result.Metadata["ocr"].(map[string]interface{})
	if !ok || stats["images"] != 2 || stats["texts"] != 2 {
		t.Fatalf("unexpected OCR metadata: %+v", result.Metadata["ocr"])
	}
}

func TestDirectOCRRequiresConfiguration(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, "<html><body><p>ok</p></body></html>")
	}))
	defer server.Close()

	_, err := NewDirectProvider().Fetch(context.Background(), FetchOptions{URL: server.URL, OCR: true})
	if err == nil || !strings.Contains(err.Error(), "KOCR_URL") {
		t.Fatalf("expected unconfigured OCR error, got %v", err)
	}
}

func TestDirectShiftJISWithoutCharsetDeclaration(t *testing.T) {
	// Shift_JIS body with neither an HTTP charset nor a meta charset.
	body := []byte("<html><head><title>\x8b\x9f\x93\xb9\x89\xef\x8a\xd9</title></head><body><p>\x93\xfa\x96\x7b\x8c\xea\x82\xcc\x95\xb6\x8f\xcd\x82\xc5\x82\xb7\x81\x42\x82\xb1\x82\xea\x82\xcd\x8e\xa9\x93\xae\x89\x9e\x93\x9a\x82\xc5\x82\xb7\x81\x42</p></body></html>")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write(body)
	}))
	defer server.Close()

	result, err := NewDirectProvider().Fetch(context.Background(), FetchOptions{URL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result.Content, "日本語の文章です") {
		t.Fatalf("Shift_JIS fallback failed:\n%s", result.Content)
	}
}

func TestImageSourcePrefersLargestSrcsetEntry(t *testing.T) {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(`<img src="small.jpg" srcset="small.jpg 300w, large.jpg 1200w, medium.jpg 600w">`))
	if err != nil {
		t.Fatal(err)
	}
	if got := imageSource(doc.Find("img").First()); got != "large.jpg" {
		t.Fatalf("imageSource() = %q, want large.jpg", got)
	}

	doc, _ = goquery.NewDocumentFromReader(strings.NewReader(`<img src="plain.png" srcset="plain@2x.png 2x">`))
	if got := imageSource(doc.Find("img").First()); got != "plain@2x.png" {
		t.Fatalf("imageSource() with x descriptor = %q, want plain@2x.png", got)
	}

	doc, _ = goquery.NewDocumentFromReader(strings.NewReader(`<img srcset="only.jpg 800w">`))
	if got := imageSource(doc.Find("img").First()); got != "only.jpg" {
		t.Fatalf("imageSource() without src = %q, want only.jpg", got)
	}

	doc, _ = goquery.NewDocumentFromReader(strings.NewReader(`<img src="plain.png" srcset="other.jpg">`))
	if got := imageSource(doc.Find("img").First()); got != "plain.png" {
		t.Fatalf("imageSource() with descriptor-less srcset = %q, want plain.png", got)
	}
}

func TestDirectOCRResolvesRelativeSrcset(t *testing.T) {
	var mu sync.Mutex
	var requested []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/page":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, `<html><body><img src="/small.png" srcset="/small.png 300w, /large.png 1200w" width="300" height="400" alt="poster"></body></html>`)
		case "/small.png", "/large.png":
			mu.Lock()
			requested = append(requested, r.URL.Path)
			mu.Unlock()
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(makePNG(t, 300, 400))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	fake := newFakeOCR(t, "ポスター本文")
	p := NewDirectProviderWithOCR(ocr.NewClient(fake.server.URL), OCRLimits{
		MaxImages:         4,
		MinImageDimension: 200,
		Languages:         "jpn+eng",
	})
	result, err := p.Fetch(context.Background(), FetchOptions{URL: server.URL + "/page", OCR: true})
	if err != nil {
		t.Fatalf("Fetch() error = %v", err)
	}
	if !strings.Contains(result.Content, "ポスター本文") {
		t.Fatalf("OCR text missing from content:\n%s", result.Content)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requested) != 1 || requested[0] != "/large.png" {
		t.Fatalf("expected only /large.png to be fetched, got %v", requested)
	}
}

func TestDirectOCRRefererUsesDocumentURLWithBase(t *testing.T) {
	var mu sync.Mutex
	var gotReferer, gotPath string
	imageServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotReferer = r.Header.Get("Referer")
		gotPath = r.URL.Path
		mu.Unlock()
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(makePNG(t, 300, 400))
	}))
	defer imageServer.Close()

	pageServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<html><head><base href="%s/sub/"></head><body><img src="poster.png" width="300" height="400"></body></html>`, imageServer.URL)
	}))
	defer pageServer.Close()

	fake := newFakeOCR(t, "text")
	p := NewDirectProviderWithOCR(ocr.NewClient(fake.server.URL), OCRLimits{
		MaxImages:         1,
		MinImageDimension: 200,
		Languages:         "eng",
	})
	if _, err := p.Fetch(context.Background(), FetchOptions{URL: pageServer.URL, OCR: true}); err != nil {
		t.Fatalf("Fetch() error = %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if gotPath != "/sub/poster.png" {
		t.Fatalf("image path = %q, want /sub/poster.png", gotPath)
	}
	if gotReferer != pageServer.URL {
		t.Fatalf("Referer = %q, want document URL %q", gotReferer, pageServer.URL)
	}
}

func TestDirectImageURLOCR(t *testing.T) {
	poster := makePNG(t, 300, 400)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(poster)
	}))
	defer server.Close()

	fake := newFakeOCR(t, "ポスター本文")
	p := NewDirectProviderWithOCR(ocr.NewClient(fake.server.URL), OCRLimits{
		MaxImages:         1,
		MinImageDimension: 200,
		Languages:         "jpn+eng",
	})
	result, err := p.Fetch(context.Background(), FetchOptions{URL: server.URL + "/poster.png", OCR: true})
	if err != nil {
		t.Fatalf("Fetch() error = %v", err)
	}
	wantImage := fmt.Sprintf("![poster.png](%s/poster.png)", server.URL)
	if result.Title != "poster.png" {
		t.Fatalf("Title = %q, want poster.png", result.Title)
	}
	if !strings.Contains(result.Content, wantImage) || !strings.Contains(result.Content, "**OCR**") || !strings.Contains(result.Content, "ポスター本文") {
		t.Fatalf("unexpected content:\n%s", result.Content)
	}
	stats, ok := result.Metadata["ocr"].(map[string]interface{})
	if !ok || stats["images"] != 1 || stats["texts"] != 1 {
		t.Fatalf("unexpected OCR metadata: %+v", result.Metadata["ocr"])
	}
	if fake.calls() != 1 {
		t.Fatalf("expected one OCR request, got %d", fake.calls())
	}
}

func TestDirectImageURLWithoutOCR(t *testing.T) {
	poster := makePNG(t, 300, 400)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(poster)
	}))
	defer server.Close()

	fake := newFakeOCR(t, "not used")
	p := NewDirectProviderWithOCR(ocr.NewClient(fake.server.URL), OCRLimits{MaxImages: 1, Languages: "jpn+eng"})
	result, err := p.Fetch(context.Background(), FetchOptions{URL: server.URL + "/poster.png"})
	if err != nil {
		t.Fatalf("Fetch() error = %v", err)
	}
	want := fmt.Sprintf("![poster.png](%s/poster.png)", server.URL)
	if result.Content != want {
		t.Fatalf("Content = %q, want %q", result.Content, want)
	}
	if _, ok := result.Metadata["ocr"]; ok {
		t.Fatalf("unexpected OCR metadata without ocr=on: %+v", result.Metadata["ocr"])
	}
	if fake.calls() != 0 {
		t.Fatalf("expected no OCR request, got %d", fake.calls())
	}
}

func TestDirectImageURLRemoveMediaKeepsOCRText(t *testing.T) {
	poster := makePNG(t, 300, 400)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(poster)
	}))
	defer server.Close()

	fake := newFakeOCR(t, "ポスター本文")
	p := NewDirectProviderWithOCR(ocr.NewClient(fake.server.URL), OCRLimits{MaxImages: 1, Languages: "jpn+eng"})
	result, err := p.Fetch(context.Background(), FetchOptions{URL: server.URL + "/poster.png", OCR: true, RemoveMedia: true})
	if err != nil {
		t.Fatalf("Fetch() error = %v", err)
	}
	if strings.Contains(result.Content, "![") {
		t.Fatalf("image link was not removed:\n%s", result.Content)
	}
	if !strings.Contains(result.Content, "**OCR**") || !strings.Contains(result.Content, "ポスター本文") {
		t.Fatalf("OCR text missing:\n%s", result.Content)
	}
}

func TestDirectImageURLSkipsGIF(t *testing.T) {
	poster := makePNG(t, 300, 400)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/gif")
		_, _ = w.Write(poster)
	}))
	defer server.Close()

	fake := newFakeOCR(t, "not used")
	p := NewDirectProviderWithOCR(ocr.NewClient(fake.server.URL), OCRLimits{MaxImages: 1, Languages: "jpn+eng"})
	result, err := p.Fetch(context.Background(), FetchOptions{URL: server.URL + "/poster.gif", OCR: true})
	if err != nil {
		t.Fatalf("Fetch() error = %v", err)
	}
	stats, ok := result.Metadata["ocr"].(map[string]interface{})
	if !ok || stats["skipped"] != 1 {
		t.Fatalf("unexpected OCR metadata: %+v", result.Metadata["ocr"])
	}
	if fake.calls() != 0 {
		t.Fatalf("expected no OCR request, got %d", fake.calls())
	}
}

func TestDirectImageURLSniffsOctetStream(t *testing.T) {
	poster := makePNG(t, 300, 400)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(poster)
	}))
	defer server.Close()

	fake := newFakeOCR(t, "ポスター本文")
	p := NewDirectProviderWithOCR(ocr.NewClient(fake.server.URL), OCRLimits{MaxImages: 1, Languages: "jpn+eng"})
	result, err := p.Fetch(context.Background(), FetchOptions{URL: server.URL + "/poster.png", OCR: true})
	if err != nil {
		t.Fatalf("Fetch() error = %v", err)
	}
	if !strings.Contains(result.Content, "ポスター本文") {
		t.Fatalf("OCR text missing:\n%s", result.Content)
	}
	if fake.calls() != 1 {
		t.Fatalf("expected one OCR request, got %d", fake.calls())
	}
}

func TestDirectOCRDoesNotForwardSensitiveHeaders(t *testing.T) {
	var mu sync.Mutex
	var gotAuthorization, gotCookie, gotSecret string
	imageServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotAuthorization = r.Header.Get("Authorization")
		gotCookie = r.Header.Get("Cookie")
		gotSecret = r.Header.Get("X-Secret")
		mu.Unlock()
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(makePNG(t, 300, 400))
	}))
	defer imageServer.Close()

	pageServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<html><body><img src="%s/poster.png" width="300" height="400"></body></html>`, imageServer.URL)
	}))
	defer pageServer.Close()

	fake := newFakeOCR(t, "text")
	p := NewDirectProviderWithOCR(ocr.NewClient(fake.server.URL), OCRLimits{
		MaxImages:         1,
		MinImageDimension: 200,
		Languages:         "eng",
	})
	_, err := p.Fetch(context.Background(), FetchOptions{
		URL: pageServer.URL,
		OCR: true,
		CustomHeaders: map[string]string{
			"Authorization": "Bearer secret",
			"Cookie":        "session=1",
			"X-Secret":      "secret",
		},
	})
	if err != nil {
		t.Fatalf("Fetch() error = %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if gotAuthorization != "" || gotCookie != "" || gotSecret != "" {
		t.Fatalf("sensitive headers leaked to image host: auth=%q cookie=%q secret=%q", gotAuthorization, gotCookie, gotSecret)
	}
}
