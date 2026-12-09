package main

import (
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

const verifyArtifact = "compiled artifact"

func verifyDigest() string {
	return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(verifyArtifact)))
}

func manifestResponse(digest string, size int64) string {
	return fmt.Sprintf(`{"project":"demo","channel":"release","version":"1.0","seq":7,
		"resources":[{"name":"demo","platform":"linux-amd64","digest":%q,"size":%d,"url":"/demo/release/1.0/linux-amd64"}],
		"provenance":{"commit":"abc123"},
		"signature":{"key_id":"demo-1","alg":"ed25519","value":"signature"}}`, digest, size)
}

func verifyTransport(t *testing.T, manifest string, body string) roundTripFunc {
	t.Helper()
	return func(req *http.Request) (*http.Response, error) {
		if req.Body != nil {
			defer req.Body.Close()
		}
		respond := func(status int, payload string) (*http.Response, error) {
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(payload)), Request: req}, nil
		}
		switch {
		case req.URL.Path == "/v1/projects/demo/channels/release/resolve":
			if req.URL.Query().Get("version") != "1.0" {
				t.Fatalf("resolve must pin the published version, got %s", req.URL)
			}
			if req.Header.Get("Authorization") != "Bearer read-token" {
				t.Fatalf("read back must use the read token, got %q", req.Header.Get("Authorization"))
			}
			return respond(http.StatusOK, manifest)
		case req.URL.Path == "/demo/release/1.0/linux-amd64":
			return respond(http.StatusOK, body)
		default:
			t.Fatalf("unexpected endpoint: %s %s", req.Method, req.URL)
			return nil, nil
		}
	}
}

func TestVerifyReleaseMatchesCanonicalDownload(t *testing.T) {
	digest := verifyDigest()
	report := verifyRelease(t.Context(), "https://origin.test", "demo", "release", "1.0", "read-token",
		verifyTransport(t, manifestResponse(digest, int64(len(verifyArtifact))), verifyArtifact), nil)
	if !report.OK || report.Error != "" || report.Seq != 7 {
		t.Fatalf("expected a clean verification, got %+v", report)
	}
	if len(report.Resources) != 1 || !report.Resources[0].Matched || report.Resources[0].Error != "" {
		t.Fatalf("expected the resource to match, got %+v", report.Resources)
	}
}

func TestVerifyReleaseReportsDigestMismatch(t *testing.T) {
	report := verifyRelease(t.Context(), "https://origin.test", "demo", "release", "1.0", "read-token",
		verifyTransport(t, manifestResponse(verifyDigest(), int64(len(verifyArtifact))), "tampered bytes"), nil)
	if report.OK || len(report.Resources) != 1 || report.Resources[0].Matched {
		t.Fatalf("expected a failed verification, got %+v", report)
	}
	if !strings.Contains(report.Resources[0].Error, "digest mismatch") {
		t.Fatalf("expected a digest mismatch reason, got %q", report.Resources[0].Error)
	}
}

func TestVerifyReleaseReportsUnreadableManifest(t *testing.T) {
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("{}")), Request: req}, nil
	})
	report := verifyRelease(t.Context(), "https://origin.test", "demo", "release", "1.0", "read-token", transport, nil)
	if report.OK || report.Error == "" || len(report.Resources) != 0 {
		t.Fatalf("expected a manifest read failure, got %+v", report)
	}
}

func TestInspectLatestWithoutSelectableVersion(t *testing.T) {
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Query().Get("version") != "latest" {
			t.Fatalf("expected a latest resolve, got %s", req.URL)
		}
		return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("{}")), Request: req}, nil
	})
	info, err := inspectLatest(t.Context(), "https://origin.test", "demo", "release", "read-token", transport)
	if err != nil || info != nil {
		t.Fatalf("expected no latest version, got %+v, %v", info, err)
	}
}

func TestInspectLatestSummarisesManifest(t *testing.T) {
	digest := verifyDigest()
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(manifestResponse(digest, int64(len(verifyArtifact))))),
			Request:    req,
		}, nil
	})
	info, err := inspectLatest(t.Context(), "https://origin.test", "demo", "release", "read-token", transport)
	if err != nil || info == nil {
		t.Fatalf("expected latest info, got %+v, %v", info, err)
	}
	if info.Version != "1.0" || info.Commit != "abc123" || len(info.Resources) != 1 || info.Resources[0].Digest != digest {
		t.Fatalf("unexpected latest info: %+v", info)
	}
}

func TestEquivalentCommandCoversEveryFlag(t *testing.T) {
	command := equivalentCommand(publishInput{
		BaseURL: "https://origin.test", Project: "demo", Channel: "candidate", Version: "1.0",
		Builder: "ci:github-actions", Commit: "abc123",
		DerivedChannel: "ci", DerivedVersion: "0.9", DerivedNote: "fix",
		SameContent: true, Force: true,
		Resources: []localResource{{Name: "demo", Platform: "linux-amd64", Path: "/tmp/my builds/demo"}},
	})
	want := "grail --base-url https://origin.test --project demo --channel candidate --version 1.0 " +
		"--builder ci:github-actions --commit abc123 --derived-channel ci --derived-version 0.9 --derived-note fix " +
		"--resource 'demo:linux-amd64:/tmp/my builds/demo' --same-content --force"
	if command != want {
		t.Fatalf("unexpected command:\n got %s\nwant %s", command, want)
	}
}

func TestEquivalentCommandOmitsEmptyFlags(t *testing.T) {
	command := equivalentCommand(publishInput{
		BaseURL: "https://origin.test", Project: "demo", Channel: "ci", Version: "1.0",
		Resources: []localResource{{Name: "demo", Platform: "linux-amd64", Path: "dist/demo"}},
	})
	want := "grail --base-url https://origin.test --project demo --channel ci --version 1.0 --resource demo:linux-amd64:dist/demo"
	if command != want {
		t.Fatalf("unexpected command:\n got %s\nwant %s", command, want)
	}
}
