package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// validDeliveryYAML 是一份完整的交付配置样例（两个跨仓项目、一组一环境）。
const validDeliveryYAML = `
projects:
  hrpauth:
    repo: ../hrpauth/Armorial-Core
    service_id: hrpauth-core
    grail_project: hrpauth
    channel: release
    build:
      check: ["go vet ./..."]
      build: ["go build -o dist/hrpauth ."]
      env: {CGO_ENABLED: "0", GOOS: linux, GOARCH: amd64}
      platforms: [linux-amd64]
      artifacts:
        - resource: hrpauth
          path: dist/hrpauth
          platform: linux-amd64
    depends_on: []
    desired:
      manager: aapanel
      install_root: /www/wwwroot/armorial/hrpauth
      work_dir: ""
      binary_name: hrpauth
      panel_name: hrpauth
      ports: [{name: http, port: 2778}]
      domains: [auth.example]
      health: {kind: http, target: /healthz, expect_status: 200}
      config_refs: []
    migrations: []
    constraints:
      baseline: ""
      change_scope: [binary]
      required_capabilities: [read, stop, start]
      verification: []
      approval_required: false
  haygg:
    repo: ../hrpauth/HRPAuth-Yggdrasil-API
    service_id: hrpauth-yggdrasil
    grail_project: haygg
    channel: release
    build:
      check: []
      build: ["go build -o dist/haygg ."]
      platforms: [linux-amd64]
      artifacts:
        - resource: haygg
          path: dist/haygg
          platform: linux-amd64
    depends_on: [hrpauth]
    desired:
      manager: aapanel
      install_root: /www/wwwroot/armorial/haygg
      binary_name: haygg
      panel_name: haygg
      ports: [{name: http, port: 2779}]
      health: {kind: http, target: /healthz, expect_status: 200}
    constraints:
      change_scope: [binary]
      required_capabilities: [read, stop, start]
      approval_required: true
groups:
  backend: [hrpauth, haygg]
environments:
  production:
    grail_base_url: https://artifacts.example.com
    cupbearer_base_url: https://deploy.example.com
    env_manifest: deploy/production.yaml
`

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "delivery.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func loadConfig(t *testing.T, body string) (*deliveryConfig, string) {
	t.Helper()
	cfg, baseDir, digest, err := loadDeliveryConfig(writeConfig(t, body))
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if !strings.HasPrefix(digest, "sha256:") || len(digest) != len("sha256:")+64 {
		t.Fatalf("unexpected config digest: %q", digest)
	}
	if err := cfg.validate(true); err != nil {
		t.Fatalf("validate config: %v", err)
	}
	return cfg, baseDir
}

func TestLoadDeliveryConfigAcceptsFullConfig(t *testing.T) {
	cfg, baseDir := loadConfig(t, validDeliveryYAML)
	project := cfg.Projects["hrpauth"]
	if project == nil || *project.ServiceID != "hrpauth-core" || *project.Channel != "release" {
		t.Fatalf("unexpected project: %+v", project)
	}
	if project.Build.Env["CGO_ENABLED"] != "0" || len(project.Build.Artifacts) != 1 {
		t.Fatalf("unexpected build recipe: %+v", project.Build)
	}
	if got := resolveRelative(baseDir, *project.Repo); !filepath.IsAbs(got) || !strings.HasSuffix(got, "hrpauth/Armorial-Core") {
		t.Fatalf("repo must resolve relative to the config file, got %q", got)
	}
	env, err := cfg.environment("production")
	if err != nil || *env.GrailBaseURL != "https://artifacts.example.com" || env.CupbearerBaseURL != "https://deploy.example.com" {
		t.Fatalf("unexpected environment: %+v %v", env, err)
	}
}

func TestLoadDeliveryConfigRejectsUnknownFields(t *testing.T) {
	nested := strings.Replace(validDeliveryYAML, "    channel: release\n", "    channel: release\n    channell: typo\n", 1)
	if _, _, _, err := loadDeliveryConfig(writeConfig(t, nested)); err == nil || !strings.Contains(err.Error(), "channell") {
		t.Fatalf("expected a parse error for the unknown project field, got %v", err)
	}
	top := validDeliveryYAML + "unknown: 1\n"
	if _, _, _, err := loadDeliveryConfig(writeConfig(t, top)); err == nil || !strings.Contains(err.Error(), "unknown") {
		t.Fatalf("expected a parse error for the unknown top-level key, got %v", err)
	}
	twoDocs := validDeliveryYAML + "---\nprojects: {}\n"
	if _, _, _, err := loadDeliveryConfig(writeConfig(t, twoDocs)); err == nil || !strings.Contains(err.Error(), "exactly one YAML document") {
		t.Fatalf("expected a single-document error, got %v", err)
	}
}

// loadAndValidate 解析并校验配置；解析期错误（未知字段、类型不符）与
// 校验期错误（缺必填、引用不存在）都算作配置错误。
func loadAndValidate(t *testing.T, body string, deliver bool) error {
	t.Helper()
	cfg, _, _, err := loadDeliveryConfig(writeConfig(t, body))
	if err != nil {
		return err
	}
	return cfg.validate(deliver)
}

func TestValidateRejectsMissingRequiredFields(t *testing.T) {
	hrpauthBuild := "    build:\n" +
		"      check: [\"go vet ./...\"]\n" +
		"      build: [\"go build -o dist/hrpauth .\"]\n" +
		"      env: {CGO_ENABLED: \"0\", GOOS: linux, GOARCH: amd64}\n" +
		"      platforms: [linux-amd64]\n" +
		"      artifacts:\n" +
		"        - resource: hrpauth\n" +
		"          path: dist/hrpauth\n" +
		"          platform: linux-amd64\n"
	cases := map[string]struct {
		body string
		want string
	}{
		"missing channel":       {strings.Replace(validDeliveryYAML, "    channel: release\n", "", 1), "channel is required"},
		"missing build":         {strings.Replace(validDeliveryYAML, hrpauthBuild, "", 1), "build is required"},
		"missing approval flag": {strings.Replace(validDeliveryYAML, "      approval_required: true\n", "", 1), "approval_required is required"},
		"missing health":        {strings.Replace(validDeliveryYAML, "      health: {kind: http, target: /healthz, expect_status: 200}\n", "", 1), "health is required"},
		"unknown group member":  {strings.Replace(validDeliveryYAML, "  backend: [hrpauth, haygg]", "  backend: [hrpauth, nope]", 1), `references unknown project "nope"`},
		"unknown dependency":    {strings.Replace(validDeliveryYAML, "    depends_on: [hrpauth]", "    depends_on: [ghost]", 1), `references unknown project "ghost"`},
		"bad port":              {strings.Replace(validDeliveryYAML, "port: 2778", "port: 70000", 1), "out of range"},
		"undeclared platform":   {strings.Replace(validDeliveryYAML, "          platform: linux-amd64\n    depends_on: []", "          platform: darwin-arm64\n    depends_on: []", 1), "is not declared in platforms"},
		"missing artifact": {strings.Replace(validDeliveryYAML,
			"      platforms: [linux-amd64]\n      artifacts:\n        - resource: haygg\n          path: dist/haygg\n          platform: linux-amd64\n",
			"      platforms: [linux-amd64]\n      artifacts: []\n", 1), "artifacts must list at least one artifact"},
		"bad origin":           {strings.Replace(validDeliveryYAML, "grail_base_url: https://artifacts.example.com", "grail_base_url: ftp://artifacts.example.com", 1), "must be an HTTP(S) origin URL"},
		"duplicate service id": {strings.Replace(validDeliveryYAML, "    service_id: hrpauth-yggdrasil", "    service_id: hrpauth-core", 1), "is already used by"},
		"duplicate key":        {strings.Replace(validDeliveryYAML, "    channel: release\n", "    channel: release\n    channel: ci\n", 1), "already defined"},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			err := loadAndValidate(t, test.body, true)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("expected %q, got %v", test.want, err)
			}
		})
	}
}

func TestValidateRequiresTopologyOnlyWhenDelivering(t *testing.T) {
	body := strings.Replace(validDeliveryYAML, "    desired:\n      manager: aapanel\n      install_root: /www/wwwroot/armorial/haygg\n      binary_name: haygg\n      panel_name: haygg\n      ports: [{name: http, port: 2779}]\n      health: {kind: http, target: /healthz, expect_status: 200}\n", "", 1)
	body = strings.Replace(body, "    constraints:\n      change_scope: [binary]\n      required_capabilities: [read, stop, start]\n      approval_required: true\n", "", 1)
	body = strings.Replace(body, "    env_manifest: deploy/production.yaml\n", "", 1)
	if err := loadAndValidate(t, body, false); err != nil {
		t.Fatalf("publish-only mode must not require topology: %v", err)
	}
	err := loadAndValidate(t, body, true)
	for _, want := range []string{"desired is required", "constraints is required", "env_manifest is required"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("expected %q, got %v", want, err)
		}
	}
}

func TestValidateRejectsDependencyCycle(t *testing.T) {
	body := strings.Replace(validDeliveryYAML, "    depends_on: []\n", "    depends_on: [haygg]\n", 1)
	cfg, _, _, err := loadDeliveryConfig(writeConfig(t, body))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	err = cfg.validate(true)
	if err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("expected a cycle error, got %v", err)
	}
	if !strings.Contains(err.Error(), "hrpauth -> haygg -> hrpauth") && !strings.Contains(err.Error(), "haygg -> hrpauth -> haygg") {
		t.Fatalf("the cycle must name every participant, got %v", err)
	}
}

func TestResolveSelectionOrdersDependenciesAndPinsTransitiveRepos(t *testing.T) {
	cfg, _ := loadConfig(t, validDeliveryYAML)
	order, err := cfg.resolveSelection("", "backend")
	if err != nil || strings.Join(order, ",") != "hrpauth,haygg" {
		t.Fatalf("unexpected group order: %v %v", order, err)
	}
	order, err = cfg.resolveSelection("haygg", "")
	if err != nil || strings.Join(order, ",") != "hrpauth,haygg" {
		t.Fatalf("a dependent project must pull in its dependency: %v %v", order, err)
	}
	if _, err := cfg.resolveSelection("ghost", ""); err == nil {
		t.Fatal("an unknown project must fail")
	}
	if _, err := cfg.resolveSelection("", "ghost"); err == nil {
		t.Fatal("an unknown group must fail")
	}
	if _, err := cfg.resolveSelection("hrpauth", "backend"); err == nil {
		t.Fatal("--project together with --group must fail")
	}
	if order, err := cfg.resolveSelection("", ""); err != nil || strings.Join(order, ",") != "hrpauth,haygg" {
		t.Fatalf("no selection must deliver every project: %v %v", order, err)
	}
}

func TestTopoOrderIsDeterministicAcrossTies(t *testing.T) {
	projects := map[string]*projectConfig{
		"c": {DependsOn: []string{"b"}},
		"b": {DependsOn: []string{"a"}},
		"a": {},
		"d": {},
	}
	selected := map[string]bool{"a": true, "b": true, "c": true, "d": true}
	for i := 0; i < 8; i++ {
		order, err := topoOrder(projects, selected)
		if err != nil || strings.Join(order, ",") != "a,b,c,d" {
			t.Fatalf("unexpected order: %v %v", order, err)
		}
	}
}

func TestArtifactsForPlatform(t *testing.T) {
	project := &projectConfig{Build: &buildConfig{Artifacts: []artifactConfig{
		{Resource: strPtr("app"), Path: strPtr("dist/app"), Platform: strPtr("linux-amd64")},
		{Resource: strPtr("app-web"), Path: strPtr("dist/web.tar"), Platform: strPtr("linux-amd64")},
		{Resource: strPtr("app"), Path: strPtr("dist/app.exe"), Platform: strPtr("windows-amd64")},
	}}}
	if _, err := project.artifactsFor(""); err == nil {
		t.Fatal("an ambiguous artifact set must not be defaulted")
	}
	declared, err := project.artifactsFor("linux-amd64")
	if err != nil || len(declared) != 2 || *declared[0].Resource != "app" || *declared[1].Resource != "app-web" {
		t.Fatalf("a platform must select every declared artifact, in order: %+v %v", declared, err)
	}
	windows, err := project.artifactsFor("windows-amd64")
	if err != nil || len(windows) != 1 || *windows[0].Path != "dist/app.exe" {
		t.Fatalf("unexpected artifacts for windows-amd64: %+v %v", windows, err)
	}
	if _, err := project.artifactsFor("darwin-arm64"); err == nil {
		t.Fatal("an undeclared platform must fail")
	}
	single := &projectConfig{Build: &buildConfig{Artifacts: []artifactConfig{
		{Resource: strPtr("app"), Path: strPtr("dist/app"), Platform: strPtr("linux-amd64")},
	}}}
	if artifacts, err := single.artifactsFor(""); err != nil || len(artifacts) != 1 || *artifacts[0].Resource != "app" {
		t.Fatalf("a single artifact needs no platform selection: %+v %v", artifacts, err)
	}
	if _, err := (&projectConfig{}).artifactsFor("linux-amd64"); err == nil {
		t.Fatal("a project without a build recipe must fail")
	}
}

func strPtr(value string) *string { return &value }
