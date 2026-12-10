// Package ocr provides an HTTP client for the kocr image OCR service.
package ocr

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
)

const maxResponseBytes = 8 << 20

// ErrNotConfigured is returned when no kocr endpoint is configured.
var ErrNotConfigured = errors.New("ocr service is not configured")

// Recognizer extracts text from a single image. Both the kocr HTTP client and
// the arondo-cli based LLM client implement it.
type Recognizer interface {
	Enabled() bool
	RecognizeImage(ctx context.Context, data []byte, filename, lang string) (string, error)
}

var (
	_ Recognizer = (*Client)(nil)
	_ Recognizer = (*ArondoClient)(nil)
)

// Client talks to the kocr HTTP API.
type Client struct {
	baseURL    string
	httpClient *http.Client
}

// NewClient creates a client for the kocr base URL (for example "http://kocr").
func NewClient(baseURL string) *Client {
	// Ignore proxy environment variables so in-cluster calls go directly to kocr.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &Client{
		baseURL:    strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		httpClient: &http.Client{Transport: transport},
	}
}

// Enabled reports whether the client has a usable endpoint.
func (c *Client) Enabled() bool {
	return c != nil && c.baseURL != ""
}

type imageResponse struct {
	TextBase64   string `json:"text_base64"`
	OCRPerformed bool   `json:"ocr_performed"`
}

// RecognizeImage sends a single image to POST /ocr/image and returns the text.
func (c *Client) RecognizeImage(ctx context.Context, data []byte, filename, lang string) (string, error) {
	if !c.Enabled() {
		return "", ErrNotConfigured
	}

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", filename)
	if err != nil {
		return "", fmt.Errorf("create multipart form: %w", err)
	}
	if _, err := part.Write(data); err != nil {
		return "", fmt.Errorf("write multipart image: %w", err)
	}
	if lang != "" {
		if err := writer.WriteField("lang", lang); err != nil {
			return "", fmt.Errorf("write multipart language: %w", err)
		}
	}
	if err := writer.Close(); err != nil {
		return "", fmt.Errorf("close multipart writer: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/ocr/image", &body)
	if err != nil {
		return "", fmt.Errorf("create ocr request: %w", err)
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("ocr request failed: %w", err)
	}
	defer resp.Body.Close()

	payload, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return "", fmt.Errorf("read ocr response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("ocr service returned HTTP %d: %s", resp.StatusCode, truncate(string(payload), 512))
	}

	var decoded imageResponse
	if err := json.Unmarshal(payload, &decoded); err != nil {
		return "", fmt.Errorf("decode ocr response: %w", err)
	}
	text, err := base64.StdEncoding.DecodeString(decoded.TextBase64)
	if err != nil {
		return "", fmt.Errorf("decode ocr text: %w", err)
	}
	return string(text), nil
}

func truncate(value string, limit int) string {
	value = strings.TrimSpace(value)
	if len(value) <= limit {
		return value
	}
	return value[:limit] + "..."
}
