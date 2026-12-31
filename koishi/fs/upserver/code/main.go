package main

import (
	"bytes"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

const (
	defaultPublicAddr  = ":8080"
	defaultUploadDir   = "/files"
	agentDocsPath      = "/agent/docs"
	agentFilesAPIPath  = "/agent/api/v1/files"
	filenameTimeLayout = "20060102-150405"
)

// JST is fixed at UTC+9 (Japan does not observe daylight saving time), so it
// works in the scratch container image without system tzdata.
var tokyoLocation = time.FixedZone("JST", 9*60*60)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

var pageTemplate = template.Must(template.ParseFS(templateFS, "templates/upload.html"))

var agentDocsTemplate = template.Must(template.ParseFS(templateFS, "templates/agent_docs.html"))

type config struct {
	publicAddr  string
	uploadDir   string
	showURL     bool
	rootURL     string
	pageEnabled bool
	apiEnabled  bool
	apiToken    string
}

type uploadResponse struct {
	Status string   `json:"status"`
	Files  []string `json:"files"`
	URLs   []string `json:"urls,omitempty"`
}

type agentAPIParameter struct {
	Name        string
	Location    string
	Required    string
	Description string
}

type agentAPIExample struct {
	Title   string
	Command string
}

type agentAPIDoc struct {
	Method      string
	Path        string
	Description string
	Auth        string
	ContentType string
	Parameters  []agentAPIParameter
	Response    string
	Examples    []agentAPIExample
}

var agentAPIDocs = []agentAPIDoc{
	{
		Method:      "POST",
		Path:        agentFilesAPIPath,
		Description: "Upload one or more files in a single multipart/form-data request. Saved relative file paths are returned without URLs. Set prefix_timestamp=true to prefix saved filenames with a Tokyo local (JST, UTC+9) datetime (YYYYMMDD-HHMMSS_); defaults to false.",
		Auth:        "Authorization: Bearer <UPSERVER_AGENTUP_API_TOKEN>",
		ContentType: "multipart/form-data",
		Parameters: []agentAPIParameter{
			{Name: "file", Location: "form field", Required: "yes", Description: "File to upload. Repeat the field to upload multiple files in one request."},
			{Name: "subdir", Location: "query", Required: "no", Description: "Optional upload subdirectory relative to the upload directory. Example: ?subdir=agents"},
			{Name: "prefix_timestamp", Location: "query", Required: "no", Description: "Optional boolean (true or false, default false). When true, prefix saved filenames with Tokyo local (JST, UTC+9) datetime (YYYYMMDD-HHMMSS_). Example: ?prefix_timestamp=true"},
		},
		Response: `{
  "status": "success",
  "files": [
    "agents/report.pdf",
    "agents/notes.txt"
  ]
}`,
		Examples: []agentAPIExample{
			{
				Title: "Upload multiple files to the root directory",
				Command: `curl -fsS -X POST "https://<host>/agent/api/v1/files" \
  -H "Authorization: Bearer ${UPSERVER_AGENTUP_API_TOKEN}" \
  -F "file=@report.pdf" \
  -F "file=@notes.txt"`,
			},
			{
				Title: "Upload to a subdirectory using the subdir query argument",
				Command: `curl -fsS -X POST "https://<host>/agent/api/v1/files?subdir=agents" \
  -H "Authorization: Bearer ${UPSERVER_AGENTUP_API_TOKEN}" \
  -F "file=@report.pdf"`,
			},
			{
				Title: "Upload with a JST timestamp filename prefix",
				Command: `curl -fsS -X POST "https://<host>/agent/api/v1/files?subdir=agents&prefix_timestamp=true" \
  -H "Authorization: Bearer ${UPSERVER_AGENTUP_API_TOKEN}" \
  -F "file=@report.pdf"`,
			},
		},
	},
}

type errorResponse struct {
	Status  string `json:"status"`
	Message string `json:"message"`
}

func envOrDefault(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

func loadConfig() (config, error) {
	cfg := config{
		publicAddr: envOrDefault("UPSERVER_PUBLIC_ADDR", defaultPublicAddr),
		uploadDir:  envOrDefault("UPSERVER_UPLOAD_DIR", defaultUploadDir),
		rootURL:    os.Getenv("ROOT_URL"),
	}

	showURLRaw, ok := os.LookupEnv("SHOW_URL")
	if !ok || strings.TrimSpace(showURLRaw) == "" {
		return config{}, errors.New("SHOW_URL must be set to true or false")
	}
	switch strings.ToLower(strings.TrimSpace(showURLRaw)) {
	case "true":
		cfg.showURL = true
	case "false":
		cfg.showURL = false
	default:
		return config{}, errors.New("SHOW_URL must be true or false")
	}

	pageEnabledRaw, ok := os.LookupEnv("UPSERVER_PAGEUP_ENABLED")
	if !ok || strings.TrimSpace(pageEnabledRaw) == "" {
		return config{}, errors.New("UPSERVER_PAGEUP_ENABLED must be set to true or false")
	}
	switch strings.ToLower(strings.TrimSpace(pageEnabledRaw)) {
	case "true":
		cfg.pageEnabled = true
	case "false":
		cfg.pageEnabled = false
	default:
		return config{}, errors.New("UPSERVER_PAGEUP_ENABLED must be true or false")
	}

	enabledRaw, ok := os.LookupEnv("UPSERVER_AGENTUP_ENABLED")
	if !ok || strings.TrimSpace(enabledRaw) == "" {
		return config{}, errors.New("UPSERVER_AGENTUP_ENABLED must be set to true or false")
	}
	switch strings.ToLower(strings.TrimSpace(enabledRaw)) {
	case "true":
		cfg.apiEnabled = true
	case "false":
		cfg.apiEnabled = false
	default:
		return config{}, errors.New("UPSERVER_AGENTUP_ENABLED must be true or false")
	}

	apiToken, _ := os.LookupEnv("UPSERVER_AGENTUP_API_TOKEN")
	if cfg.apiEnabled && strings.TrimSpace(apiToken) == "" {
		return config{}, errors.New("UPSERVER_AGENTUP_API_TOKEN must be set when UPSERVER_AGENTUP_ENABLED is true")
	}
	cfg.apiToken = strings.TrimSpace(apiToken)

	return cfg, nil
}

func main() {
	cfg, err := loadConfig()
	if err != nil {
		log.Fatal(err)
	}

	if err := os.MkdirAll(cfg.uploadDir, 0o755); err != nil {
		log.Fatalf("create upload directory %q: %v", cfg.uploadDir, err)
	}

	staticRoot, err := fs.Sub(staticFS, "static")
	if err != nil {
		log.Fatalf("prepare static assets: %v", err)
	}

	log.Printf("serving uploads on %s from %s", cfg.publicAddr, cfg.uploadDir)
	log.Fatal(http.ListenAndServe(cfg.publicAddr, newMux(cfg, staticRoot)))
}

func newMux(cfg config, staticRoot fs.FS) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ok", handleOK)
	mux.HandleFunc("GET /static/", serveStatic(staticRoot))
	if cfg.pageEnabled {
		mux.HandleFunc("GET /{$}", handleUploadPage)
		mux.HandleFunc("POST /{$}", handleUpload(cfg))
	}
	if cfg.apiEnabled {
		mux.HandleFunc("GET "+agentDocsPath, handleAgentDocs)
		mux.HandleFunc("POST "+agentFilesAPIPath, handleAPIUpload(cfg))
	}
	return mux
}

func handleOK(w http.ResponseWriter, _ *http.Request) {
	_, _ = w.Write([]byte("OK"))
}

func serveStatic(staticRoot fs.FS) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/static/")
		if name == "" || !fs.ValidPath(name) {
			http.NotFound(w, r)
			return
		}

		data, err := fs.ReadFile(staticRoot, name)
		if err != nil {
			http.NotFound(w, r)
			return
		}

		http.ServeContent(w, r, path.Base(name), time.Time{}, bytes.NewReader(data))
	}
}

func renderUploadPage(w http.ResponseWriter) {
	var body bytes.Buffer
	if err := pageTemplate.Execute(&body, nil); err != nil {
		log.Printf("render upload page: %v", err)
		http.Error(w, "unable to render upload page", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(body.Bytes())
}

func handleUploadPage(w http.ResponseWriter, _ *http.Request) {
	renderUploadPage(w)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		log.Printf("write json response: %v", err)
	}
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, errorResponse{Status: "failed", Message: message})
}

func validateSubdir(subdir string) (int, string) {
	if subdir != "" {
		for _, segment := range strings.Split(subdir, "/") {
			if segment == ".." {
				return http.StatusBadRequest, "Invalid subdir"
			}
		}
	}

	return 0, ""
}

func resolveTargetDir(uploadDir, subdir string) (string, error) {
	targetDir := uploadDir
	if subdir != "" {
		targetDir = filepath.Join(uploadDir, filepath.FromSlash(subdir))
	}

	relative, err := filepath.Rel(uploadDir, targetDir)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", errors.New("subdir must stay inside the upload directory")
	}
	return targetDir, nil
}

// secureFilename mirrors the subset of Werkzeug's secure_filename behavior used
// by the original uploader: keep ASCII letters, digits, '.', '_' and '-', join
// whitespace runs with '_', and strip leading/trailing dots and underscores.
func secureFilename(filename string) string {
	filename = strings.ReplaceAll(filename, "/", " ")
	joined := strings.Join(strings.Fields(filename), "_")

	var b strings.Builder
	for _, r := range joined {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_', r == '.', r == '-':
			b.WriteRune(r)
		}
	}

	return strings.Trim(b.String(), "._")
}

func saveFile(targetDir, filename string, src io.Reader) error {
	file, err := os.Create(filepath.Join(targetDir, filename))
	if err != nil {
		return err
	}

	_, copyErr := io.Copy(file, src)
	closeErr := file.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

func relativePath(subdir, filename string) string {
	if subdir == "" {
		return filename
	}
	return subdir + "/" + filename
}

func authorizedAPIClient(r *http.Request, token string) bool {
	if token == "" {
		return false
	}
	scheme, credential, found := strings.Cut(r.Header.Get("Authorization"), " ")
	if !found || !strings.EqualFold(scheme, "Bearer") || credential == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(credential), []byte(token)) == 1
}

func handleAgentDocs(w http.ResponseWriter, _ *http.Request) {
	var body bytes.Buffer
	if err := agentDocsTemplate.Execute(&body, struct{ APIs []agentAPIDoc }{APIs: agentAPIDocs}); err != nil {
		log.Printf("render agent docs: %v", err)
		http.Error(w, "unable to render agent docs", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(body.Bytes())
}

func handleAPIUpload(cfg config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !authorizedAPIClient(r, cfg.apiToken) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeError(w, http.StatusUnauthorized, "Unauthorized")
			return
		}
		apiCfg := cfg
		apiCfg.showURL = false
		uploadFiles(w, r, apiCfg)
	}
}

func handleUpload(cfg config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		uploadFiles(w, r, cfg)
	}
}

func parseBoolQueryParam(r *http.Request, name string) (bool, error) {
	raw := strings.TrimSpace(r.URL.Query().Get(name))
	if raw == "" {
		return false, nil
	}
	switch strings.ToLower(raw) {
	case "true":
		return true, nil
	case "false":
		return false, nil
	default:
		return false, errors.New("Invalid " + name)
	}
}

func formatUploadTimestamp(t time.Time) string {
	return t.In(tokyoLocation).Format(filenameTimeLayout)
}

func timestampedFilename(timestamp, filename string) string {
	return timestamp + "_" + filename
}

func uploadFiles(w http.ResponseWriter, r *http.Request, cfg config) {
	prefixTimestamp, err := parseBoolQueryParam(r, "prefix_timestamp")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	reader, err := r.MultipartReader()
	if err != nil {
		writeError(w, http.StatusBadRequest, "No file part")
		return
	}

	timestamp := ""
	if prefixTimestamp {
		timestamp = formatUploadTimestamp(time.Now())
	}

	subdir := strings.Trim(r.URL.Query().Get("subdir"), "/")
	savedFiles := make([]string, 0)
	hasFilePart := false
	validated := false
	targetDir := ""

	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			log.Printf("read multipart upload: %v", err)
			writeError(w, http.StatusInternalServerError, "Can't upload files")
			return
		}

		if part.FormName() != "file" {
			_, _ = io.Copy(io.Discard, part)
			_ = part.Close()
			continue
		}

		hasFilePart = true
		if !validated {
			if status, message := validateSubdir(subdir); status != 0 {
				_ = part.Close()
				writeError(w, status, message)
				return
			}

			targetDir, err = resolveTargetDir(cfg.uploadDir, subdir)
			if err != nil {
				_ = part.Close()
				writeError(w, http.StatusBadRequest, "Invalid subdir")
				return
			}

			if err := os.MkdirAll(targetDir, 0o755); err != nil {
				log.Printf("create upload target %q: %v", targetDir, err)
				_ = part.Close()
				writeError(w, http.StatusInternalServerError, "Can't upload files")
				return
			}
			validated = true
		}

		filename := part.FileName()
		if filename != "" {
			safeName := secureFilename(filename)
			if safeName != "" {
				if prefixTimestamp {
					safeName = timestampedFilename(timestamp, safeName)
				}
				relative := relativePath(subdir, safeName)
				log.Printf("Uploading file: %s", relative)
				if err := saveFile(targetDir, safeName, part); err != nil {
					log.Printf("save uploaded file %q: %v", relative, err)
					_ = part.Close()
					writeError(w, http.StatusInternalServerError, "Can't upload files")
					return
				}
				savedFiles = append(savedFiles, relative)
			}
		}
		_ = part.Close()
	}

	if !hasFilePart {
		writeError(w, http.StatusBadRequest, "No file part")
		return
	}

	response := uploadResponse{
		Status: "success",
		Files:  savedFiles,
	}
	if cfg.showURL && len(savedFiles) > 0 {
		baseURL := cfg.rootURL
		if baseURL != "" && !strings.HasSuffix(baseURL, "/") {
			baseURL += "/"
		}
		response.URLs = make([]string, 0, len(savedFiles))
		for _, file := range savedFiles {
			response.URLs = append(response.URLs, baseURL+file)
		}
	}

	writeJSON(w, http.StatusOK, response)
}
