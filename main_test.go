package main

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"Grail/internal/model"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestRunPublishesSignedRelease(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir()) // 隔离本机真实凭据库，保持测试 hermetic
	t.Setenv("GRAIL_PUBLISH_TOKEN", "test-token")
	file := filepath.Join(t.TempDir(), "demo")
	if err := os.WriteFile(file, []byte("compiled artifact"), 0o600); err != nil {
		t.Fatal(err)
	}

	var uploadedDigest string
	calls := 0
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Body != nil {
			defer req.Body.Close()
		}
		calls++
		if req.Header.Get("Authorization") != "Bearer test-token" {
			t.Fatalf("unexpected credentials: %s %s", req.Method, req.URL)
		}
		if req.Method == http.MethodGet {
			if req.URL.Path != "/v1/projects/demo/channels/release/resolve" || req.URL.Query().Get("version") != "latest" {
				t.Fatalf("unexpected resolve request: %s", req.URL)
			}
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("{}")), Request: req}, nil
		}
		if req.Method != http.MethodPost {
			t.Fatalf("unexpected upload request: %s %s", req.Method, req.URL)
		}
		response := "{}"
		switch req.URL.Path {
		case "/v1/blobs":
			data, err := io.ReadAll(req.Body)
			if err != nil || string(data) != "compiled artifact" {
				t.Fatalf("upload body: %q, %v", data, err)
			}
			uploadedDigest = req.Header.Get("X-Grail-Digest")
		case "/v1/projects/demo/channels/release/versions":
			var publish model.PublishRequest
			if err := json.NewDecoder(req.Body).Decode(&publish); err != nil {
				t.Fatal(err)
			}
			if uploadedDigest == "" || len(publish.Resources) != 1 || publish.Resources[0].Digest != uploadedDigest ||
				publish.Version != "1.0" || publish.Provenance.Commit != "abc123" ||
				publish.Provenance.DerivedFrom == nil || publish.Provenance.DerivedFrom.Version != "0.9" {
				t.Fatalf("unexpected publish request: %+v", publish)
			}
			response = `{"project":"demo","channel":"release","version":"1.0","seq":1,"signature":{"key_id":"demo-1","alg":"ed25519","value":"signature"}}`
		default:
			t.Fatalf("unexpected endpoint: %s", req.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(response)), Request: req}, nil
	})
	err := run(t.Context(), []string{
		"--base-url", "https://origin.test", "--project", "demo", "--channel", "release", "--version", "1.0",
		"--resource", "demo:linux-amd64:" + file, "--commit", "abc123", "--derived-channel", "candidate", "--derived-version", "0.9",
	}, transport)
	if err != nil || calls != 3 {
		t.Fatalf("publish result: %v, HTTP calls: %d", err, calls)
	}
}

func publishArgs(file string, extra ...string) []string {
	args := []string{
		"--base-url", "https://origin.test", "--project", "demo", "--channel", "ci", "--version", "1.0",
		"--resource", "demo:linux-amd64:" + file, "--commit", "abc123",
	}
	return append(args, extra...)
}

func writeArtifact(t *testing.T) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "demo")
	if err := os.WriteFile(file, []byte("compiled artifact"), 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

func TestRunSkipsSameCommit(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GRAIL_PUBLISH_TOKEN", "test-token")
	t.Setenv("GRAIL_READ_TOKEN", "read-token")
	file := writeArtifact(t)
	calls := 0
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Body != nil {
			defer req.Body.Close()
		}
		calls++
		if req.Method != http.MethodGet || req.URL.Path != "/v1/projects/demo/channels/ci/resolve" {
			t.Fatalf("expected only a resolve call, got %s %s", req.Method, req.URL)
		}
		if req.Header.Get("Authorization") != "Bearer read-token" {
			t.Fatalf("resolve must use GRAIL_READ_TOKEN, got %q", req.Header.Get("Authorization"))
		}
		body := `{"project":"demo","channel":"ci","version":"0.9","provenance":{"commit":"abc123"}}`
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})
	if err := run(t.Context(), publishArgs(file), transport); err != nil {
		t.Fatalf("skip result: %v", err)
	}
	if calls != 1 {
		t.Fatalf("expected 1 resolve call, got %d", calls)
	}
}

func TestRunForcePublishesSameCommit(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GRAIL_PUBLISH_TOKEN", "test-token")
	file := writeArtifact(t)
	calls := 0
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Body != nil {
			defer req.Body.Close()
		}
		calls++
		if req.Method == http.MethodGet {
			t.Fatalf("--force must not resolve latest: %s", req.URL)
		}
		response := "{}"
		if req.URL.Path == "/v1/projects/demo/channels/ci/versions" {
			response = `{"project":"demo","channel":"ci","version":"1.0","signature":{"key_id":"demo-1","alg":"ed25519","value":"signature"}}`
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(response)), Request: req}, nil
	})
	if err := run(t.Context(), publishArgs(file, "--force"), transport); err != nil {
		t.Fatalf("force publish result: %v", err)
	}
	if calls != 2 {
		t.Fatalf("expected blob+publish calls, got %d", calls)
	}
}

func TestRunResolveErrorFailsExplicitly(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GRAIL_PUBLISH_TOKEN", "test-token")
	file := writeArtifact(t)
	calls := 0
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Body != nil {
			defer req.Body.Close()
		}
		calls++
		if req.Method != http.MethodGet {
			t.Fatalf("must not upload when resolve fails: %s %s", req.Method, req.URL)
		}
		return &http.Response{StatusCode: http.StatusInternalServerError, Body: io.NopCloser(strings.NewReader(`{"error":"boom"}`)), Request: req}, nil
	})
	err := run(t.Context(), publishArgs(file), transport)
	if err == nil || !strings.Contains(err.Error(), "commit dedup") {
		t.Fatalf("expected explicit dedup failure, got %v", err)
	}
	if calls != 1 {
		t.Fatalf("expected 1 resolve call, got %d", calls)
	}
}
