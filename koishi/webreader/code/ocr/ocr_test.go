package ocr

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRecognizeImage(t *testing.T) {
	var gotLang string
	var gotBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ocr/image" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		if err := r.ParseMultipartForm(4 << 20); err != nil {
			t.Fatalf("parse multipart: %v", err)
		}
		file, _, err := r.FormFile("file")
		if err != nil {
			t.Fatalf("form file: %v", err)
		}
		defer file.Close()
		gotBody, _ = io.ReadAll(file)
		gotLang = r.FormValue("lang")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"text_base64":   base64.StdEncoding.EncodeToString([]byte("ポスター本文")),
			"ocr_performed": true,
		})
	}))
	defer server.Close()

	client := NewClient(server.URL + "/")
	text, err := client.RecognizeImage(context.Background(), []byte("image-bytes"), "poster.jpg", "jpn+eng")
	if err != nil {
		t.Fatalf("RecognizeImage() error = %v", err)
	}
	if text != "ポスター本文" {
		t.Fatalf("text = %q", text)
	}
	if string(gotBody) != "image-bytes" || gotLang != "jpn+eng" {
		t.Fatalf("unexpected upload: body=%q lang=%q", gotBody, gotLang)
	}
}

func TestRecognizeImageErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "tesseract exploded", http.StatusInternalServerError)
	}))
	defer server.Close()

	_, err := NewClient(server.URL).RecognizeImage(context.Background(), []byte("x"), "x.png", "eng")
	if err == nil || !strings.Contains(err.Error(), "500") {
		t.Fatalf("expected HTTP 500 error, got %v", err)
	}

	disabled := NewClient("")
	if disabled.Enabled() {
		t.Fatal("empty client must be disabled")
	}
	if _, err := disabled.RecognizeImage(context.Background(), nil, "x.png", "eng"); err != ErrNotConfigured {
		t.Fatalf("expected ErrNotConfigured, got %v", err)
	}
}
