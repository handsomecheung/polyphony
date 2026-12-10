package ocr

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func newTestArondoClient(cfg ArondoConfig, run func(ctx context.Context, binary string, args, env []string) ([]byte, []byte, error)) *ArondoClient {
	if cfg.Binary == "" {
		cfg.Binary = "sh" // any executable that exists in PATH
	}
	if cfg.Server == "" {
		cfg.Server = "http://arondo.test"
	}
	if cfg.ClientToken == "" {
		cfg.ClientToken = "secret-token"
	}
	c := NewArondoClient(cfg)
	c.run = run
	return c
}

func arondoJSON(t *testing.T, rawOutput string) []byte {
	t.Helper()
	out, err := json.Marshal(map[string]string{"sessionId": "s1", "status": "done", "rawOutput": rawOutput})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestArondoRecognizeImage(t *testing.T) {
	var gotArgs, gotEnv []string
	var gotFile []byte
	client := newTestArondoClient(ArondoConfig{RunnerName: "devbox", Agent: "claude"}, func(ctx context.Context, binary string, args, env []string) ([]byte, []byte, error) {
		gotArgs, gotEnv = args, env
		for i, a := range args {
			if a == "--attach" {
				data, err := os.ReadFile(args[i+1])
				if err != nil {
					t.Errorf("attached file unreadable: %v", err)
				}
				gotFile = data
				if !strings.HasSuffix(args[i+1], ".png") {
					t.Errorf("expected .png extension, got %q", args[i+1])
				}
			}
		}
		return arondoJSON(t, "<ocr_text>\n11月3日 開演\n</ocr_text>\nResolving runner...\n"), nil, nil
	})

	png := []byte("\x89PNG\r\n\x1a\nrest")
	text, err := client.RecognizeImage(context.Background(), png, "poster.png", "jpn+eng")
	if err != nil {
		t.Fatalf("RecognizeImage() error = %v", err)
	}
	if text != "11月3日 開演" {
		t.Fatalf("text = %q", text)
	}
	if string(gotFile) != string(png) {
		t.Fatalf("unexpected attached bytes %q", gotFile)
	}
	joined := strings.Join(gotArgs, "\x00")
	for _, want := range []string{"send", "--automation", "--once", "--cache\x00on", "--agent\x00claude", "--runner-name\x00devbox", "--output\x00json"} {
		if !strings.Contains(joined, want) {
			t.Errorf("args missing %q: %q", want, gotArgs)
		}
	}
	if strings.Contains(joined, "secret-token") {
		t.Error("client token must not be passed in argv")
	}
	envJoined := strings.Join(gotEnv, "\n")
	if !strings.Contains(envJoined, "ARONDO_SERVER=http://arondo.test") || !strings.Contains(envJoined, "ARONDO_CLIENT_TOKEN=secret-token") {
		t.Error("server and token must be passed through the environment")
	}
}

func TestArondoRunnerOptional(t *testing.T) {
	var gotArgs []string
	client := newTestArondoClient(ArondoConfig{}, func(ctx context.Context, binary string, args, env []string) ([]byte, []byte, error) {
		gotArgs = args
		return arondoJSON(t, "<ocr_text>x</ocr_text>"), nil, nil
	})
	if _, err := client.RecognizeImage(context.Background(), []byte("x"), "a.jpg", ""); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(gotArgs, "\x00")
	if strings.Contains(joined, "--runner-id") || strings.Contains(joined, "--runner-name") {
		t.Fatalf("expected no runner flags when unconfigured, got %q", gotArgs)
	}
}

func TestArondoRunnerIDWinsOverName(t *testing.T) {
	var gotArgs []string
	client := newTestArondoClient(ArondoConfig{RunnerID: "rid", RunnerName: "name"}, func(ctx context.Context, binary string, args, env []string) ([]byte, []byte, error) {
		gotArgs = args
		return arondoJSON(t, "<ocr_text>x</ocr_text>"), nil, nil
	})
	if _, err := client.RecognizeImage(context.Background(), []byte("x"), "a.jpg", ""); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(gotArgs, "\x00")
	if !strings.Contains(joined, "--runner-id\x00rid") || strings.Contains(joined, "--runner-name") {
		t.Fatalf("unexpected runner args: %q", gotArgs)
	}
}

func TestArondoTimeoutFollowsContextDeadline(t *testing.T) {
	var gotArgs []string
	client := newTestArondoClient(ArondoConfig{}, func(ctx context.Context, binary string, args, env []string) ([]byte, []byte, error) {
		gotArgs = args
		return arondoJSON(t, "<ocr_text>x</ocr_text>"), nil, nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if _, err := client.RecognizeImage(ctx, []byte("x"), "a.jpg", ""); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(gotArgs, "\x00")
	if !strings.Contains(joined, "--timeout\x0089") && !strings.Contains(joined, "--timeout\x0090") {
		t.Fatalf("expected --timeout close to 90, got %q", gotArgs)
	}
}

func TestArondoEmptyTranscription(t *testing.T) {
	client := newTestArondoClient(ArondoConfig{}, func(ctx context.Context, binary string, args, env []string) ([]byte, []byte, error) {
		return arondoJSON(t, "<ocr_text></ocr_text>"), nil, nil
	})
	text, err := client.RecognizeImage(context.Background(), []byte("x"), "a.jpg", "")
	if err != nil || text != "" {
		t.Fatalf("expected empty text and no error, got %q, %v", text, err)
	}
}

func TestArondoErrors(t *testing.T) {
	cases := map[string]func(ctx context.Context, binary string, args, env []string) ([]byte, []byte, error){
		"cli failure": func(ctx context.Context, binary string, args, env []string) ([]byte, []byte, error) {
			return nil, []byte("no runner available"), errors.New("exit status 1")
		},
		"invalid json": func(ctx context.Context, binary string, args, env []string) ([]byte, []byte, error) {
			return []byte("not json"), nil, nil
		},
		"missing tags": func(ctx context.Context, binary string, args, env []string) ([]byte, []byte, error) {
			return arondoJSON(t, "I cannot read this image."), nil, nil
		},
		"truncated reply": func(ctx context.Context, binary string, args, env []string) ([]byte, []byte, error) {
			return arondoJSON(t, "<ocr_text>partial"), nil, nil
		},
	}
	for name, run := range cases {
		t.Run(name, func(t *testing.T) {
			client := newTestArondoClient(ArondoConfig{}, run)
			if _, err := client.RecognizeImage(context.Background(), []byte("x"), "a.jpg", ""); err == nil {
				t.Fatal("expected error")
			}
		})
	}

	client := newTestArondoClient(ArondoConfig{}, func(ctx context.Context, binary string, args, env []string) ([]byte, []byte, error) {
		return nil, []byte("no runner available"), errors.New("exit status 1")
	})
	_, err := client.RecognizeImage(context.Background(), []byte("x"), "a.jpg", "")
	if !strings.Contains(err.Error(), "no runner available") {
		t.Fatalf("stderr should be part of the error, got %v", err)
	}
}

func TestArondoDisabled(t *testing.T) {
	for name, cfg := range map[string]ArondoConfig{
		"no server": {Binary: "sh", ClientToken: "t"},
		"no token":  {Binary: "sh", Server: "http://x"},
		"no binary": {Binary: "definitely-not-an-installed-binary", Server: "http://x", ClientToken: "t"},
	} {
		t.Run(name, func(t *testing.T) {
			client := NewArondoClient(cfg)
			if client.Enabled() {
				t.Fatal("client must be disabled")
			}
			if _, err := client.RecognizeImage(context.Background(), []byte("x"), "a.jpg", ""); err != ErrNotConfigured {
				t.Fatalf("expected ErrNotConfigured, got %v", err)
			}
		})
	}
	var nilClient *ArondoClient
	if nilClient.Enabled() {
		t.Fatal("nil client must be disabled")
	}
}
