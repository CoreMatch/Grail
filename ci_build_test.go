package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func buildTestProject(build, check []string, env map[string]string) *projectConfig {
	return &projectConfig{Build: &buildConfig{
		Check: check,
		Build: build,
		Env:   env,
		Artifacts: []artifactConfig{
			{Resource: strPtr("hrpauth"), Path: strPtr("dist/hrpauth"), Platform: strPtr("linux-amd64")},
		},
		Platforms: []string{"linux-amd64"},
	}}
}

func TestBuildProjectProducesDeclaredArtifacts(t *testing.T) {
	dir := t.TempDir()
	project := buildTestProject(
		[]string{"mkdir -p dist && printf %s \"$GREETING\" > dist/hrpauth"},
		[]string{"test -d ."},
		map[string]string{"GREETING": "artifact"},
	)
	var out bytes.Buffer
	artifacts, err := buildProject(t.Context(), project, dir, &out)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if len(artifacts) != 1 {
		t.Fatalf("expected one artifact, got %+v", artifacts)
	}
	artifact := artifacts[0]
	if artifact.Resource != "hrpauth" || artifact.Platform != "linux-amd64" || artifact.Size != int64(len("artifact")) {
		t.Fatalf("unexpected artifact: %+v", artifact)
	}
	if artifact.Digest != digestBytes([]byte("artifact")) {
		t.Fatalf("digest must cover the produced bytes, got %s", artifact.Digest)
	}
	if !strings.HasPrefix(artifact.Path, dir) {
		t.Fatalf("artifact path must resolve inside the repo, got %s", artifact.Path)
	}
	if !strings.Contains(out.String(), "check[1]") || !strings.Contains(out.String(), "build[1]") {
		t.Fatalf("expected per-command progress, got %q", out.String())
	}
}

func TestCheckFailureStopsBeforeBuild(t *testing.T) {
	dir := t.TempDir()
	project := buildTestProject(
		[]string{"mkdir -p dist && printf artifact > dist/hrpauth"},
		[]string{"printf 'vet says no' >&2; exit 3"},
		nil,
	)
	var out bytes.Buffer
	_, err := buildProject(t.Context(), project, dir, &out)
	if err == nil || !errors.Is(err, errCheckFailed) {
		t.Fatalf("expected a check failure, got %v", err)
	}
	if !strings.Contains(err.Error(), "vet says no") {
		t.Fatalf("the failure must carry the command output, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "dist", "hrpauth")); statErr == nil {
		t.Fatal("a failed check must not run the build")
	}
}

func TestBuildFailureIsReportedWithOutput(t *testing.T) {
	dir := t.TempDir()
	project := buildTestProject(
		[]string{"printf 'compiler error' >&2; exit 1", "printf artifact > dist/hrpauth"},
		nil, nil,
	)
	_, err := buildProject(t.Context(), project, dir, nil)
	if err == nil || errors.Is(err, errCheckFailed) {
		t.Fatalf("expected a build failure, got %v", err)
	}
	if !strings.Contains(err.Error(), "compiler error") || !strings.Contains(err.Error(), "build 1") {
		t.Fatalf("expected the failing command and its output, got %v", err)
	}
}

func TestMissingArtifactIsReported(t *testing.T) {
	dir := t.TempDir()
	project := buildTestProject([]string{"true"}, nil, nil)
	_, err := buildProject(t.Context(), project, dir, nil)
	if err == nil || !strings.Contains(err.Error(), "hrpauth (linux-amd64)") {
		t.Fatalf("a missing artifact must name the resource and platform, got %v", err)
	}
}

func TestBuildRunsInRepoDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "marker"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	project := buildTestProject([]string{"mkdir -p dist && cp marker dist/hrpauth"}, nil, nil)
	artifacts, err := buildProject(t.Context(), project, dir, nil)
	if err != nil || artifacts[0].Size != 1 {
		t.Fatalf("commands must run in the repo directory: %+v %v", artifacts, err)
	}
}

func TestEnvPairsIsSorted(t *testing.T) {
	pairs := envPairs(map[string]string{"GOOS": "linux", "CGO_ENABLED": "0"})
	if strings.Join(pairs, " ") != "CGO_ENABLED=0 GOOS=linux" {
		t.Fatalf("unexpected pairs: %v", pairs)
	}
}
