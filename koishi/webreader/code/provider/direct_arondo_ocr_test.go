package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"webreader/ocr"
)

// writeFakeArondoCLI installs a shell script that behaves like
// `arondo-cli send --output json` and returns its path.
func writeFakeArondoCLI(t *testing.T, replyText string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "arondo-cli")
	script := fmt.Sprintf(`#!/usr/bin/env sh
if [ "$ARONDO_SERVER" != "http://arondo.test" ] || [ "$ARONDO_CLIENT_TOKEN" != "tok" ]; then
  echo "bad credentials" >&2
  exit 2
fi
attach=""
while [ $# -gt 0 ]; do
  if [ "$1" = "--attach" ]; then attach="$2"; fi
  shift
done
[ -s "$attach" ] || { echo "attachment missing" >&2; exit 3; }
printf '{"sessionId":"s1","status":"done","rawOutput":"<ocr_text>%s</ocr_text>\\nprogress"}'
`, replyText)
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func newArondoTestProvider(t *testing.T, replyText string) *DirectProvider {
	t.Helper()
	client := ocr.NewArondoClient(ocr.ArondoConfig{
		Binary:      writeFakeArondoCLI(t, replyText),
		Server:      "http://arondo.test",
		ClientToken: "tok",
	})
	if !client.Enabled() {
		t.Fatal("fake arondo client must be enabled")
	}
	return NewDirectProviderWithOCR(nil, OCRLimits{MaxImages: 4}).WithArondoOCR(client)
}

func TestDirectArondoOCRImageURL(t *testing.T) {
	poster := makePNG(t, 300, 400)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(poster)
	}))
	defer server.Close()

	p := newArondoTestProvider(t, "LLM本文")
	result, err := p.Fetch(context.Background(), FetchOptions{URL: server.URL + "/poster.png", OCR: true, OCREngine: OCREngineArondo})
	if err != nil {
		t.Fatalf("Fetch() error = %v", err)
	}
	if !strings.Contains(result.Content, "**OCR**") || !strings.Contains(result.Content, "LLM本文") {
		t.Fatalf("OCR text missing:\n%s", result.Content)
	}
	stats, ok := result.Metadata["ocr"].(map[string]interface{})
	if !ok || stats["texts"] != 1 {
		t.Fatalf("unexpected OCR metadata: %+v", result.Metadata["ocr"])
	}
}

func TestDirectArondoOCRPageImages(t *testing.T) {
	poster := makePNG(t, 300, 400)
	imageServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(poster)
	}))
	defer imageServer.Close()
	pageServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<html><body><p><img src="%s/a.png" width="300" height="400"></p></body></html>`, imageServer.URL)
	}))
	defer pageServer.Close()

	p := newArondoTestProvider(t, "ポスター本文")
	result, err := p.Fetch(context.Background(), FetchOptions{URL: pageServer.URL, OCR: true, OCREngine: OCREngineArondo})
	if err != nil {
		t.Fatalf("Fetch() error = %v", err)
	}
	if !strings.Contains(result.Content, "ポスター本文") {
		t.Fatalf("OCR text missing:\n%s", result.Content)
	}
}

func TestDirectArondoOCRRequiresConfiguration(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, "<html><body><p>ok</p></body></html>")
	}))
	defer server.Close()

	_, err := NewDirectProvider().Fetch(context.Background(), FetchOptions{URL: server.URL, OCR: true, OCREngine: OCREngineArondo})
	if err == nil || !strings.Contains(err.Error(), "arondo") {
		t.Fatalf("expected unconfigured arondo OCR error, got %v", err)
	}
	_, err = NewDirectProvider().Fetch(context.Background(), FetchOptions{URL: server.URL, OCR: true, OCREngine: "bogus"})
	if err == nil || !strings.Contains(err.Error(), "unknown OCR engine") {
		t.Fatalf("expected unknown engine error, got %v", err)
	}
}
