package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func mustTime(value string) time.Time {
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		panic(err)
	}
	return parsed
}

func baseIdentityInput() identityInput {
	return identityInput{
		Commit:       "1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d7e8f9a0b",
		GrailProject: "hrpauth",
		Channel:      "release",
		Check:        []string{"go vet ./..."},
		Build:        []string{"go build -o dist/hrpauth ."},
		Env:          map[string]string{"CGO_ENABLED": "0", "GOOS": "linux"},
		Platforms:    []string{"linux-amd64"},
		Artifacts:    []identityArtifact{{Resource: "hrpauth", Path: "dist/hrpauth", Platform: "linux-amd64"}},
	}
}

func TestBuildIdentityIsDeterministic(t *testing.T) {
	first := buildIdentity(baseIdentityInput())
	if first != buildIdentity(baseIdentityInput()) {
		t.Fatal("the same inputs must produce the same identity")
	}
	if len(first) != 64 {
		t.Fatalf("identity must be a sha256 hex digest, got %q", first)
	}

	// 书写顺序不是配方内容：平台与产物的声明顺序、map 的遍历顺序都不影响身份。
	reordered := baseIdentityInput()
	reordered.Platforms = []string{"windows-amd64", "linux-amd64"}
	reordered.Artifacts = []identityArtifact{
		{Resource: "hrpauth", Path: "dist/hrpauth.exe", Platform: "windows-amd64"},
		{Resource: "hrpauth", Path: "dist/hrpauth", Platform: "linux-amd64"},
	}
	reordered.Env = map[string]string{"GOOS": "linux", "CGO_ENABLED": "0"}
	both := baseIdentityInput()
	both.Platforms = []string{"linux-amd64", "windows-amd64"}
	both.Artifacts = []identityArtifact{
		{Resource: "hrpauth", Path: "dist/hrpauth", Platform: "linux-amd64"},
		{Resource: "hrpauth", Path: "dist/hrpauth.exe", Platform: "windows-amd64"},
	}
	if buildIdentity(reordered) != buildIdentity(both) {
		t.Fatal("declaration order must not change the identity")
	}
}

func TestBuildIdentityChangesWithEveryBuildInput(t *testing.T) {
	base := buildIdentity(baseIdentityInput())
	mutations := map[string]func(*identityInput){
		"commit":    func(in *identityInput) { in.Commit = strings.Repeat("9", 40) },
		"dirty":     func(in *identityInput) { in.Dirty = true },
		"project":   func(in *identityInput) { in.GrailProject = "haygg" },
		"channel":   func(in *identityInput) { in.Channel = "ci" },
		"check":     func(in *identityInput) { in.Check = []string{"go test ./..."} },
		"build":     func(in *identityInput) { in.Build = []string{"go build -tags prod -o dist/hrpauth ."} },
		"env value": func(in *identityInput) { in.Env["GOOS"] = "darwin" },
		"env key":   func(in *identityInput) { in.Env["GOFLAGS"] = "-mod=vendor" },
		"platforms": func(in *identityInput) { in.Platforms = []string{"linux-arm64"} },
		"artifact":  func(in *identityInput) { in.Artifacts[0].Path = "dist/other" },
		"resource":  func(in *identityInput) { in.Artifacts[0].Resource = "core" },
		"artifact set": func(in *identityInput) {
			in.Artifacts = append(in.Artifacts, identityArtifact{Resource: "hrpauth", Path: "dist/hrpauth.sha", Platform: "linux-amd64"})
		},
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			input := baseIdentityInput()
			mutate(&input)
			if buildIdentity(input) == base {
				t.Fatalf("changing %s must change the identity", name)
			}
		})
	}
}

func TestIdentityVersionName(t *testing.T) {
	identity := buildIdentity(baseIdentityInput())
	name := identityVersionName("1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d7e8f9a0b", identity, false)
	if want := "ci-1a2b3c4d5e6f-" + identity[:12]; name != want {
		t.Fatalf("unexpected version name %q, want %q", name, want)
	}
	if dirty := identityVersionName("1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d7e8f9a0b", identity, true); dirty != name+"-dirty" {
		t.Fatalf("a dirty build must be distinguishable, got %q", dirty)
	}
}

func TestIdentityForIgnoresTopologyAndTracksRecipe(t *testing.T) {
	cfg, _ := loadConfig(t, validDeliveryYAML)
	pin := repoPin{Commit: strings.Repeat("a", 40), GitRepo: "CoreMatch/Armorial-Core"}
	identity, version := identityFor(cfg.Projects["hrpauth"], pin)

	// 只改拓扑（期望配置、迁移、约束、依赖、服务 ID、仓库路径）不改变构建身份。
	topology := *cfg.Projects["hrpauth"]
	topology.ServiceID = strPtr("renamed")
	topology.DependsOn = []string{"haygg"}
	topology.Desired = cfg.Projects["haygg"].Desired
	topology.Migrations = []migrationConfig{{Kind: strPtr("rename"), From: &[]string{"old"}, To: &[]string{"new"}}}
	topology.Constraints = cfg.Projects["haygg"].Constraints
	topology.Repo = strPtr("/elsewhere/Armorial-Core")
	if other, _ := identityFor(&topology, pin); other != identity {
		t.Fatal("a topology-only change must reuse the published artifact")
	}

	// 改配方或提交必须产生新身份、新版本号。
	recipe := *cfg.Projects["hrpauth"]
	build := *cfg.Projects["hrpauth"].Build
	build.Build = []string{"go build -tags prod -o dist/hrpauth ."}
	recipe.Build = &build
	otherIdentity, otherVersion := identityFor(&recipe, pin)
	if otherIdentity == identity || otherVersion == version {
		t.Fatal("a recipe change must produce a new identity")
	}
	newCommit := pin
	newCommit.Commit = strings.Repeat("b", 40)
	if commitIdentity, commitVersion := identityFor(cfg.Projects["hrpauth"], newCommit); commitIdentity == identity || commitVersion == version {
		t.Fatal("a new commit must produce a new identity")
	}
}

func TestForcedVersionNameIsUnique(t *testing.T) {
	base := "ci-1a2b3c4d5e6f-0123456789ab"
	first := forcedVersionName(base, mustTime("2026-12-14T01:02:03Z"))
	second := forcedVersionName(base, mustTime("2026-12-14T01:02:04Z"))
	if first == base || first == second || !strings.HasPrefix(first, base+"-f") {
		t.Fatalf("forced names must extend the base and stay unique: %q %q", first, second)
	}
}

func TestNormalizeRemote(t *testing.T) {
	cases := map[string]string{
		"git@github.com:CoreMatch/Armorial-Core.git":       "CoreMatch/Armorial-Core",
		"https://github.com/CoreMatch/Armorial-Core.git":   "CoreMatch/Armorial-Core",
		"https://github.com/CoreMatch/Armorial-Core":       "CoreMatch/Armorial-Core",
		"ssh://git@github.com/CoreMatch/Armorial-Core.git": "CoreMatch/Armorial-Core",
		"https://git.example.com/group/team/Armorial-Core": "group/team/Armorial-Core",
		"git@git.example.com:CoreMatch/Armorial-Core":      "CoreMatch/Armorial-Core",
	}
	for remote, want := range cases {
		got, err := normalizeRemote(remote)
		if err != nil || got != want {
			t.Fatalf("normalizeRemote(%q) = %q, %v; want %q", remote, got, err, want)
		}
	}
	for _, remote := range []string{"/srv/git/Armorial-Core.git", "../Armorial-Core", "https://github.com/", "", "git@github.com:Armorial-Core.git"} {
		if got, err := normalizeRemote(remote); err == nil {
			t.Fatalf("normalizeRemote(%q) must fail, got %q", remote, got)
		}
	}
}

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

// newGitRepo 建一个只有一个提交的临时仓库。
func newGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runGit(t, dir, "init", "-q", "-b", "main", ".")
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", ".")
	runGit(t, dir, "-c", "user.email=ci@example.test", "-c", "user.name=ci", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "init")
	return dir
}

func TestPinRepoFixesCommitDirtyAndName(t *testing.T) {
	dir := newGitRepo(t)
	runGit(t, dir, "remote", "add", "origin", "https://github.com/CoreMatch/Armorial-Core.git")
	pin, err := pinRepo(t.Context(), dir, "")
	if err != nil {
		t.Fatalf("pin: %v", err)
	}
	head, err := gitCommit(t.Context(), dir)
	if err != nil || pin.Commit != head || len(head) != 40 {
		t.Fatalf("pin must record HEAD: %q vs %q (%v)", pin.Commit, head, err)
	}
	if pin.Dirty || pin.GitRepo != "CoreMatch/Armorial-Core" {
		t.Fatalf("unexpected pin: %+v", pin)
	}

	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main // changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dirty, err := pinRepo(t.Context(), dir, "")
	if err != nil || !dirty.Dirty {
		t.Fatalf("an uncommitted change must be reported: %+v %v", dirty, err)
	}

	// 声明的 git_repo 优先于远端推导；没有远端且没声明时报错。
	if declared, err := pinRepo(t.Context(), dir, "CoreMatch/Declared"); err != nil || declared.GitRepo != "CoreMatch/Declared" {
		t.Fatalf("declared git_repo must win: %+v %v", declared, err)
	}
	runGit(t, dir, "remote", "remove", "origin")
	if _, err := pinRepo(t.Context(), dir, ""); err == nil || !strings.Contains(err.Error(), "git_repo") {
		t.Fatalf("a repo without origin must fail loudly, got %v", err)
	}
}

func TestPinRepoRejectsNonCheckout(t *testing.T) {
	if _, err := pinRepo(t.Context(), t.TempDir(), "CoreMatch/Armorial-Core"); err == nil {
		t.Fatal("a directory that is not a git checkout must fail")
	}
	if _, err := pinRepo(t.Context(), filepath.Join(t.TempDir(), "missing"), "CoreMatch/Armorial-Core"); err == nil {
		t.Fatal("a missing repo directory must fail")
	}
}

func TestPinEnvManifestRecordsDigestAndRevision(t *testing.T) {
	dir := newGitRepo(t)
	manifest := filepath.Join(dir, "deploy", "production.yaml")
	if err := os.MkdirAll(filepath.Dir(manifest), 0o755); err != nil {
		t.Fatal(err)
	}
	body := []byte("services: [hrpauth]\n")
	if err := os.WriteFile(manifest, body, 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", ".")
	runGit(t, dir, "-c", "user.email=ci@example.test", "-c", "user.name=ci", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "env")

	pin, err := pinEnvManifest(t.Context(), dir, "deploy/production.yaml")
	if err != nil {
		t.Fatalf("pin env manifest: %v", err)
	}
	if pin.Path != "deploy/production.yaml" || pin.Digest != digestBytes(body) || pin.Dirty {
		t.Fatalf("unexpected env manifest pin: %+v", pin)
	}
	head, _ := gitCommit(t.Context(), dir)
	if pin.Revision != head {
		t.Fatalf("env revision must be the repo HEAD: %q vs %q", pin.Revision, head)
	}
	if _, err := pinEnvManifest(t.Context(), dir, "deploy/missing.yaml"); err == nil {
		t.Fatal("a missing env manifest must fail")
	}
}
