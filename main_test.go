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
	t.Setenv("GRAIL_PUBLISH_TOKEN", "test-token")
	file := filepath.Join(t.TempDir(), "demo")
	if err := os.WriteFile(file, []byte("compiled artifact"), 0o600); err != nil {
		t.Fatal(err)
	}

	var uploadedDigest string
	calls := 0
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		calls++
		if req.Method != http.MethodPost || req.Header.Get("Authorization") != "Bearer test-token" {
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
	if err != nil || calls != 2 {
		t.Fatalf("publish result: %v, HTTP calls: %d", err, calls)
	}
}
