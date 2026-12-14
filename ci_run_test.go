package main

import (
	"bytes"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// testProject 描述临时工作区里的一个项目。
type testProject struct {
	name       string
	dependsOn  []string
	check      []string // 缺省为 true
	content    string   // 产物字节，缺省为 "<name>-binary"
	dirty      bool
	webArchive string // 同平台的第二个产物（前端归档）的 resource 名
}

type workspace struct {
	root     string
	config   string
	orderLog string
}

// addEnvLine 往 delivery.yaml 的 production 环境段插一行（保持在 env_manifest 之前）。
func (w *workspace) addEnvLine(t *testing.T, line string) {
	t.Helper()
	raw, err := os.ReadFile(w.config)
	if err != nil {
		t.Fatal(err)
	}
	updated := strings.Replace(string(raw), "    env_manifest:", line+"    env_manifest:", 1)
	if updated == string(raw) {
		t.Fatal("delivery.yaml has no environment block to extend")
	}
	if err := os.WriteFile(w.config, []byte(updated), 0o600); err != nil {
		t.Fatal(err)
	}
}

// pinAnchor 把原站根公钥钉进 delivery.yaml。
func (w *workspace) pinAnchor(t *testing.T, key string) {
	t.Helper()
	w.addEnvLine(t, "    root_public_key: "+key+"\n")
}

// setEnvPlatform 声明本环境的部署平台（多产物项目按平台挑选交付产物）。
func (w *workspace) setEnvPlatform(t *testing.T, platform string) {
	t.Helper()
	w.addEnvLine(t, "    platform: "+platform+"\n")
}

// newWorkspace 在临时目录里建好各项目仓库、环境仓与 delivery.yaml。
func newWorkspace(t *testing.T, projects []testProject) *workspace {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir()) // 隔离本机真实凭据库，保持测试 hermetic
	root := t.TempDir()
	w := &workspace{root: root, config: filepath.Join(root, "delivery.yaml"), orderLog: filepath.Join(root, "order.log")}
	var body strings.Builder
	body.WriteString("projects:\n")
	names := make([]string, 0, len(projects))
	for i, project := range projects {
		names = append(names, project.name)
		initRepoAt(t, filepath.Join(root, "repos", project.name), project.dirty, nil)
		content := project.content
		if content == "" {
			content = project.name + "-binary"
		}
		checks := project.check
		if checks == nil {
			checks = []string{"true"}
		}
		body.WriteString(fmt.Sprintf("  %s:\n", project.name))
		body.WriteString(fmt.Sprintf("    repo: repos/%s\n", project.name))
		body.WriteString(fmt.Sprintf("    git_repo: CoreMatch/%s\n", project.name))
		body.WriteString(fmt.Sprintf("    service_id: %s-core\n", project.name))
		body.WriteString(fmt.Sprintf("    grail_project: %s\n", project.name))
		body.WriteString("    channel: release\n")
		body.WriteString("    build:\n      check:\n")
		for _, check := range checks {
			body.WriteString(fmt.Sprintf("        - %q\n", check))
		}
		build := fmt.Sprintf("echo %s >> %s && mkdir -p dist && printf %%s %s > dist/%s", project.name, w.orderLog, content, project.name)
		if project.webArchive != "" {
			build += fmt.Sprintf(" && printf %%s %s-archive > dist/%s-web", project.name, project.name)
		}
		body.WriteString("      build:\n")
		body.WriteString(fmt.Sprintf("        - %q\n", build))
		body.WriteString("      platforms: [linux-amd64]\n      artifacts:\n")
		body.WriteString(fmt.Sprintf("        - resource: %s\n          path: dist/%s\n          platform: linux-amd64\n", project.name, project.name))
		if project.webArchive != "" {
			body.WriteString(fmt.Sprintf("        - resource: %s\n          path: dist/%s-web\n          platform: linux-amd64\n", project.webArchive, project.name))
		}
		body.WriteString(fmt.Sprintf("    depends_on: [%s]\n", strings.Join(project.dependsOn, ", ")))
		body.WriteString("    desired:\n      manager: aapanel\n")
		body.WriteString(fmt.Sprintf("      install_root: /www/wwwroot/%s\n", project.name))
		body.WriteString(fmt.Sprintf("      binary_name: %s\n      panel_name: %s\n", project.name, project.name))
		body.WriteString(fmt.Sprintf("      ports: [{name: http, port: %d}]\n", 2780+i))
		body.WriteString("      health: {kind: http, target: /healthz, expect_status: 200}\n")
		body.WriteString("    constraints:\n      change_scope: [binary]\n      required_capabilities: [read, stop, start]\n      approval_required: false\n")
	}
	body.WriteString(fmt.Sprintf("groups:\n  all: [%s]\n", strings.Join(names, ", ")))
	// 环境清单放在独立的环境仓里。
	initRepoAt(t, filepath.Join(root, "env"), false, map[string]string{"production.yaml": "services: []\n"})
	body.WriteString("environments:\n  production:\n")
	body.WriteString("    grail_base_url: https://origin.test\n")
	body.WriteString("    cupbearer_base_url: https://deploy.test\n")
	body.WriteString("    env_manifest: env/production.yaml\n")
	if err := os.WriteFile(w.config, []byte(body.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return w
}

// initRepoAt 在指定目录建一个 git 仓库并提交（缺省含 main.go）。
func initRepoAt(t *testing.T, dir string, dirty bool, files map[string]string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "init", "-q", "-b", "main", ".")
	// 构建产物按惯例不进版本库：dist/ 进 .gitignore，否则第二次运行会因
	// 未跟踪的产物被判为脏工作区。
	all := map[string]string{"main.go": "package main\n", ".gitignore": "dist/\n"}
	for name, content := range files {
		all[name] = content
	}
	for name, content := range all {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runGit(t, dir, "add", ".")
	runGit(t, dir, "-c", "user.email=ci@example.test", "-c", "user.name=ci", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "init")
	if dirty {
		if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main // uncommitted\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// ciTransport 把原站请求交给 fakeOrigin，把部署请求交给 deploy。
type ciTransport struct {
	origin *fakeOrigin
	deploy roundTripFunc
}

func (tr ciTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if strings.HasPrefix(req.URL.Path, "/api/v1/deploy/") {
		if tr.deploy == nil {
			return nil, fmt.Errorf("unexpected deploy request %s", req.URL)
		}
		return tr.deploy(req)
	}
	return tr.origin.RoundTrip(req)
}

func runCITest(t *testing.T, w *workspace, transport http.RoundTripper, args ...string) (string, error) {
	t.Helper()
	t.Setenv("GRAIL_PUBLISH_TOKEN", "publish-token")
	t.Setenv("GRAIL_READ_TOKEN", "read-token")
	t.Setenv("CUPBEARER_DEPLOY_TOKEN", "deploy-token")
	var out bytes.Buffer
	err := runCI(t.Context(), append([]string{"--config", w.config, "--environment", "production"}, args...), transport, &out)
	return out.String(), err
}

// runCITuned 与 runCITest 相同，但允许调快 --wait 的轮询节奏。
func runCITuned(t *testing.T, w *workspace, transport http.RoundTripper, tune func(*ciOptions), args ...string) (string, error) {
	t.Helper()
	t.Setenv("GRAIL_PUBLISH_TOKEN", "publish-token")
	t.Setenv("GRAIL_READ_TOKEN", "read-token")
	t.Setenv("CUPBEARER_DEPLOY_TOKEN", "deploy-token")
	opts, err := parseCIOptions(append([]string{"--config", w.config, "--environment", "production"}, args...))
	if err != nil {
		return "", err
	}
	tune(opts)
	var out bytes.Buffer
	err = executeCI(t.Context(), opts, transport, &out)
	return out.String(), err
}

func fastPolling(opts *ciOptions) {
	opts.PollInterval = time.Millisecond
	opts.WaitTimeout = 2 * time.Second
}

func TestCIRunPublishesAndSubmitsDelivery(t *testing.T) {
	w := newWorkspace(t, []testProject{{name: "hrpauth"}})
	origin := newFakeOrigin(t)
	out, err := runCITest(t, w, origin, "--project", "hrpauth")
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	_, uploads, publishes, submits := origin.snapshot()
	if len(uploads) != 1 || len(publishes) != 1 || len(submits) != 1 {
		t.Fatalf("expected one upload, publish and delivery, got %d/%d/%d\n%s", len(uploads), len(publishes), len(submits), out)
	}
	head, err := gitCommit(t.Context(), filepath.Join(w.root, "repos", "hrpauth"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(publishes[0].Version, "ci-"+head[:12]+"-") {
		t.Fatalf("the version must encode the pinned commit, got %s", publishes[0].Version)
	}
	if publishes[0].Provenance.Commit != head || publishes[0].Provenance.Builder != ciBuilder {
		t.Fatalf("provenance must record the pinned commit, got %+v", publishes[0].Provenance)
	}

	submit := submits[0]
	if submit.Environment != "production" || len(submit.Services) != 1 {
		t.Fatalf("unexpected delivery: %+v", submit)
	}
	service := submit.Services[0]
	if service.ServiceID != "hrpauth-core" || service.GitRepo != "CoreMatch/hrpauth" || service.PanelName != "hrpauth" || service.Commit != head {
		t.Fatalf("unexpected service: %+v", service)
	}
	if service.Artifact.Digest != digestBytes([]byte("hrpauth-binary")) || service.Artifact.Size != int64(len("hrpauth-binary")) {
		t.Fatalf("the delivery must reference the real artifact, got %+v", service.Artifact)
	}
	if service.Artifact.Project != "hrpauth" || service.Artifact.Channel != "release" ||
		service.Artifact.Resource != "hrpauth" || service.Artifact.Platform != "linux-amd64" ||
		service.Artifact.Version != publishes[0].Version {
		t.Fatalf("unexpected artifact coordinates: %+v", service.Artifact)
	}
	if service.Desired.Manager != "aapanel" || service.Desired.InstallRoot != "/www/wwwroot/hrpauth" ||
		service.Desired.BinaryName != "hrpauth" || len(service.Desired.Ports) != 1 || service.Desired.Health.ExpectStatus != 200 {
		t.Fatalf("unexpected desired state: %+v", service.Desired)
	}
	envHead, err := gitCommit(t.Context(), filepath.Join(w.root, "env"))
	if err != nil {
		t.Fatal(err)
	}
	if submit.EnvManifest.Path != "env/production.yaml" || submit.EnvManifest.Revision != envHead ||
		submit.EnvManifest.Digest != digestBytes([]byte("services: []\n")) {
		t.Fatalf("unexpected env manifest reference: %+v", submit.EnvManifest)
	}
	if !strings.Contains(out, "published") || !strings.Contains(out, submit.DeliveryID) {
		t.Fatalf("the summary must show the status and the delivery id:\n%s", out)
	}
	// seq、issuer 只能来自验签通过的原站负载，本地推导不出这两个字段。
	if !strings.Contains(out, submit.DeliveryID+" submitted (created) seq 1 issuer origin") {
		t.Fatalf("the report must quote the verified receipt:\n%s", out)
	}
	if signed, ok := origin.manifest(submit.DeliveryID); !ok || signed.Seq != 1 || signed.Issuer != "origin" {
		t.Fatalf("the origin must have signed a delivery %s with its identity fields: %+v %t", submit.DeliveryID, signed, ok)
	}
}

func TestCIRunSkipsPublishedIdentityButStillDelivers(t *testing.T) {
	w := newWorkspace(t, []testProject{{name: "hrpauth"}})
	origin := newFakeOrigin(t)
	if out, err := runCITest(t, w, origin, "--project", "hrpauth"); err != nil {
		t.Fatalf("first run: %v\n%s", err, out)
	}
	out, err := runCITest(t, w, origin, "--project", "hrpauth")
	if err != nil {
		t.Fatalf("second run: %v\n%s", err, out)
	}
	_, uploads, publishes, submits := origin.snapshot()
	if len(uploads) != 1 || len(publishes) != 1 {
		t.Fatalf("an identical build identity must not be rebuilt or re-uploaded: %d/%d\n%s", len(uploads), len(publishes), out)
	}
	if len(submits) != 2 {
		t.Fatalf("a delivery must still be submitted, got %d", len(submits))
	}
	if !strings.Contains(out, "skipped") || !strings.Contains(out, publishes[0].Version) ||
		!strings.Contains(out, digestBytes([]byte("hrpauth-binary"))) {
		t.Fatalf("a skip must reference the published version and digest:\n%s", out)
	}
	if submits[1].Services[0].Artifact.Version != publishes[0].Version {
		t.Fatalf("the delivery must reuse the signed artifact: %+v", submits[1].Services[0].Artifact)
	}
}

// TestCIRunRejectsUnsignedDelivery 原站回裸清单（无签名信封）时绝不接受交付。
func TestCIRunRejectsUnsignedDelivery(t *testing.T) {
	w := newWorkspace(t, []testProject{{name: "hrpauth"}})
	origin := newFakeOrigin(t)
	origin.unsignedDeliveries = true
	out, err := runCITest(t, w, origin, "--project", "hrpauth")
	if err == nil || !strings.Contains(err.Error(), "unsigned") {
		t.Fatalf("an unsigned delivery must fail loudly, got %v\n%s", err, out)
	}
}

// TestCIRunRejectsTamperedDelivery 签名对不上负载（记录被改写）必须显式失败。
func TestCIRunRejectsTamperedDelivery(t *testing.T) {
	w := newWorkspace(t, []testProject{{name: "hrpauth"}})
	origin := newFakeOrigin(t)
	origin.tamperedDeliveries = true
	out, err := runCITest(t, w, origin, "--project", "hrpauth")
	if err == nil || !strings.Contains(err.Error(), "pinned Grail root key") {
		t.Fatalf("a tampered delivery must fail verification, got %v\n%s", err, out)
	}
}

// TestCIRunRejectsForeignDelivery 信封由别的密钥签发（锚点对不上）同样不可信。
func TestCIRunRejectsForeignDelivery(t *testing.T) {
	w := newWorkspace(t, []testProject{{name: "hrpauth"}})
	origin := newFakeOrigin(t)
	origin.foreignDeliveries = true
	out, err := runCITest(t, w, origin, "--project", "hrpauth")
	if err == nil || !strings.Contains(err.Error(), "pinned Grail root key") {
		t.Fatalf("a delivery signed by another key must fail verification, got %v\n%s", err, out)
	}
	// 原站确实收下了，但本地不认这份回执。
	if _, _, _, submits := origin.snapshot(); len(submits) != 1 {
		t.Fatalf("the delivery was not submitted as expected: %v", submits)
	}
}

// TestCIRunQueryVerifiesEnvelope --delivery-id 读回来的信封也必须验签。
func TestCIRunQueryVerifiesEnvelope(t *testing.T) {
	w := newWorkspace(t, []testProject{{name: "hrpauth"}})
	origin := newFakeOrigin(t)
	if _, err := runCITest(t, w, origin, "--project", "hrpauth"); err != nil {
		t.Fatalf("submit: %v", err)
	}
	_, _, _, submits := origin.snapshot()
	id := submits[0].DeliveryID

	origin.tamperedDeliveries = true
	out, err := runCITest(t, w, origin, "--delivery-id", id)
	if err == nil || !strings.Contains(err.Error(), "pinned Grail root key") {
		t.Fatalf("a tampered delivery record must not be reported as trusted: %v\n%s", err, out)
	}
}

// TestCIRunRequiresRootAnchor 没有钉住根公钥就不消费交付记录，而且要在动手前失败。
func TestCIRunRequiresRootAnchor(t *testing.T) {
	w := newWorkspace(t, []testProject{{name: "hrpauth"}})
	origin := newFakeOrigin(t)
	t.Setenv(rootPublicKeyEnv, "")

	out, err := runCITest(t, w, origin, "--project", "hrpauth")
	if err == nil || !strings.Contains(err.Error(), rootPublicKeyEnv) {
		t.Fatalf("submitting without a pinned anchor must fail, got %v\n%s", err, out)
	}
	if calls, uploads, publishes, submits := origin.snapshot(); len(calls)+len(uploads)+len(publishes)+len(submits) != 0 {
		t.Fatalf("a missing anchor must fail before touching the origin: %v %v %v %v", calls, uploads, publishes, submits)
	}
	if _, err := runCITest(t, w, origin, "--delivery-id", "ci-abc"); err == nil ||
		!strings.Contains(err.Error(), rootPublicKeyEnv) {
		t.Fatalf("querying without a pinned anchor must fail, got %v", err)
	}
	// 不消费交付记录的三种模式不需要锚点。
	for _, args := range [][]string{{"--validate-only"}, {"--build-only"}, {"--no-submit-delivery"}} {
		if out, err := runCITest(t, w, origin, append([]string{"--project", "hrpauth"}, args...)...); err != nil {
			t.Fatalf("%v must work without an anchor: %v\n%s", args, err, out)
		}
	}
}

// TestCIRunAcceptsPinnedAnchor 锚点也可以钉在 delivery.yaml 里（公开的签名密钥）。
func TestCIRunAcceptsPinnedAnchor(t *testing.T) {
	w := newWorkspace(t, []testProject{{name: "hrpauth"}})
	origin := newFakeOrigin(t)
	w.pinAnchor(t, origin.anchor())
	t.Setenv(rootPublicKeyEnv, "")
	if out, err := runCITest(t, w, origin, "--project", "hrpauth"); err != nil {
		t.Fatalf("the file-pinned anchor must be honoured: %v\n%s", err, out)
	}

	w.pinAnchor(t, "AAAA")
	out, err := runCITest(t, w, origin, "--project", "hrpauth")
	if err == nil || !strings.Contains(err.Error(), "root_public_key") {
		t.Fatalf("a malformed pinned anchor must fail, got %v\n%s", err, out)
	}
}

func TestCIRunTopologyChangeReusesSignedArtifacts(t *testing.T) {
	w := newWorkspace(t, []testProject{{name: "hrpauth"}})
	origin := newFakeOrigin(t)
	if out, err := runCITest(t, w, origin, "--project", "hrpauth"); err != nil {
		t.Fatalf("first run: %v\n%s", err, out)
	}
	body, err := os.ReadFile(w.config)
	if err != nil {
		t.Fatal(err)
	}
	changed := strings.Replace(string(body), "install_root: /www/wwwroot/hrpauth", "install_root: /www/wwwroot/armorial/hrpauth", 1)
	if changed == string(body) {
		t.Fatal("the fixture must contain the install_root to change")
	}
	if err := os.WriteFile(w.config, []byte(changed), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := runCITest(t, w, origin, "--project", "hrpauth")
	if err != nil {
		t.Fatalf("topology-only run: %v\n%s", err, out)
	}
	_, uploads, publishes, submits := origin.snapshot()
	if len(uploads) != 1 || len(publishes) != 1 {
		t.Fatalf("a topology-only change must not rebuild: %d/%d\n%s", len(uploads), len(publishes), out)
	}
	if len(submits) != 2 {
		t.Fatalf("a topology-only change must produce a new delivery, got %d", len(submits))
	}
	if submits[1].Services[0].Desired.InstallRoot != "/www/wwwroot/armorial/hrpauth" {
		t.Fatalf("the new delivery must carry the new topology: %+v", submits[1].Services[0].Desired)
	}
}

func TestCIRunDeliversEveryArtifact(t *testing.T) {
	w := newWorkspace(t, []testProject{{name: "cupbearer-webui", webArchive: "web-dist"}})
	w.setEnvPlatform(t, "linux-amd64")
	origin := newFakeOrigin(t)
	out, err := runCITest(t, w, origin, "--project", "cupbearer-webui")
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	_, uploads, publishes, submits := origin.snapshot()
	if len(uploads) != 2 || len(publishes) != 1 || len(submits) != 1 {
		t.Fatalf("both artifacts must be uploaded and published once: %d/%d/%d\n%s", len(uploads), len(publishes), len(submits), out)
	}
	binary, archive := digestBytes([]byte("cupbearer-webui-binary")), digestBytes([]byte("cupbearer-webui-archive"))
	if !containsDigest(uploads, binary) || !containsDigest(uploads, archive) {
		t.Fatalf("the frontend archive must be uploaded with the binary, got %v", uploads)
	}
	if len(publishes[0].Resources) != 2 {
		t.Fatalf("the version must carry both resources, got %+v", publishes[0].Resources)
	}

	service := submits[0].Services[0]
	if len(service.Artifacts) != 2 {
		t.Fatalf("the delivery must reference every artifact, got %+v", service.Artifacts)
	}
	if service.Artifact.Resource != "cupbearer-webui" || service.Artifacts[0] != service.Artifact {
		t.Fatalf("the executable artifact stays first and keeps the artifact field: %+v %+v", service.Artifact, service.Artifacts)
	}
	frontend := service.Artifacts[1]
	if frontend.Resource != "web-dist" || frontend.Digest != archive || frontend.Size != int64(len("cupbearer-webui-archive")) ||
		frontend.Version != publishes[0].Version || frontend.Platform != "linux-amd64" {
		t.Fatalf("the archive must be referenced by its issued coordinates: %+v", frontend)
	}
	if !strings.Contains(out, submits[0].DeliveryID+" submitted (created) seq 1 issuer origin") {
		t.Fatalf("the verified delivery must be reported, got\n%s", out)
	}
	// 交付记录验签通过后才打印，服务里的多产物形状来自原站签名负载。
	manifest, ok := origin.manifest(submits[0].DeliveryID)
	if !ok || len(manifest.Services[0].Artifacts) != 2 {
		t.Fatalf("the origin must store both artifacts: %+v %v", manifest.Services, ok)
	}
}

func TestCIRunMultiArtifactRequiresPlatform(t *testing.T) {
	w := newWorkspace(t, []testProject{{name: "cupbearer-webui", webArchive: "web-dist"}})
	origin := newFakeOrigin(t)
	out, err := runCITest(t, w, origin, "--project", "cupbearer-webui")
	if err == nil || !strings.Contains(err.Error(), "environments.<env>.platform") {
		t.Fatalf("an ambiguous artifact set must fail loudly, got %v\n%s", err, out)
	}
	if calls, uploads, _, submits := origin.snapshot(); len(calls) != 0 || len(uploads) != 0 || len(submits) != 0 {
		t.Fatalf("the ambiguity is caught before anything is published: %v", calls)
	}

	// 只构建不交付时同样不需要挑产物，平台缺省不该拦住本地构建。
	if out, err := runCITest(t, w, origin, "--project", "cupbearer-webui", "--build-only"); err != nil {
		t.Fatalf("--build-only must not need a platform: %v\n%s", err, out)
	}
}

func containsDigest(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func TestCIRunCheckFailureBlocksDependentDelivery(t *testing.T) {
	w := newWorkspace(t, []testProject{
		{name: "hrpauth", check: []string{"printf 'vet failed' >&2; exit 3"}},
		{name: "haygg", dependsOn: []string{"hrpauth"}},
	})
	origin := newFakeOrigin(t)
	out, err := runCITest(t, w, origin, "--group", "all")
	if err == nil || !strings.Contains(err.Error(), "delivery not submitted") {
		t.Fatalf("a failed check must block the delivery, got %v\n%s", err, out)
	}
	if !strings.Contains(err.Error(), "hrpauth") || !strings.Contains(err.Error(), "blocked dependents: haygg") {
		t.Fatalf("the error must name the missing artifact and the blocked dependent, got %v", err)
	}
	_, uploads, publishes, submits := origin.snapshot()
	if len(submits) != 0 {
		t.Fatalf("no delivery may be submitted, got %d", len(submits))
	}
	if len(uploads) != 1 || len(publishes) != 1 {
		t.Fatalf("the independent project must still publish: %d/%d\n%s", len(uploads), len(publishes), out)
	}
	if !strings.HasPrefix(publishes[0].Version, "ci-") || strings.Contains(publishes[0].Version, "-dirty") {
		t.Fatalf("the published version must be a clean identity version: %s", publishes[0].Version)
	}
	if !strings.Contains(out, "check-failed") || !strings.Contains(out, "published") {
		t.Fatalf("the summary must show both states:\n%s", out)
	}
	if _, statErr := os.Stat(filepath.Join(w.root, "repos", "hrpauth", "dist", "hrpauth")); statErr == nil {
		t.Fatal("a failed check must not build")
	}
}

func TestCIRunDirtyWorktreeBlocksPublish(t *testing.T) {
	w := newWorkspace(t, []testProject{{name: "hrpauth", dirty: true}})
	origin := newFakeOrigin(t)
	out, err := runCITest(t, w, origin, "--project", "hrpauth")
	if err == nil || !strings.Contains(err.Error(), "dirty worktree") {
		t.Fatalf("a dirty worktree must block publishing, got %v\n%s", err, out)
	}
	if calls, _, _, _ := origin.snapshot(); len(calls) != 0 {
		t.Fatalf("a dirty worktree must be caught before any remote call, got %v", calls)
	}

	out, err = runCITest(t, w, origin, "--project", "hrpauth", "--force")
	if err != nil {
		t.Fatalf("--force must publish a dirty worktree: %v\n%s", err, out)
	}
	_, uploads, publishes, submits := origin.snapshot()
	if len(uploads) != 1 || len(publishes) != 1 || len(submits) != 1 {
		t.Fatalf("--force must publish: %d/%d/%d\n%s", len(uploads), len(publishes), len(submits), out)
	}
	if !strings.Contains(publishes[0].Version, "-dirty") || !strings.Contains(out, "force: dirty worktree") {
		t.Fatalf("a forced dirty build must be marked and reported: %s\n%s", publishes[0].Version, out)
	}
}

func TestCIRunForceRepublishesUnderNewVersion(t *testing.T) {
	w := newWorkspace(t, []testProject{{name: "hrpauth"}})
	origin := newFakeOrigin(t)
	if out, err := runCITest(t, w, origin, "--project", "hrpauth"); err != nil {
		t.Fatalf("first run: %v\n%s", err, out)
	}
	out, err := runCITest(t, w, origin, "--project", "hrpauth", "--force")
	if err != nil {
		t.Fatalf("forced run: %v\n%s", err, out)
	}
	_, uploads, publishes, submits := origin.snapshot()
	if len(uploads) != 2 || len(publishes) != 2 || len(submits) != 2 {
		t.Fatalf("--force must rebuild and republish: %d/%d/%d\n%s", len(uploads), len(publishes), len(submits), out)
	}
	if !strings.HasPrefix(publishes[1].Version, publishes[0].Version+"-f") {
		t.Fatalf("a forced republish needs a new version name: %s vs %s", publishes[1].Version, publishes[0].Version)
	}
	if !strings.Contains(out, "force: identity version "+publishes[0].Version+" already exists") {
		t.Fatalf("--force must report the concrete action:\n%s", out)
	}
}

func TestCIRunNoSubmitDeliveryPublishesOnly(t *testing.T) {
	w := newWorkspace(t, []testProject{{name: "hrpauth"}})
	origin := newFakeOrigin(t)
	out, err := runCITest(t, w, origin, "--project", "hrpauth", "--no-submit-delivery")
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	_, uploads, publishes, submits := origin.snapshot()
	if len(uploads) != 1 || len(publishes) != 1 {
		t.Fatalf("publish-only must still publish: %d/%d\n%s", len(uploads), len(publishes), out)
	}
	if len(submits) != 0 {
		t.Fatalf("publish-only must not submit a delivery, got %d", len(submits))
	}
}

func TestCIRunValidateOnlyTouchesNothing(t *testing.T) {
	w := newWorkspace(t, []testProject{{name: "hrpauth"}})
	origin := newFakeOrigin(t)
	out, err := runCITest(t, w, origin, "--project", "hrpauth", "--validate-only")
	if err != nil {
		t.Fatalf("validate-only: %v\n%s", err, out)
	}
	if calls, _, _, _ := origin.snapshot(); len(calls) != 0 {
		t.Fatalf("validate-only must not call the origin, got %v", calls)
	}
	if _, statErr := os.Stat(w.orderLog); statErr == nil {
		t.Fatal("validate-only must not build")
	}
	if !strings.Contains(out, "validated") || !strings.Contains(out, "version ci-") {
		t.Fatalf("validate-only must report the pinned inputs:\n%s", out)
	}
}

func TestCIRunBuildOnlyKeepsLocalArtifacts(t *testing.T) {
	w := newWorkspace(t, []testProject{{name: "hrpauth"}})
	origin := newFakeOrigin(t)
	out, err := runCITest(t, w, origin, "--project", "hrpauth", "--build-only")
	if err != nil {
		t.Fatalf("build-only: %v\n%s", err, out)
	}
	if calls, _, _, _ := origin.snapshot(); len(calls) != 0 {
		t.Fatalf("build-only must not call the origin, got %v", calls)
	}
	artifact := filepath.Join(w.root, "repos", "hrpauth", "dist", "hrpauth")
	body, err := os.ReadFile(artifact)
	if err != nil || string(body) != "hrpauth-binary" {
		t.Fatalf("build-only must keep the local artifact: %q %v", body, err)
	}
	if !strings.Contains(out, "built") {
		t.Fatalf("build-only must report built projects:\n%s", out)
	}
}

func TestCIRunBuildsInDependencyOrder(t *testing.T) {
	w := newWorkspace(t, []testProject{
		{name: "core"},
		{name: "api", dependsOn: []string{"core"}},
		{name: "web", dependsOn: []string{"api", "core"}},
	})
	origin := newFakeOrigin(t)
	if out, err := runCITest(t, w, origin, "--group", "all"); err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	order, err := os.ReadFile(w.orderLog)
	if err != nil {
		t.Fatal(err)
	}
	if string(order) != "core\napi\nweb\n" {
		t.Fatalf("unexpected build order: %q", order)
	}
	_, _, _, submits := origin.snapshot()
	if len(submits) != 1 || len(submits[0].Services) != 3 {
		t.Fatalf("the delivery must carry every service: %+v", submits)
	}
	if submits[0].Services[2].Desired.DependsOn[0] != "api-core" || submits[0].Services[2].Desired.DependsOn[1] != "core-core" {
		t.Fatalf("service dependencies must be service ids: %+v", submits[0].Services[2].Desired.DependsOn)
	}
}

func TestCIRunIdentityQueryFailureIsExplicit(t *testing.T) {
	w := newWorkspace(t, []testProject{{name: "hrpauth"}})
	origin := newFakeOrigin(t)
	origin.resolveStatus = 503
	out, err := runCITest(t, w, origin, "--project", "hrpauth")
	if err == nil || !strings.Contains(err.Error(), "query published build identity") {
		t.Fatalf("a remote failure must be explicit, got %v\n%s", err, out)
	}
	if !strings.Contains(err.Error(), "delivery not submitted") {
		t.Fatalf("a failed identity query must block the delivery, got %v", err)
	}
	if _, uploads, publishes, submits := origin.snapshot(); len(uploads) != 0 || len(publishes) != 0 || len(submits) != 0 {
		t.Fatalf("nothing may be published or delivered: %d/%d/%d\n%s", len(uploads), len(publishes), len(submits), out)
	}
}

func TestCIRunWaitReportsDeployResult(t *testing.T) {
	w := newWorkspace(t, []testProject{{name: "hrpauth"}})
	origin := newFakeOrigin(t)
	transport := ciTransport{origin: origin, deploy: deployTransport(t,
		`{"success":true,"message":"ok","data":{"delivery_id":"ci-abc","state":"applying"}}`,
		`{"success":true,"message":"ok","data":{"delivery_id":"ci-abc","state":"applied","policy_decision":"apply","matched_rule":"prod-binary","services":["hrpauth-core"],"plan":{"plan_digest":"sha256:ab","baseline":"prev","policy_version":"v1","steps":[{"name":"switch","action":"modify","target":"hrpauth-core","detail":"switch to ci-1","rollbackable":true,"downtime":true}]},"approval":{"required":true,"approved":true,"plan_digest":"sha256:ab"},"executions":[{"id":"exec-1","plan_digest":"sha256:ab","state":"done","started_at":"2026-12-14T00:00:00Z","steps":[{"name":"switch","ok":true,"detail":"switched to ci-1"}],"notes":[]}]}}`,
	)}
	out, err := runCITuned(t, w, transport, fastPolling, "--project", "hrpauth", "--wait")
	if err != nil {
		t.Fatalf("wait: %v\n%s", err, out)
	}
	for _, want := range []string{"deploy state: applied", "policy decision: apply", "plan sha256:ab", "step switch modify hrpauth-core", "execution exec-1 state done"} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in the deploy report:\n%s", want, out)
		}
	}
}

func TestCIRunWaitFailureNamesTheDelivery(t *testing.T) {
	w := newWorkspace(t, []testProject{{name: "hrpauth"}})
	origin := newFakeOrigin(t)
	transport := ciTransport{origin: origin, deploy: deployTransport(t,
		`{"success":true,"message":"ok","data":{"delivery_id":"ci-abc","state":"failed","pending_reason":"health probe failed","executions":[{"id":"exec-1","plan_digest":"sha256:ab","state":"failed","started_at":"2026-12-14T00:00:00Z","steps":[{"name":"verify","ok":false,"detail":"health probe failed"}],"notes":["rolled back to ci-0"]}]}}`,
	)}
	out, err := runCITuned(t, w, transport, fastPolling, "--project", "hrpauth", "--wait")
	if err == nil || !strings.Contains(err.Error(), "--delivery-id") {
		t.Fatalf("a failed deploy must be resumable by delivery id, got %v\n%s", err, out)
	}
	_, _, _, submits := origin.snapshot()
	if len(submits) != 1 || !strings.Contains(err.Error(), submits[0].DeliveryID) {
		t.Fatalf("the error must name the submitted delivery, got %v", err)
	}
	for _, want := range []string{"deploy state: failed", "pending reason: health probe failed", "verify ok=false", "note: rolled back to ci-0"} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in the deploy report:\n%s", want, out)
		}
	}
}

func TestCIRunQueriesExistingDelivery(t *testing.T) {
	w := newWorkspace(t, []testProject{{name: "hrpauth"}})
	origin := newFakeOrigin(t)
	if out, err := runCITest(t, w, origin, "--project", "hrpauth"); err != nil {
		t.Fatalf("first run: %v\n%s", err, out)
	}
	_, _, _, submits := origin.snapshot()
	id := submits[0].DeliveryID

	transport := ciTransport{origin: origin, deploy: deployTransport(t,
		`{"success":true,"message":"ok","data":{"delivery_id":"ci-abc","state":"applied","services":["hrpauth-core"]}}`,
	)}
	out, err := runCITuned(t, w, transport, fastPolling, "--delivery-id", id, "--wait")
	if err != nil {
		t.Fatalf("query: %v\n%s", err, out)
	}
	for _, want := range []string{"delivery " + id, "hrpauth-core", "CoreMatch/hrpauth", "deploy state: applied"} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in the query report:\n%s", want, out)
		}
	}
	calls, uploads, publishes, _ := origin.snapshot()
	if len(uploads) != 1 || len(publishes) != 1 {
		t.Fatalf("a query must not build or publish: %d/%d", len(uploads), len(publishes))
	}
	if !strings.Contains(strings.Join(calls, "|"), "GET /v1/deliveries/"+id) {
		t.Fatalf("the query must read the delivery envelope: %v", calls)
	}

	if _, err := runCITest(t, w, origin, "--delivery-id", "not a valid id"); err == nil {
		t.Fatal("an invalid delivery id must fail")
	}
}

func TestCIRunRejectsIncompatibleFlags(t *testing.T) {
	w := newWorkspace(t, []testProject{{name: "hrpauth"}})
	origin := newFakeOrigin(t)
	cases := map[string][]string{
		"two modes":            {"--project", "hrpauth", "--validate-only", "--build-only"},
		"mode with publish":    {"--project", "hrpauth", "--validate-only", "--publish"},
		"project and group":    {"--project", "hrpauth", "--group", "all"},
		"wait without submit":  {"--project", "hrpauth", "--no-submit-delivery", "--wait"},
		"force in build mode":  {"--project", "hrpauth", "--build-only", "--force"},
		"query with project":   {"--project", "hrpauth", "--delivery-id", "ci-1"},
		"query with validate":  {"--validate-only", "--delivery-id", "ci-1"},
		"unknown project":      {"--project", "ghost"},
		"unknown group":        {"--group", "ghost"},
		"unknown environment":  {"--project", "hrpauth", "--environment", "staging"},
		"positional arguments": {"--project", "hrpauth", "extra"},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			if out, err := runCITest(t, w, origin, args...); err == nil {
				t.Fatalf("expected an explicit error, got output:\n%s", out)
			}
			if calls, _, _, _ := origin.snapshot(); len(calls) != 0 {
				t.Fatalf("invalid arguments must not reach the origin: %v", calls)
			}
		})
	}
}

func TestCIRunRequiresPublishToken(t *testing.T) {
	w := newWorkspace(t, []testProject{{name: "hrpauth"}})
	t.Setenv("XDG_CONFIG_HOME", t.TempDir()) // 隔离本机真实凭据库
	t.Setenv("GRAIL_PUBLISH_TOKEN", "")
	t.Setenv("GRAIL_READ_TOKEN", "")
	var out bytes.Buffer
	err := runCI(t.Context(), []string{"--config", w.config, "--environment", "production", "--project", "hrpauth"}, newFakeOrigin(t), &out)
	if err == nil || !strings.Contains(err.Error(), "GRAIL_PUBLISH_TOKEN") {
		t.Fatalf("publishing without a token must fail, got %v", err)
	}
}

func TestCIRunRequiresConfigAndEnvironment(t *testing.T) {
	if _, err := parseCIOptions([]string{"--environment", "production"}); err == nil {
		t.Fatal("--config is required")
	}
	if _, err := parseCIOptions([]string{"--config", "delivery.yaml"}); err == nil {
		t.Fatal("--environment is required")
	}
	if opts, err := parseCIOptions([]string{"--help"}); err != nil || opts != nil {
		t.Fatalf("--help must exit cleanly: %+v %v", opts, err)
	}
}

// TestCIAllDowngradesArtifactsOnlyRepo 端到端验证 `grail ci all` 的纯产物仓降级：
// runCIAll 必须把 All 传进每仓选项，否则 executeCI 识别不出全量模式，
// 校验会因缺 desired 直接拒绝整个仓库。
func TestCIAllDowngradesArtifactsOnlyRepo(t *testing.T) {
	w := newWorkspace(t, []testProject{{name: "plugin"}})
	raw, err := os.ReadFile(w.config)
	if err != nil {
		t.Fatal(err)
	}
	// 剥掉 desired/constraints 与环境 env_manifest，模拟纯产物（插件）仓。
	var kept []string
	skipDelivery := false
	for _, line := range strings.Split(string(raw), "\n") {
		if line == "    desired:" {
			skipDelivery = true
		}
		if skipDelivery {
			if strings.TrimSpace(line) == "approval_required: false" {
				skipDelivery = false
			}
			continue
		}
		if strings.HasPrefix(line, "    env_manifest:") {
			continue
		}
		kept = append(kept, line)
	}
	if err := os.WriteFile(w.config, []byte(strings.Join(kept, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(w.root)
	t.Setenv("GRAIL_PUBLISH_TOKEN", "publish-token")
	t.Setenv("GRAIL_READ_TOKEN", "read-token")
	origin := newFakeOrigin(t)
	var out bytes.Buffer
	if err := runCI(t.Context(), []string{"all"}, origin, &out); err != nil {
		t.Fatalf("grail ci all over an artifacts-only repo: %v\n%s", err, out.String())
	}
	if _, _, publishes, submits := origin.snapshot(); len(publishes) != 1 || len(submits) != 0 {
		t.Fatalf("artifacts-only repo must publish without submitting a delivery, got %d/%d\n%s",
			len(publishes), len(submits), out.String())
	}
	if !strings.Contains(out.String(), "artifacts-only repo (no desired declared)") {
		t.Fatalf("the downgrade must be reported:\n%s", out.String())
	}
}

// TestCIAllOrdering 直测跨仓顺序的纯函数：after 目标解析、歧义与未知目标、
// 自引用、环检测，以及依赖先行的确定性拓扑序。
func TestCIAllOrdering(t *testing.T) {
	cases := []struct {
		name      string
		labels    []string
		declared  map[string][]string
		wantDeps  map[string][]string
		wantOrder []string
		wantErr   string
	}{
		{
			name:   "没有声明就谁也不等",
			labels: []string{"api", "core", "web"},
			wantDeps: map[string][]string{
				"api": nil, "core": nil, "web": nil,
			},
			wantOrder: []string{"api", "core", "web"},
		},
		{
			name:   "按扫描根路径匹配",
			labels: []string{"api", "core", "matchcore/MatchCoreArena-Server"},
			declared: map[string][]string{
				"api": {"matchcore/MatchCoreArena-Server"},
			},
			wantDeps: map[string][]string{
				"api": {"matchcore/MatchCoreArena-Server"}, "core": nil, "matchcore/MatchCoreArena-Server": nil,
			},
			// 依赖排在依赖方之前，哪怕依赖的字典序更靠后。
			wantOrder: []string{"matchcore/MatchCoreArena-Server", "api", "core"},
		},
		{
			name:   "只写目录名且全局唯一也认",
			labels: []string{"hrpauth", "matchcore/MatchCoreArena-Server"},
			declared: map[string][]string{
				"hrpauth": {"MatchCoreArena-Server"},
			},
			wantDeps: map[string][]string{
				"hrpauth": {"matchcore/MatchCoreArena-Server"}, "matchcore/MatchCoreArena-Server": nil,
			},
			wantOrder: []string{"matchcore/MatchCoreArena-Server", "hrpauth"},
		},
		{
			name:   "路径写法归一并去重",
			labels: []string{"core", "web"},
			declared: map[string][]string{
				"web": {"./core", "core/", " core "},
			},
			wantDeps:  map[string][]string{"core": nil, "web": {"core"}},
			wantOrder: []string{"core", "web"},
		},
		{
			name:     "指向没发现的仓",
			labels:   []string{"core", "web"},
			declared: map[string][]string{"web": {"ghost"}},
			wantErr:  "is not a discovered delivery.yaml directory",
		},
		{
			name:     "目录名有歧义",
			labels:   []string{"matchcore/svc", "rp/svc", "web"},
			declared: map[string][]string{"web": {"svc"}},
			wantErr:  "matches 2 repos",
		},
		{
			name:     "自己等自己",
			labels:   []string{"core", "web"},
			declared: map[string][]string{"core": {"core"}},
			wantErr:  "names itself",
		},
		{
			name:     "成环",
			labels:   []string{"a", "b", "c"},
			declared: map[string][]string{"a": {"b"}, "b": {"a"}, "c": nil},
			wantErr:  "cycle",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			graph, err := buildRepoGraph(tc.labels, tc.declared)
			if err == nil {
				// 环要到拓扑排序时才暴露。
				_, err = validateDAG(graph)
			}
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected an error naming %q, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("graph: %v", err)
			}
			order, err := validateDAG(graph)
			if err != nil {
				t.Fatalf("topo: %v", err)
			}
			if !reflect.DeepEqual(graph, tc.wantDeps) {
				t.Fatalf("unexpected dependencies:\n got %v\nwant %v", graph, tc.wantDeps)
			}
			if !reflect.DeepEqual(order, tc.wantOrder) {
				t.Fatalf("unexpected schedule order:\n got %v\nwant %v", order, tc.wantOrder)
			}
		})
	}
}

// TestReadDeclaredAfter 验证建图前的轻量读取：旧清单不受影响，after 的列表形态
// 能读出来，写错形状或清单读不出来都按约定处理。
func TestReadDeclaredAfter(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}

	// 没有 after 的既有清单：不声明顺序，也不报错。
	plain, err := readDeclaredAfter(write("plain.yaml", "projects:\n  core: {}\n"))
	if err != nil || plain != nil {
		t.Fatalf("a config without after must declare nothing: %v %v", plain, err)
	}
	listed, err := readDeclaredAfter(write("list.yaml", "after:\n  - core\n  - matchcore/arena\nprojects: {}\n"))
	if err != nil || !reflect.DeepEqual(listed, []string{"core", "matchcore/arena"}) {
		t.Fatalf("the after list must survive: %v %v", listed, err)
	}
	// 空列表与空条目等同于没声明。
	empty, err := readDeclaredAfter(write("empty.yaml", "after: []\nprojects: {}\n"))
	if err != nil || len(empty) != 0 {
		t.Fatalf("an empty after list declares nothing: %v %v", empty, err)
	}
	// 写成标量会被误读成「没有顺序」，必须当场报错。
	if _, err := readDeclaredAfter(write("scalar.yaml", "after: core\nprojects: {}\n")); err == nil ||
		!strings.Contains(err.Error(), "after must be a list") {
		t.Fatalf("a scalar after must fail loudly, got %v", err)
	}
	// 读不出来的清单不在这里判死刑：真正的错误由每仓的完整加载报出。
	if got, err := readDeclaredAfter(filepath.Join(dir, "missing.yaml")); got != nil || err != nil {
		t.Fatalf("an unreadable config must read as no ordering: %v %v", got, err)
	}
}

// ciAllRepo 描述多仓端到端测试树里的一个仓。
type ciAllRepo struct {
	label string   // 清单目录相对扫描根的路径
	name  string   // 项目名
	after []string // 跨仓顺序声明
}

// newCIAllTree 搭出 `grail ci all` 的多仓工作区：每个仓有自己的 delivery.yaml，
// 仓库统一放在 root/repos/<name>，构建命令把项目名追加进共享的 order.log，
// 跨仓先后因此可以直接从文件里读出来断言。
func newCIAllTree(t *testing.T, repos []ciAllRepo) *workspace {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir()) // 隔离本机真实凭据库，保持测试 hermetic
	root := t.TempDir()
	w := &workspace{root: root, orderLog: filepath.Join(root, "order.log")}
	initRepoAt(t, filepath.Join(root, "env"), false, map[string]string{"production.yaml": "services: []\n"})
	for i, repo := range repos {
		initRepoAt(t, filepath.Join(root, "repos", repo.name), false, nil)
		dir := filepath.Join(root, filepath.FromSlash(repo.label))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		var body strings.Builder
		if len(repo.after) > 0 {
			body.WriteString("after:\n")
			for _, target := range repo.after {
				body.WriteString(fmt.Sprintf("  - %q\n", target))
			}
		}
		body.WriteString("projects:\n  " + repo.name + ":\n")
		body.WriteString("    repo: ../repos/" + repo.name + "\n")
		body.WriteString("    git_repo: CoreMatch/" + repo.name + "\n")
		body.WriteString("    service_id: " + repo.name + "-core\n")
		body.WriteString("    grail_project: " + repo.name + "\n")
		body.WriteString("    channel: release\n    build:\n      check:\n        - \"true\"\n")
		build := fmt.Sprintf("echo %s >> %s && mkdir -p dist && printf %%s %s-binary > dist/%s", repo.name, w.orderLog, repo.name, repo.name)
		body.WriteString("      build:\n")
		body.WriteString(fmt.Sprintf("        - %q\n", build))
		body.WriteString("      platforms: [linux-amd64]\n      artifacts:\n")
		body.WriteString(fmt.Sprintf("        - resource: %s\n          path: dist/%s\n          platform: linux-amd64\n", repo.name, repo.name))
		body.WriteString("    depends_on: []\n    desired:\n      manager: aapanel\n")
		body.WriteString(fmt.Sprintf("      install_root: /www/wwwroot/%s\n", repo.name))
		body.WriteString(fmt.Sprintf("      binary_name: %s\n      panel_name: %s\n", repo.name, repo.name))
		body.WriteString(fmt.Sprintf("      ports: [{name: http, port: %d}]\n", 2790+i))
		body.WriteString("      health: {kind: http, target: /healthz, expect_status: 200}\n")
		body.WriteString("    constraints:\n      change_scope: [binary]\n      required_capabilities: [read, stop, start]\n      approval_required: false\n")
		body.WriteString("environments:\n  production:\n")
		body.WriteString("    grail_base_url: https://origin.test\n")
		body.WriteString("    cupbearer_base_url: https://deploy.test\n")
		body.WriteString("    env_manifest: ../env/production.yaml\n")
		if err := os.WriteFile(filepath.Join(dir, deliveryConfigName), []byte(body.String()), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return w
}

// appliedDeploy 是「一见就 applied」的编排面替身：端到端并行用例只验证交付协议
// 跑通与顺序约束，批准/应用状态机另有专测。无共享状态，可并发使用。
func appliedDeploy() roundTripFunc {
	return func(req *http.Request) (*http.Response, error) {
		id := strings.TrimPrefix(req.URL.Path, "/api/v1/deploy/deliveries/")
		return respond(req, http.StatusOK, `{"success":true,"message":"ok","data":{"delivery_id":"`+id+`","state":"applied"}}`), nil
	}
}

// ciAllBlock 取出 `grail ci all` 输出里某个仓的整块进度（从它的头到下一个头）。
func ciAllBlock(t *testing.T, out, header string) string {
	t.Helper()
	_, rest, found := strings.Cut(out, header)
	if !found {
		t.Fatalf("the output must carry the header %q:\n%s", header, out)
	}
	block, _, _ := strings.Cut(rest, "\n===== [")
	return block
}

// TestCIAllRunsReposInParallelHonouringAfter 端到端验证并行全量：无依赖的仓一起跑，
// 声明 after 的仓排在依赖之后；每仓输出整块刷出不交错；汇总按发现顺序列出全部仓。
// 顺序不安全的配置错误（未知目标、成环）必须在碰任何仓之前就报错。
func TestCIAllRunsReposInParallelHonouringAfter(t *testing.T) {
	t.Setenv("GRAIL_PUBLISH_TOKEN", "publish-token")
	t.Setenv("GRAIL_READ_TOKEN", "read-token")
	t.Setenv("CUPBEARER_DEPLOY_TOKEN", "deploy-token")
	shared := []ciAllRepo{
		{label: "base", name: "base"},
		{label: "free", name: "free"},
		{label: "locked", name: "locked", after: []string{"base"}},
	}

	for _, run := range []struct {
		name string
		args []string
	}{
		{name: "默认并行", args: nil},
		{name: "jobs 1 串行", args: []string{"--jobs", "1"}},
	} {
		t.Run(run.name, func(t *testing.T) {
			w := newCIAllTree(t, shared)
			origin := newFakeOrigin(t)
			transport := ciTransport{origin: origin, deploy: appliedDeploy()}
			t.Chdir(w.root)
			var out bytes.Buffer
			if err := runCI(t.Context(), append([]string{"all"}, run.args...), transport, &out); err != nil {
				t.Fatalf("grail ci all: %v\n%s", err, out.String())
			}
			text := out.String()
			// 汇总按发现顺序（清单路径排序）列出全部仓，且都是 ok。
			for i, label := range []string{"base", "free", "locked"} {
				if !strings.Contains(text, fmt.Sprintf("%-32s %s", label, "ok")) {
					t.Fatalf("repo %s must be reported ok in the summary:\n%s", label, text)
				}
				if !strings.Contains(text, fmt.Sprintf("===== [%d/3] %s =====", i+1, label)) {
					t.Fatalf("repo %s must keep its discovery-order header:\n%s", label, text)
				}
			}
			// 每仓一块：自己的构建行在里面，别仓的不在。
			block := ciAllBlock(t, text, "===== [1/3] base =====")
			if !strings.Contains(block, "echo base >>") || strings.Contains(block, "echo free >>") ||
				strings.Contains(block, "echo locked >>") {
				t.Fatalf("per-repo progress must not interleave:\n%s", text)
			}
			_, _, publishes, submits := origin.snapshot()
			if len(publishes) != 3 || len(submits) != 3 {
				t.Fatalf("every repo must publish and submit: %d/%d\n%s", len(publishes), len(submits), text)
			}
			order, err := os.ReadFile(w.orderLog)
			if err != nil {
				t.Fatal(err)
			}
			built := strings.Fields(string(order))
			if len(built) != 3 {
				t.Fatalf("all three repos must have built, got %v", built)
			}
			base, locked := slices.Index(built, "base"), slices.Index(built, "locked")
			if base < 0 || locked < 0 || base > locked {
				t.Fatalf("after: must keep base ahead of locked, got %v", built)
			}
			if len(run.args) > 0 && !reflect.DeepEqual(built, []string{"base", "free", "locked"}) {
				t.Fatalf("--jobs 1 must run the topological order strictly, got %v", built)
			}
		})
	}

	for _, broken := range []struct {
		name    string
		repos   []ciAllRepo
		wantErr string
	}{
		{
			name:    "未知目标",
			repos:   []ciAllRepo{{label: "core", name: "core", after: []string{"ghost"}}},
			wantErr: "ghost",
		},
		{
			name:    "成环",
			repos:   []ciAllRepo{{label: "a", name: "alpha", after: []string{"b"}}, {label: "b", name: "beta", after: []string{"a"}}},
			wantErr: "cycle",
		},
	} {
		t.Run("配置错误_"+broken.name, func(t *testing.T) {
			w := newCIAllTree(t, broken.repos)
			origin := newFakeOrigin(t)
			transport := ciTransport{origin: origin, deploy: appliedDeploy()}
			t.Chdir(w.root)
			var out bytes.Buffer
			err := runCI(t.Context(), []string{"all"}, transport, &out)
			if err == nil || !strings.Contains(err.Error(), broken.wantErr) {
				t.Fatalf("a broken after declaration must fail with %q, got %v\n%s", broken.wantErr, err, out.String())
			}
			if calls, uploads, publishes, submits := origin.snapshot(); len(calls)+len(uploads)+len(publishes)+len(submits) != 0 {
				t.Fatalf("a broken graph must not run any repo: %v", calls)
			}
		})
	}
}
