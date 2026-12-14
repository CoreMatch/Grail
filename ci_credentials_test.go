package main

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"Grail/internal/client"
)

func TestCredentialStoreRoundTrip(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	var want storedCredentials
	want.set(credPublish, "p-token")
	want.set(credDeploy, "d-token")
	if err := saveStoredCredentials(want); err != nil {
		t.Fatalf("save: %v", err)
	}
	path, err := credentialsPath()
	if err != nil {
		t.Fatalf("path: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("credentials file must be 0600, got %o", perm)
	}
	store, err := loadStoredCredentials()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if store.get(credPublish) != "p-token" || store.get(credDeploy) != "d-token" || store.get(credRead) != "" {
		t.Fatalf("round trip mismatch: %+v", store)
	}
	// env 显式值优先于凭据库；清空后回落到库。
	t.Setenv("GRAIL_PUBLISH_TOKEN", "env-token")
	if got := peekCredential(credPublish); got != "env-token" {
		t.Fatalf("env must win, got %q", got)
	}
	t.Setenv("GRAIL_PUBLISH_TOKEN", "")
	if got := peekCredential(credPublish); got != "p-token" {
		t.Fatalf("store fallback expected, got %q", got)
	}
	// 空值即清除。
	if err := persistCredential(credPublish, ""); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if got := peekCredential(credPublish); got != "" {
		t.Fatalf("cleared entry must read back empty, got %q", got)
	}
}

func TestResolveCredentialNonInteractiveFails(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if _, err := resolveCredential(credRead, ""); err == nil || !strings.Contains(err.Error(), "grail login") {
		t.Fatalf("non-interactive miss must point at `grail login`, got %v", err)
	}
}

func TestParseCIOptionsAll(t *testing.T) {
	opts, err := parseCIOptions([]string{"all"})
	if err != nil || opts == nil {
		t.Fatalf("grail ci all must parse: %v", err)
	}
	if !opts.All || !opts.Wait || !opts.Approve || opts.Environment != "production" || opts.Mode != modePublish {
		t.Fatalf("all forces production publish with wait+approve: %+v", opts)
	}
	if opts, err := parseCIOptions([]string{"all", "--environment", "staging", "--validate-only"}); err != nil ||
		opts.Environment != "staging" || opts.Wait || opts.Approve || opts.Mode != modeValidate {
		t.Fatalf("validate-only all keeps flags untouched: %v %+v", err, opts)
	}
	for _, args := range [][]string{
		{"all", "--config", "delivery.yaml"},
		{"all", "--project", "x"},
		{"all", "--delivery-id", "d-1"},
		{"everything"},
	} {
		if _, err := parseCIOptions(args); err == nil {
			t.Fatalf("%v must be rejected", args)
		}
	}
	if opts, err := parseCIOptions([]string{"--config", "delivery.yaml", "--environment", "production", "--approve"}); err != nil || !opts.Approve || !opts.Wait {
		t.Fatalf("--approve must imply --wait: %v %+v", err, opts)
	}
}

func TestDiscoverDeliveryConfigs(t *testing.T) {
	root := t.TempDir()
	for _, rel := range []string{
		"delivery.yaml",         // 深度 1
		"a/delivery.yaml",       // 深度 2
		"a/b/c/delivery.yaml",   // 深度 4：超出 maxDepth=3
		"b/c/delivery.yaml",     // 深度 3
		".hidden/delivery.yaml", // 隐藏目录跳过
		"c/delivery.yml",        // 非 delivery.yaml 忽略
	} {
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(path, []byte("{}\n"), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	found, err := discoverDeliveryConfigs(root, ciAllMaxDepth)
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	var rel []string
	for _, path := range found {
		r, err := filepath.Rel(root, path)
		if err != nil {
			t.Fatalf("rel: %v", err)
		}
		rel = append(rel, filepath.ToSlash(r))
	}
	want := []string{"a/delivery.yaml", "b/c/delivery.yaml", "delivery.yaml"}
	if strings.Join(rel, ",") != strings.Join(want, ",") {
		t.Fatalf("unexpected discovery %v, want %v", rel, want)
	}
}

func TestHasDesired(t *testing.T) {
	cfg := &deliveryConfig{Projects: map[string]*projectConfig{
		"pure":  {},
		"svc":   {Desired: &desiredConfig{}},
		"other": {},
	}}
	if hasDesired(cfg, []string{"pure", "other"}) {
		t.Fatal("artifact-only selection must not count as deliverable")
	}
	if !hasDesired(cfg, []string{"pure", "svc"}) {
		t.Fatal("one desired project makes the selection deliverable")
	}
}

func TestAuthRejectedClassification(t *testing.T) {
	rejected := &client.HTTPError{Method: http.MethodGet, Path: "/v1/x", Status: http.StatusForbidden, Credential: credRead}
	if kind, ok := client.AuthRejected(fmt.Errorf("submit failed: %w", rejected)); !ok || kind != credRead {
		t.Fatalf("wrapping must preserve the classification, got %q %t", kind, ok)
	}
	if kind, ok := client.AuthRejected(rejected); !ok || kind != credRead {
		t.Fatalf("403 must be classified as auth rejection for %s", credRead)
	}
	notFound := &client.HTTPError{Status: http.StatusNotFound, Credential: credDeploy}
	if _, ok := client.AuthRejected(notFound); ok {
		t.Fatal("404 must not be an auth rejection")
	}
	if _, ok := client.AuthRejected(errors.New("plain")); ok {
		t.Fatal("plain errors are not auth rejections")
	}
}
