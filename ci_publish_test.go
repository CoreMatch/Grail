package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"Grail/internal/client"
	"Grail/internal/model"
)

func writeArtifactFile(t *testing.T, content string) builtArtifact {
	t.Helper()
	path := filepath.Join(t.TempDir(), "hrpauth")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	digest, size, err := digestFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return builtArtifact{Resource: "hrpauth", Platform: "linux-amd64", Path: path, Digest: digest, Size: size}
}

func publishClient(t *testing.T, origin *fakeOrigin) *client.Client {
	t.Helper()
	cl := client.New("https://origin.test").WithBearer("publish-token")
	cl.HTTP.Transport = origin
	return cl
}

// readClient 是回读用的读凭据客户端（resolve 端点要求 dist read）。
func readClient(t *testing.T, origin *fakeOrigin) *client.Client {
	t.Helper()
	cl := client.New("https://origin.test").WithBearer("read-token")
	cl.HTTP.Transport = origin
	return cl
}

func TestPublishProjectUploadsSignsAndReadsBack(t *testing.T) {
	origin := newFakeOrigin(t)
	artifact := writeArtifactFile(t, "compiled artifact")

	refs, err := publishProject(t.Context(), publishClient(t, origin), readClient(t, origin), "hrpauth", "release", "ci-1", "abc123", []builtArtifact{artifact}, nil)
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	if len(refs) != 1 {
		t.Fatalf("expected one artifact reference, got %+v", refs)
	}
	ref := refs[0]
	if ref.Project != "hrpauth" || ref.Channel != "release" || ref.Version != "ci-1" ||
		ref.Resource != "hrpauth" || ref.Platform != "linux-amd64" ||
		ref.Digest != artifact.Digest || ref.Size != artifact.Size {
		t.Fatalf("unexpected artifact reference: %+v", ref)
	}

	calls, uploads, publishes, _ := origin.snapshot()
	if len(uploads) != 1 || uploads[0] != artifact.Digest {
		t.Fatalf("the blob must be uploaded once with its digest: %v", uploads)
	}
	if len(publishes) != 1 {
		t.Fatalf("expected one version publish, got %d", len(publishes))
	}
	published := publishes[0]
	if published.Version != "ci-1" || published.Provenance.Builder != ciBuilder || published.Provenance.Commit != "abc123" ||
		published.Provenance.BuiltAt == "" || len(published.Resources) != 1 || published.Resources[0].Digest != artifact.Digest {
		t.Fatalf("unexpected publish request: %+v", published)
	}
	want := []string{
		"POST /v1/blobs",
		"POST /v1/projects/hrpauth/channels/release/versions",
		"GET /v1/projects/hrpauth/channels/release/resolve",
	}
	if strings.Join(calls, "|") != strings.Join(want, "|") {
		t.Fatalf("unexpected call order:\n got %v\nwant %v", calls, want)
	}
}

func TestPublishProjectFailsWhenReadBackIsUnavailable(t *testing.T) {
	origin := newFakeOrigin(t)
	origin.readBackStatus = 404
	_, err := publishProject(t.Context(), publishClient(t, origin), readClient(t, origin), "hrpauth", "release", "ci-1", "abc123",
		[]builtArtifact{writeArtifactFile(t, "compiled artifact")}, nil)
	if err == nil || !strings.Contains(err.Error(), "cannot be read back") {
		t.Fatalf("a delivery must not reference an unconfirmed artifact, got %v", err)
	}
}

func TestReusableArtifactsRejectsUnusableVersions(t *testing.T) {
	declared := []artifactConfig{
		{Resource: strPtr("hrpauth"), Path: strPtr("dist/hrpauth"), Platform: strPtr("linux-amd64")},
	}
	good := []model.PublishResource{{Name: "hrpauth", Platform: "linux-amd64", Digest: digestBytes([]byte("x")), Size: 1}}
	cases := map[string]struct {
		resources []model.PublishResource
		yanked    bool
		grace     bool
		want      string
	}{
		"usable":       {resources: good},
		"yanked":       {resources: good, yanked: true, want: "not selectable"},
		"in grace":     {resources: good, grace: true, want: "not selectable"},
		"missing":      {resources: []model.PublishResource{{Name: "hrpauth", Platform: "windows-amd64", Digest: digestBytes([]byte("x")), Size: 1}}, want: "does not publish hrpauth on linux-amd64"},
		"no resources": {resources: nil, want: "does not publish hrpauth on linux-amd64"},
		"empty digest": {resources: []model.PublishResource{{Name: "hrpauth", Platform: "linux-amd64", Size: 1}}, want: "does not publish hrpauth on linux-amd64"},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			origin := newFakeOrigin(t)
			origin.seedState("hrpauth", "release", "ci-1", test.resources, test.yanked, test.grace)
			resolved, err := lookupIdentity(t.Context(), publishClient(t, origin), "hrpauth", "release", "ci-1")
			if err != nil || resolved == nil {
				t.Fatalf("seeded version must resolve: %+v %v", resolved, err)
			}
			refs, err := reusableArtifacts(resolved, "hrpauth", "release", declared)
			if test.want == "" {
				if err != nil || len(refs) != 1 || refs[0].Digest != good[0].Digest || refs[0].Version != "ci-1" {
					t.Fatalf("expected a usable artifact reference, got %+v %v", refs, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("expected %q, got %v", test.want, err)
			}
		})
	}
}

func TestLookupIdentityDistinguishesMissingFromFailure(t *testing.T) {
	origin := newFakeOrigin(t)
	resolved, err := lookupIdentity(t.Context(), publishClient(t, origin), "hrpauth", "release", "ci-1")
	if err != nil || resolved != nil {
		t.Fatalf("an unpublished identity must be a clean 'no change': %+v %v", resolved, err)
	}

	origin.resolveStatus = 503
	if _, err := lookupIdentity(t.Context(), publishClient(t, origin), "hrpauth", "release", "ci-1"); err == nil ||
		!strings.Contains(err.Error(), "query published build identity") {
		t.Fatalf("a remote failure must be explicit, got %v", err)
	}
}
