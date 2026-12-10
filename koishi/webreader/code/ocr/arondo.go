package ocr

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultArondoBinary is the arondo-cli executable looked up in $PATH.
	DefaultArondoBinary = "arondo-cli"
	// DefaultArondoAgent lets the Arondo server choose the agent and model.
	DefaultArondoAgent = "auto"

	arondoOpenTag  = "<ocr_text>"
	arondoCloseTag = "</ocr_text>"

	// maxArondoStderrBytes bounds how much CLI stderr is included in errors.
	maxArondoStderrBytes = 512
)

// arondoPrompt asks the delegated agent for a plain transcription. The result
// is wrapped in tags because the CLI's rawOutput may also contain progress
// lines around the agent's reply.
const arondoPrompt = `Read the attached image file with your own vision capability. ` +
	`Do not use tesseract or any other local OCR tool, and do not modify any file. ` +
	`Transcribe every piece of visible text exactly as written, in natural reading order, ` +
	`keeping the original language and line breaks. Do not translate, summarize, or add commentary. ` +
	`Reply with ONLY the transcription wrapped between ` + arondoOpenTag + ` and ` + arondoCloseTag + `. ` +
	`If the image contains no readable text, reply with ` + arondoOpenTag + arondoCloseTag + `.`

// ArondoConfig configures the arondo-cli based OCR client.
type ArondoConfig struct {
	// Binary is the arondo-cli executable name or path. Defaults to "arondo-cli".
	Binary string
	// Server and ClientToken are passed to the CLI through its environment
	// (ARONDO_SERVER / ARONDO_CLIENT_TOKEN) so the token never appears in argv.
	Server      string
	ClientToken string
	// RunnerID or RunnerName optionally pins the Runner that receives the image.
	// When both are empty, the Arondo server picks any connected Runner.
	RunnerID   string
	RunnerName string
	// Agent is passed to --agent. Defaults to "auto".
	Agent string
}

// ArondoClient performs OCR by delegating the image to an LLM agent through
// arondo-cli.
type ArondoClient struct {
	cfg ArondoConfig
	// run is replaceable in tests.
	run func(ctx context.Context, binary string, args, env []string) (stdout, stderr []byte, err error)
}

// NewArondoClient creates a client. It is only Enabled when the CLI binary can
// be found and a server and client token are configured.
func NewArondoClient(cfg ArondoConfig) *ArondoClient {
	cfg.Binary = strings.TrimSpace(cfg.Binary)
	if cfg.Binary == "" {
		cfg.Binary = DefaultArondoBinary
	}
	cfg.Server = strings.TrimSpace(cfg.Server)
	cfg.ClientToken = strings.TrimSpace(cfg.ClientToken)
	cfg.RunnerID = strings.TrimSpace(cfg.RunnerID)
	cfg.RunnerName = strings.TrimSpace(cfg.RunnerName)
	cfg.Agent = strings.TrimSpace(cfg.Agent)
	if cfg.Agent == "" {
		cfg.Agent = DefaultArondoAgent
	}
	return &ArondoClient{cfg: cfg, run: runCommand}
}

// Enabled reports whether arondo-cli OCR can be used.
func (c *ArondoClient) Enabled() bool {
	if c == nil || c.cfg.Server == "" || c.cfg.ClientToken == "" {
		return false
	}
	_, err := exec.LookPath(c.cfg.Binary)
	return err == nil
}

type arondoSendResult struct {
	SessionID string `json:"sessionId"`
	Status    string `json:"status"`
	RawOutput string `json:"rawOutput"`
}

// RecognizeImage uploads the image to an Arondo Runner, asks an LLM agent to
// transcribe it, and returns the transcription. The lang argument is ignored:
// the model detects the language itself.
func (c *ArondoClient) RecognizeImage(ctx context.Context, data []byte, filename, _ string) (string, error) {
	if !c.Enabled() {
		return "", ErrNotConfigured
	}

	dir, err := os.MkdirTemp("", "webreader-arondo-ocr-")
	if err != nil {
		return "", fmt.Errorf("create temp dir: %w", err)
	}
	defer os.RemoveAll(dir)
	imagePath := filepath.Join(dir, "image"+imageExtension(data, filename))
	if err := os.WriteFile(imagePath, data, 0o600); err != nil {
		return "", fmt.Errorf("write temp image: %w", err)
	}

	args := []string{
		"send",
		"--automation",
		"--once",
		"--cache", "on",
		"--agent", c.cfg.Agent,
		"--attach", imagePath,
		"--output", "json",
	}
	if c.cfg.RunnerID != "" {
		args = append(args, "--runner-id", c.cfg.RunnerID)
	} else if c.cfg.RunnerName != "" {
		args = append(args, "--runner-name", c.cfg.RunnerName)
	}
	if deadline, ok := ctx.Deadline(); ok {
		// Make the CLI give up shortly before we kill it so it can report a
		// meaningful error.
		secs := int(time.Until(deadline).Seconds())
		if secs < 1 {
			return "", context.DeadlineExceeded
		}
		args = append(args, "--timeout", strconv.Itoa(secs))
	}
	args = append(args, arondoPrompt)

	env := append(os.Environ(),
		"ARONDO_SERVER="+c.cfg.Server,
		"ARONDO_CLIENT_TOKEN="+c.cfg.ClientToken,
	)
	stdout, stderr, err := c.run(ctx, c.cfg.Binary, args, env)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", ctxErr
	}
	if err != nil {
		return "", fmt.Errorf("arondo-cli failed: %w: %s", err, truncate(string(stderr), maxArondoStderrBytes))
	}

	var result arondoSendResult
	if err := json.Unmarshal(stdout, &result); err != nil {
		return "", fmt.Errorf("decode arondo-cli output: %w", err)
	}
	return extractTranscription(result.RawOutput)
}

// extractTranscription returns the text between the first opening tag and the
// last closing tag in the agent output.
func extractTranscription(raw string) (string, error) {
	start := strings.Index(raw, arondoOpenTag)
	end := strings.LastIndex(raw, arondoCloseTag)
	if start < 0 || end < start+len(arondoOpenTag) {
		if start >= 0 && end < 0 {
			// Opening tag without a closing tag: the output was most likely truncated.
			return "", errors.New("arondo OCR reply is missing the closing tag")
		}
		if start < 0 && end < 0 {
			return "", errors.New("arondo OCR reply does not contain the expected tags")
		}
		return "", errors.New("arondo OCR reply has malformed tags")
	}
	return strings.TrimSpace(raw[start+len(arondoOpenTag) : end]), nil
}

// imageExtension picks a file extension so the agent can recognise the format.
func imageExtension(data []byte, filename string) string {
	if exts, err := mime.ExtensionsByType(sniffMediaType(data)); err == nil {
		for _, ext := range exts {
			switch ext {
			case ".jpg", ".png", ".webp", ".bmp", ".tif", ".gif":
				return ext
			}
		}
	}
	if ext := strings.ToLower(filepath.Ext(filename)); len(ext) > 1 && len(ext) <= 6 {
		return ext
	}
	return ".img"
}

func sniffMediaType(data []byte) string {
	head := data
	if len(head) > 512 {
		head = head[:512]
	}
	switch {
	case bytes.HasPrefix(head, []byte("\xff\xd8\xff")):
		return "image/jpeg"
	case bytes.HasPrefix(head, []byte("\x89PNG")):
		return "image/png"
	case bytes.HasPrefix(head, []byte("RIFF")) && len(head) >= 12 && string(head[8:12]) == "WEBP":
		return "image/webp"
	case bytes.HasPrefix(head, []byte("BM")):
		return "image/bmp"
	default:
		return ""
	}
}

func runCommand(ctx context.Context, binary string, args, env []string) ([]byte, []byte, error) {
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}
