package main

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

type uploadTestFile struct {
	field    string
	filename string
	content  string
}

func newUploadRequestWithFiles(t *testing.T, target string, files []uploadTestFile) *http.Request {
	t.Helper()

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for _, file := range files {
		part, err := writer.CreateFormFile(file.field, file.filename)
		if err != nil {
			t.Fatalf("create multipart form file: %v", err)
		}
		if _, err := part.Write([]byte(file.content)); err != nil {
			t.Fatalf("write multipart form file: %v", err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, target, &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	return req
}

func newUploadRequest(t *testing.T, target, field, filename, content string) *http.Request {
	t.Helper()
	return newUploadRequestWithFiles(t, target, []uploadTestFile{
		{field: field, filename: filename, content: content},
	})
}

var timestampedFilenamePattern = regexp.MustCompile(`^\d{8}-\d{6}_`)

func preserveEnv(t *testing.T, key string) {
	t.Helper()
	value, ok := os.LookupEnv(key)
	t.Cleanup(func() {
		if ok {
			_ = os.Setenv(key, value)
		} else {
			_ = os.Unsetenv(key)
		}
	})
}

func TestLoadConfigRequiresAgentUploadEnv(t *testing.T) {
	cases := []struct {
		name        string
		setEnabled  bool
		enabled     string
		setToken    bool
		token       string
		wantErr     bool
		wantEnabled bool
		wantToken   string
	}{
		{name: "missing enabled", setToken: true, token: "token", wantErr: true},
		{name: "missing token", setEnabled: true, enabled: "true", wantErr: true},
		{name: "empty enabled", setEnabled: true, enabled: "  ", setToken: true, token: "token", wantErr: true},
		{name: "empty token", setEnabled: true, enabled: "true", setToken: true, token: "  ", wantErr: true},
		{name: "invalid enabled", setEnabled: true, enabled: "yes", setToken: true, token: "token", wantErr: true},
		{name: "disabled without token", setEnabled: true, enabled: "false", wantEnabled: false},
		{name: "disabled with empty token", setEnabled: true, enabled: "false", setToken: true, token: "  ", wantEnabled: false},
		{name: "disabled", setEnabled: true, enabled: "false", setToken: true, token: "token", wantEnabled: false, wantToken: "token"},
		{name: "enabled", setEnabled: true, enabled: "TRUE", setToken: true, token: " token ", wantEnabled: true, wantToken: "token"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			preserveEnv(t, "UPSERVER_AGENTUP_ENABLED")
			preserveEnv(t, "UPSERVER_AGENTUP_API_TOKEN")
			if err := os.Unsetenv("UPSERVER_AGENTUP_ENABLED"); err != nil {
				t.Fatalf("unset enabled: %v", err)
			}
			if err := os.Unsetenv("UPSERVER_AGENTUP_API_TOKEN"); err != nil {
				t.Fatalf("unset token: %v", err)
			}
			if tc.setEnabled {
				if err := os.Setenv("UPSERVER_AGENTUP_ENABLED", tc.enabled); err != nil {
					t.Fatalf("set enabled: %v", err)
				}
			}
			if tc.setToken {
				if err := os.Setenv("UPSERVER_AGENTUP_API_TOKEN", tc.token); err != nil {
					t.Fatalf("set token: %v", err)
				}
			}

			cfg, err := loadConfig()
			if tc.wantErr {
				if err == nil {
					t.Fatalf("loadConfig() succeeded, want error")
				}
				return
			}
			if err != nil {
				t.Fatalf("loadConfig() error: %v", err)
			}
			if cfg.apiEnabled != tc.wantEnabled || cfg.apiToken != tc.wantToken {
				t.Fatalf("apiEnabled=%t apiToken=%q, want %t %q", cfg.apiEnabled, cfg.apiToken, tc.wantEnabled, tc.wantToken)
			}
		})
	}
}

func TestAgentDocsListsAPIs(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, agentDocsPath, nil)
	recorder := httptest.NewRecorder()
	handleAgentDocs(recorder, req)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusOK)
	}
	if got := recorder.Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
		t.Fatalf("Content-Type = %q", got)
	}
	body := recorder.Body.String()
	for _, doc := range agentAPIDocs {
		if !strings.Contains(body, doc.Method+" "+doc.Path) {
			t.Fatalf("docs body does not mention %s %s", doc.Method, doc.Path)
		}
	}
	if strings.Contains(body, `"urls"`) {
		t.Fatalf("docs body still mentions urls")
	}
	if !strings.Contains(body, "?subdir=agents") {
		t.Fatalf("docs body does not include a subdir example")
	}
}

func TestAgentRoutesRespectEnabled(t *testing.T) {
	staticRoot, err := fs.Sub(staticFS, "static")
	if err != nil {
		t.Fatalf("prepare static assets: %v", err)
	}

	disabled := newMux(config{uploadDir: t.TempDir(), apiEnabled: false}, staticRoot)
	for _, target := range []string{agentDocsPath, agentFilesAPIPath} {
		recorder := httptest.NewRecorder()
		disabled.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, target, nil))
		if recorder.Code != http.StatusNotFound {
			t.Fatalf("%s with API disabled: status = %d, want %d", target, recorder.Code, http.StatusNotFound)
		}
	}

	enabled := newMux(config{uploadDir: t.TempDir(), allowedRoot: true, apiEnabled: true, apiToken: "agent-token"}, staticRoot)
	recorder := httptest.NewRecorder()
	enabled.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, agentDocsPath, nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("%s with API enabled: status = %d, want %d", agentDocsPath, recorder.Code, http.StatusOK)
	}

	req := newUploadRequest(t, agentFilesAPIPath, "file", "report.txt", "hello")
	req.Header.Set("Authorization", "Bearer agent-token")
	recorder = httptest.NewRecorder()
	enabled.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("%s with API enabled: status = %d, want %d: %s", agentFilesAPIPath, recorder.Code, http.StatusOK, recorder.Body.String())
	}
}

func TestAuthorizedAPIClient(t *testing.T) {
	cases := []struct {
		name   string
		token  string
		header string
		want   bool
	}{
		{name: "valid bearer token", token: "secret", header: "Bearer secret", want: true},
		{name: "case-insensitive scheme", token: "secret", header: "bearer secret", want: true},
		{name: "wrong token", token: "secret", header: "Bearer wrong", want: false},
		{name: "basic scheme", token: "secret", header: "Basic secret", want: false},
		{name: "missing header", token: "secret", want: false},
		{name: "empty credential", token: "secret", header: "Bearer ", want: false},
		{name: "token not configured", token: "", header: "Bearer ", want: false},
		{name: "extra content", token: "secret", header: "Bearer secret extra", want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, agentFilesAPIPath, nil)
			if tc.header != "" {
				req.Header.Set("Authorization", tc.header)
			}
			if got := authorizedAPIClient(req, tc.token); got != tc.want {
				t.Fatalf("authorizedAPIClient() = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestAPIUploadRejectsUnauthorized(t *testing.T) {
	uploadDir := t.TempDir()
	cfg := config{
		uploadDir: uploadDir,
		apiToken:  "agent-token",
	}

	req := newUploadRequest(t, agentFilesAPIPath, "file", "report.txt", "hello")
	recorder := httptest.NewRecorder()
	handleAPIUpload(cfg).ServeHTTP(recorder, req)

	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusUnauthorized)
	}
	if got := recorder.Header().Get("WWW-Authenticate"); got != "Bearer" {
		t.Fatalf("WWW-Authenticate = %q, want %q", got, "Bearer")
	}

	var response errorResponse
	if err := json.NewDecoder(recorder.Body).Decode(&response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if response.Status != "failed" || response.Message != "Unauthorized" {
		t.Fatalf("response = %+v", response)
	}

	entries, err := os.ReadDir(uploadDir)
	if err != nil {
		t.Fatalf("read upload dir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("upload dir contains %d entries after rejected request", len(entries))
	}
}

func TestTimestampedFilename(t *testing.T) {
	if got := timestampedFilename("20261226-193000", "report.pdf"); got != "20261226-193000_report.pdf" {
		t.Fatalf("timestampedFilename() = %q", got)
	}
}

func TestAPIUploadWritesFileWithoutURLs(t *testing.T) {
	uploadDir := t.TempDir()
	cfg := config{
		uploadDir:      uploadDir,
		showURL:        true,
		rootURL:        "https://downserver.example/cksns",
		allowedSubdirs: []string{"forma"},
		allowedRoot:    false,
		apiToken:       "agent-token",
	}

	req := newUploadRequest(t, agentFilesAPIPath+"?subdir=forma", "file", "My Report.txt", "hello agent")
	req.Header.Set("Authorization", "Bearer agent-token")
	recorder := httptest.NewRecorder()
	handleAPIUpload(cfg).ServeHTTP(recorder, req)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d: %s", recorder.Code, http.StatusOK, recorder.Body.String())
	}
	if strings.Contains(recorder.Body.String(), `"urls"`) {
		t.Fatalf("agent upload response contains urls: %s", recorder.Body.String())
	}

	var response uploadResponse
	if err := json.NewDecoder(recorder.Body).Decode(&response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if response.Status != "success" || len(response.Files) != 1 || response.URLs != nil {
		t.Fatalf("response = %+v", response)
	}
	filename := response.Files[0]
	if !strings.HasPrefix(filename, "forma/") || !timestampedFilenamePattern.MatchString(strings.TrimPrefix(filename, "forma/")) || !strings.HasSuffix(filename, "_My_Report.txt") {
		t.Fatalf("unexpected saved filename %q", filename)
	}

	data, err := os.ReadFile(filepath.Join(uploadDir, filepath.FromSlash(filename)))
	if err != nil {
		t.Fatalf("read uploaded file: %v", err)
	}
	if string(data) != "hello agent" {
		t.Fatalf("uploaded content = %q, want %q", data, "hello agent")
	}
}

func TestAPIUploadAcceptsMultipleFiles(t *testing.T) {
	uploadDir := t.TempDir()
	cfg := config{
		uploadDir:   uploadDir,
		allowedRoot: true,
		apiToken:    "agent-token",
	}

	req := newUploadRequestWithFiles(t, agentFilesAPIPath, []uploadTestFile{
		{field: "file", filename: "first report.txt", content: "first"},
		{field: "file", filename: "second.txt", content: "second"},
	})
	req.Header.Set("Authorization", "Bearer agent-token")
	recorder := httptest.NewRecorder()
	handleAPIUpload(cfg).ServeHTTP(recorder, req)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d: %s", recorder.Code, http.StatusOK, recorder.Body.String())
	}

	var response uploadResponse
	if err := json.NewDecoder(recorder.Body).Decode(&response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if response.Status != "success" || len(response.Files) != 2 {
		t.Fatalf("response = %+v", response)
	}

	wantSuffixes := []string{"_first_report.txt", "_second.txt"}
	wantContents := []string{"first", "second"}
	for i, filename := range response.Files {
		if !timestampedFilenamePattern.MatchString(filename) || !strings.HasSuffix(filename, wantSuffixes[i]) {
			t.Fatalf("unexpected saved filename %q", filename)
		}
		data, err := os.ReadFile(filepath.Join(uploadDir, filepath.FromSlash(filename)))
		if err != nil {
			t.Fatalf("read uploaded file %q: %v", filename, err)
		}
		if string(data) != wantContents[i] {
			t.Fatalf("uploaded content = %q, want %q", data, wantContents[i])
		}
	}
}

func TestAPIUploadEnforcesSubdirRules(t *testing.T) {
	uploadDir := t.TempDir()
	cfg := config{
		uploadDir:      uploadDir,
		allowedSubdirs: []string{"forma"},
		allowedRoot:    false,
		apiToken:       "agent-token",
	}

	req := newUploadRequest(t, agentFilesAPIPath+"?subdir=other", "file", "report.txt", "hello")
	req.Header.Set("Authorization", "Bearer agent-token")
	recorder := httptest.NewRecorder()
	handleAPIUpload(cfg).ServeHTTP(recorder, req)

	if recorder.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want %d: %s", recorder.Code, http.StatusForbidden, recorder.Body.String())
	}

	entries, err := os.ReadDir(uploadDir)
	if err != nil {
		t.Fatalf("read upload dir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("upload dir contains %d entries after rejected subdir", len(entries))
	}
}
