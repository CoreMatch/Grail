package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"Grail/internal/model"
	"Grail/internal/signing"
)

func TestVerifyDeliveryEnvelope(t *testing.T) {
	rootPub, rootPriv, err := signing.GenerateKey()
	if err != nil {
		t.Fatalf("generate root key: %v", err)
	}
	_, foreignPriv, err := signing.GenerateKey()
	if err != nil {
		t.Fatalf("generate foreign key: %v", err)
	}
	manifest := model.DeliveryManifest{
		DeliveryID: "ci-1", Seq: 3, Issuer: "origin", Environment: "production",
		Services: []model.DeliveryService{{ServiceID: "hrpauth-core"}},
	}
	signed, err := signing.SignEnvelope(&manifest, "origin-root", rootPriv)
	if err != nil {
		t.Fatalf("sign envelope: %v", err)
	}

	// 锚点签发的信封：验签通过，负载里的服务端字段才是可信回执。
	got, err := verifyDeliveryEnvelope(signed, rootPub, "ci-1")
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if got.Seq != 3 || got.Issuer != "origin" {
		t.Fatalf("verified payload lost server fields: %+v", got)
	}

	tampered := *signed
	tampered.Payload = bytes.Replace(signed.Payload, []byte(`"ci-1"`), []byte(`"ci-2"`), 1)
	foreign, err := signing.SignEnvelope(&manifest, "origin-root", foreignPriv)
	if err != nil {
		t.Fatalf("sign foreign envelope: %v", err)
	}
	cases := map[string]struct {
		envelope *model.Envelope
		root     []byte
		wantID   string
	}{
		"tampered payload":     {&tampered, rootPub, "ci-1"},
		"foreign root key":     {foreign, rootPub, "ci-1"},
		"unsigned envelope":    {&model.Envelope{Payload: append([]byte{}, signed.Payload...)}, rootPub, "ci-1"},
		"empty envelope":       {&model.Envelope{}, rootPub, "ci-1"},
		"nil envelope":         {nil, rootPub, "ci-1"},
		"delivery id mismatch": {signed, rootPub, "ci-other"},
		"no pinned anchor":     {signed, nil, "ci-1"},
	}
	for name, tc := range cases {
		if _, err := verifyDeliveryEnvelope(tc.envelope, tc.root, tc.wantID); err == nil {
			t.Fatalf("%s must fail loudly, got a verified manifest", name)
		}
	}
}

func TestRootAnchorPrefersEnvironmentVariable(t *testing.T) {
	env := &environmentConfig{EnvManifest: strPtr("env.yaml")}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir()) // 隔离本机真实凭据库
	// 没有锚点：显式报错，指出两个来源。
	t.Setenv(rootPublicKeyEnv, "")
	if _, err := rootAnchor("production", env); err == nil ||
		!strings.Contains(err.Error(), rootPublicKeyEnv) || !strings.Contains(err.Error(), "production.root_public_key") {
		t.Fatalf("a missing anchor must name both sources, got %v", err)
	}

	filePub, _, err := signing.GenerateKey()
	if err != nil {
		t.Fatalf("generate file key: %v", err)
	}
	env.RootPublicKey = signing.EncodeKey(filePub)
	// 只在文件里钉住也能取到锚点。
	fromFile, err := rootAnchor("production", env)
	if err != nil || !bytes.Equal(fromFile, filePub) {
		t.Fatalf("the file anchor must be honoured: %v %x", err, fromFile)
	}
	// 环境变量优先（运行者覆盖文件里的锚点）。
	envPub, _, err := signing.GenerateKey()
	if err != nil {
		t.Fatalf("generate env key: %v", err)
	}
	t.Setenv(rootPublicKeyEnv, signing.EncodeKey(envPub))
	fromEnv, err := rootAnchor("production", env)
	if err != nil || !bytes.Equal(fromEnv, envPub) {
		t.Fatalf("the environment anchor must win: %v %x", err, fromEnv)
	}
	// 锚点格式错误要显式失败，不能静默忽略。
	t.Setenv(rootPublicKeyEnv, "not-base64")
	if _, err := rootAnchor("production", env); err == nil {
		t.Fatal("a malformed anchor must fail")
	}
	t.Setenv(rootPublicKeyEnv, "")
	env.RootPublicKey = "AAAA"
	if _, err := rootAnchor("production", env); err == nil {
		t.Fatal("a malformed file anchor must fail")
	}
}

func deliveryFixture(t *testing.T) deliveryInput {
	t.Helper()
	cfg, _ := loadConfig(t, validDeliveryYAML)
	cfg.Projects["haygg"].Migrations = []migrationConfig{{
		Kind:          strPtr("rename"),
		From:          &[]string{"old-haygg"},
		To:            &[]string{"new-haygg"},
		Preconditions: []string{"new-haygg healthy"},
		Cutover:       []string{"switch consumers"},
		RetireWhen:    "no consumer references old-haygg",
		DataHandling:  "keep the data directory",
		Recovery:      "point consumers back at old-haygg",
	}}
	return deliveryInput{
		Environment: "production",
		EnvManifest: envManifestPin{
			Path: "deploy/production.yaml", Revision: strings.Repeat("3", 40), Digest: "sha256:" + strings.Repeat("c", 64),
		},
		Names:    []string{"hrpauth", "haygg"},
		Projects: cfg.Projects,
		Pins: map[string]repoPin{
			"hrpauth": {Commit: strings.Repeat("1", 40), GitRepo: "CoreMatch/Armorial-Core"},
			"haygg":   {Commit: strings.Repeat("2", 40), GitRepo: "CoreMatch/HRPAuth-Yggdrasil-API"},
		},
		Artifacts: map[string][]artifactRef{
			"hrpauth": {{
				Project: "hrpauth", Channel: "release", Version: "ci-111111111111-aaaaaaaaaaaa",
				Platform: "linux-amd64", Resource: "hrpauth", Digest: "sha256:" + strings.Repeat("a", 64), Size: 1024,
			}},
			"haygg": {{
				Project: "haygg", Channel: "release", Version: "ci-222222222222-bbbbbbbbbbbb",
				Platform: "linux-amd64", Resource: "haygg", Digest: "sha256:" + strings.Repeat("b", 64), Size: 2048,
			}},
		},
		Now: mustTime("2026-12-14T01:02:03Z"),
	}
}

func TestAssembleDeliveryMatchesGolden(t *testing.T) {
	manifest, err := assembleDelivery(deliveryFixture(t))
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"delivery_id":"ci-133415b29cb43c6a9abf57f1441bd2b8c74b1f48","seq":0,"issuer":"","issued_at":"2026-12-14T01:02:03Z","environment":"production","env_manifest":{"path":"deploy/production.yaml","revision":"3333333333333333333333333333333333333333","digest":"sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"},"services":[{"service_id":"hrpauth-core","git_repo":"CoreMatch/Armorial-Core","panel_name":"hrpauth","commit":"1111111111111111111111111111111111111111","artifact":{"project":"hrpauth","channel":"release","version":"ci-111111111111-aaaaaaaaaaaa","platform":"linux-amd64","resource":"hrpauth","digest":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","size":1024},"desired":{"manager":"aapanel","install_root":"/www/wwwroot/armorial/hrpauth","work_dir":"","binary_name":"hrpauth","ports":[{"name":"http","port":2778}],"domains":["auth.example"],"depends_on":[],"health":{"kind":"http","target":"/healthz","expect_status":200},"config_refs":[]}},{"service_id":"hrpauth-yggdrasil","git_repo":"CoreMatch/HRPAuth-Yggdrasil-API","panel_name":"haygg","commit":"2222222222222222222222222222222222222222","artifact":{"project":"haygg","channel":"release","version":"ci-222222222222-bbbbbbbbbbbb","platform":"linux-amd64","resource":"haygg","digest":"sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","size":2048},"desired":{"manager":"aapanel","install_root":"/www/wwwroot/armorial/haygg","work_dir":"","binary_name":"haygg","ports":[{"name":"http","port":2779}],"domains":[],"depends_on":["hrpauth-core"],"health":{"kind":"http","target":"/healthz","expect_status":200},"config_refs":[]}}],"migrations":[{"kind":"rename","from":["old-haygg"],"to":["new-haygg"],"preconditions":["new-haygg healthy"],"cutover":["switch consumers"],"retire_when":"no consumer references old-haygg","data_handling":"keep the data directory","recovery":"point consumers back at old-haygg"}],"constraints":{"baseline":"","change_scope":["binary"],"required_capabilities":["read","stop","start"],"verification":[],"approval_required":true}}`
	if string(raw) != want {
		t.Fatalf("unexpected delivery manifest:\n got %s\nwant %s", raw, want)
	}
}

func TestSubmitRequestDropsServerAssignedFields(t *testing.T) {
	manifest, err := assembleDelivery(deliveryFixture(t))
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	body, err := json.Marshal(submitRequest(manifest))
	if err != nil {
		t.Fatal(err)
	}
	var got, want map[string]any
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	full, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(full, &want); err != nil {
		t.Fatal(err)
	}
	if got["delivery_id"] != manifest.DeliveryID {
		t.Fatalf("the request must carry the delivery id, got %v", got["delivery_id"])
	}
	delete(want, "seq")
	delete(want, "issuer")
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("submit body must be the manifest minus seq and issuer:\n got %v\nwant %v", got, want)
	}
}

func TestDeliveryIDIsContentDerivedAndRetryable(t *testing.T) {
	first, err := assembleDelivery(deliveryFixture(t))
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	again, err := assembleDelivery(deliveryFixture(t))
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	if first.DeliveryID != again.DeliveryID {
		t.Fatalf("identical content must produce an identical id: %q vs %q", first.DeliveryID, again.DeliveryID)
	}
	if !deliveryIDPattern.MatchString(first.DeliveryID) {
		t.Fatalf("delivery id %q violates the wire pattern", first.DeliveryID)
	}
	changed := deliveryFixture(t)
	changed.Artifacts["haygg"] = []artifactRef{{
		Project: "haygg", Channel: "release", Version: "ci-222222222222-cccccccccccc",
		Platform: "linux-amd64", Resource: "haygg", Digest: "sha256:" + strings.Repeat("d", 64), Size: 2048,
	}}
	other, err := assembleDelivery(changed)
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	if other.DeliveryID == first.DeliveryID {
		t.Fatal("different content must produce a different id")
	}
}

func TestAssembleDeliveryRequiresEveryArtifact(t *testing.T) {
	in := deliveryFixture(t)
	delete(in.Artifacts, "haygg")
	_, err := assembleDelivery(in)
	if err == nil || !strings.Contains(err.Error(), `project "haygg" has no published artifact`) {
		t.Fatalf("a missing artifact must block assembly, got %v", err)
	}
}

func TestAssembleDeliveryReferencesEveryArtifact(t *testing.T) {
	single, err := assembleDelivery(deliveryFixture(t))
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	plain, err := json.Marshal(single)
	if err != nil {
		t.Fatal(err)
	}
	// 单产物服务保持旧形状：不写 artifacts 键，清单字节与交付 ID 不变。
	if strings.Contains(string(plain), `"artifacts"`) {
		t.Fatalf("a single-artifact service must keep the old shape: %s", plain)
	}

	in := deliveryFixture(t)
	in.Artifacts["haygg"] = []artifactRef{
		{Project: "haygg", Channel: "release", Version: "ci-222222222222-bbbbbbbbbbbb",
			Platform: "linux-amd64", Resource: "haygg", Digest: "sha256:" + strings.Repeat("b", 64), Size: 2048},
		{Project: "haygg", Channel: "release", Version: "ci-222222222222-bbbbbbbbbbbb",
			Platform: "linux-amd64", Resource: "haygg-web", Digest: "sha256:" + strings.Repeat("e", 64), Size: 4096},
	}
	manifest, err := assembleDelivery(in)
	if err != nil {
		t.Fatalf("assemble a multi-artifact service: %v", err)
	}
	service := manifest.Services[1]
	if len(service.Artifacts) != 2 {
		t.Fatalf("every declared artifact must be referenced: %+v", service.Artifacts)
	}
	if service.Artifacts[0].Resource != "haygg" || service.Artifacts[1].Resource != "haygg-web" {
		t.Fatalf("the artifacts keep the declaration order: %+v", service.Artifacts)
	}
	if service.Artifact != service.Artifacts[0] {
		t.Fatalf("the first artifact is the executable one: %+v vs %+v", service.Artifact, service.Artifacts[0])
	}
	signed, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if want := `"artifacts":[{"project":"haygg","channel":"release","version":"ci-222222222222-bbbbbbbbbbbb","platform":"linux-amd64","resource":"haygg"`; !strings.Contains(string(signed), want) {
		t.Fatalf("the artifact array must be the contract shape:\n got %s\nwant %s", signed, want)
	}
	if manifest.DeliveryID == single.DeliveryID {
		t.Fatal("extra artifacts change the delivery content and therefore its id")
	}

	in.Artifacts["haygg"] = nil
	if _, err := assembleDelivery(in); err == nil || !strings.Contains(err.Error(), `project "haygg" has no published artifact`) {
		t.Fatalf("an empty artifact list must block assembly, got %v", err)
	}
}

func TestAssembleDeliveryRejectsConflictingBaselines(t *testing.T) {
	in := deliveryFixture(t)
	in.Projects["hrpauth"].Constraints.Baseline = "delivery-1"
	in.Projects["haygg"].Constraints.Baseline = "delivery-2"
	_, err := assembleDelivery(in)
	if err == nil || !strings.Contains(err.Error(), "conflicting constraint baselines") {
		t.Fatalf("conflicting baselines must fail, got %v", err)
	}
}

func TestMergeConstraintsUnionsAndRequiresApproval(t *testing.T) {
	in := deliveryFixture(t)
	in.Projects["hrpauth"].Constraints.Verification = []string{"smoke: /healthz"}
	in.Projects["haygg"].Constraints.Verification = []string{"smoke: /healthz", "panel: site"}
	in.Projects["hrpauth"].Constraints.Baseline = "delivery-9"
	manifest, err := assembleDelivery(in)
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	want := model.DeliveryConstraints{
		Baseline:             "delivery-9",
		ChangeScope:          []string{"binary"},
		RequiredCapabilities: []string{"read", "stop", "start"},
		Verification:         []string{"smoke: /healthz", "panel: site"},
		ApprovalRequired:     true,
	}
	if !reflect.DeepEqual(manifest.Constraints, want) {
		t.Fatalf("unexpected constraints: %+v", manifest.Constraints)
	}
}

// deployTransport 按顺序返回若干部署状态响应（契约 1.18.0 的外壳形状）；
// 响应体里的 ci-abc 占位符会替换成请求路径里的真实交付 ID。
func deployTransport(t *testing.T, bodies ...string) roundTripFunc {
	t.Helper()
	calls := 0
	return func(req *http.Request) (*http.Response, error) {
		prefix := "/api/v1/deploy/deliveries/"
		if !strings.HasPrefix(req.URL.Path, prefix) {
			t.Errorf("unexpected deploy path: %s", req.URL)
		}
		if req.Header.Get("X-Deploy-Token") != "deploy-token" {
			t.Errorf("deploy status must carry X-Deploy-Token, got %q", req.Header.Get("X-Deploy-Token"))
		}
		if req.Header.Get("Authorization") != "" {
			t.Errorf("deploy status must not use bearer auth, got %q", req.Header.Get("Authorization"))
		}
		body := bodies[len(bodies)-1]
		if calls < len(bodies) {
			body = bodies[calls]
		}
		calls++
		body = strings.ReplaceAll(body, "ci-abc", strings.TrimPrefix(req.URL.Path, prefix))
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	}
}

func TestWaitForDeployPollsUntilTerminal(t *testing.T) {
	transport := deployTransport(t,
		`{"success":true,"message":"ok","data":{"delivery_id":"ci-abc","state":"applying"}}`,
		`{"success":true,"message":"ok","data":{"delivery_id":"ci-abc","state":"applied","policy_decision":"apply","matched_rule":"prod-binary","plan":{"plan_digest":"sha256:ab","baseline":"prev","policy_version":"v1","steps":[{"name":"switch","action":"modify","target":"hrpauth-core","rollbackable":true,"downtime":true}]},"approval":{"required":true,"approved":true,"plan_digest":"sha256:ab"},"executions":[{"id":"exec-1","state":"done","started_at":"2026-12-14T00:00:00Z","steps":[{"name":"switch","ok":true,"detail":"switched"}]}]}}`,
	)
	d := newDeployClient("https://deploy.example.com", "deploy-token", transport)
	detail, err := waitForDeploy(t.Context(), d, "ci-abc", time.Millisecond, time.Second, nil)
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if detail.DeployState() != model.DeployStateApplied {
		t.Fatalf("unexpected terminal detail: %+v", detail)
	}
	if detail.Plan == nil || len(detail.Plan.Steps) != 1 || !detail.Plan.Steps[0].Downtime {
		t.Fatalf("plan steps must survive decoding: %+v", detail.Plan)
	}
	if detail.Approval == nil || !detail.Approval.Approved {
		t.Fatalf("approval must survive decoding: %+v", detail.Approval)
	}
	if len(detail.Executions) != 1 || len(detail.Executions[0].Steps) != 1 || !detail.Executions[0].Steps[0].OK {
		t.Fatalf("execution records must survive decoding: %+v", detail.Executions)
	}
	if !model.DeploySucceeded(detail.DeployState()) || !model.DeployTerminal(detail.DeployState()) {
		t.Fatal("applied must be a successful terminal state")
	}
}

func TestWaitForDeployTimesOutWithDeliveryID(t *testing.T) {
	transport := deployTransport(t, `{"success":true,"message":"ok","data":{"delivery_id":"ci-abc","state":"applying"}}`)
	d := newDeployClient("https://deploy.example.com", "deploy-token", transport)
	_, err := waitForDeploy(t.Context(), d, "ci-abc", time.Millisecond, 5*time.Millisecond, nil)
	if err == nil || !strings.Contains(err.Error(), "ci-abc") {
		t.Fatalf("a timeout must name the delivery so it can be resumed, got %v", err)
	}
}

func TestDeployStatusRequiresState(t *testing.T) {
	transport := deployTransport(t, `{"success":true,"message":"ok","data":{"delivery_id":"ci-abc"}}`)
	d := newDeployClient("https://deploy.example.com", "deploy-token", transport)
	if _, err := d.status(t.Context(), "ci-abc"); err == nil || !strings.Contains(err.Error(), "carries no state") {
		t.Fatalf("a status without state must fail, got %v", err)
	}
}

func TestDeployStatusRejectsMismatchedDelivery(t *testing.T) {
	transport := deployTransport(t, `{"success":true,"message":"ok","data":{"delivery_id":"ci-other","state":"applied"}}`)
	d := newDeployClient("https://deploy.example.com", "deploy-token", transport)
	if _, err := d.status(t.Context(), "ci-abc"); err == nil || !strings.Contains(err.Error(), "ci-other") {
		t.Fatalf("a status for another delivery must fail, got %v", err)
	}
}

func TestDeployTerminalStates(t *testing.T) {
	for _, state := range []string{"", "discovered", "approved", "applying", "done", "running"} {
		if model.DeployTerminal(state) {
			t.Fatalf("%q must not be terminal", state)
		}
	}
	for _, state := range []string{"applied", "failed", "rejected", "pending-approval", "registered"} {
		if !model.DeployTerminal(state) {
			t.Fatalf("%q must be terminal", state)
		}
	}
	for _, state := range []string{"failed", "rejected", "pending-approval", "registered"} {
		if model.DeploySucceeded(state) {
			t.Fatalf("%q must not count as applied", state)
		}
	}
	for _, state := range []string{"pending-approval", "registered"} {
		if !model.DeployNeedsOperator(state) {
			t.Fatalf("%q must be reported as needing an operator", state)
		}
	}
	if model.DeployNeedsOperator("applied") {
		t.Fatal("applied must not need an operator")
	}
}

// busyDeployBody 是 approved 状态的部署详情（带当前计划摘要）。
const busyDeployBody = `{"success":true,"message":"ok","data":{"delivery_id":"ci-busy",` +
	`"state":"approved","plan":{"plan_digest":"sha256:ab","steps":[{"name":"switch","action":"modify"}]}}}`

// TestDriveDeployQueuesBehindBusyApply 并行交付会撞编排面的单飞执行槽：apply 返回
// 409 只是「还没轮到」，driveDeploy 必须继续轮询并在 approved 上重试 apply，
// 直到 applied——把 409 当成已接受只会让交付停在 approved 直到超时。
func TestDriveDeployQueuesBehindBusyApply(t *testing.T) {
	states := []string{
		busyDeployBody, busyDeployBody,
		`{"success":true,"message":"ok","data":{"delivery_id":"ci-busy","state":"applying"}}`,
		`{"success":true,"message":"ok","data":{"delivery_id":"ci-busy","state":"applied"}}`,
	}
	reads, applies := 0, 0
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("X-Deploy-Token") != "deploy-token" || req.Header.Get("Authorization") != "" {
			t.Errorf("deploy request must use the deploy token, got %v", req.Header)
		}
		if req.Method == http.MethodPost {
			applies++
			if applies == 1 {
				return respond(req, http.StatusConflict, `{"success":false,"message":"another apply is in flight"}`), nil
			}
			return respond(req, http.StatusAccepted, `{"success":true,"message":"accepted"}`), nil
		}
		body := states[min(reads, len(states)-1)]
		reads++
		return respond(req, http.StatusOK, body), nil
	})
	d := newDeployClient("https://deploy.example.com", "deploy-token", transport)
	var out bytes.Buffer
	detail, err := driveDeploy(t.Context(), d, "ci-busy", time.Millisecond, 5*time.Second, &out)
	if err != nil {
		t.Fatalf("a busy apply must not fail the wait: %v\n%s", err, out.String())
	}
	if detail.DeployState() != model.DeployStateApplied {
		t.Fatalf("must reach the applied terminal state, got %s", detail.DeployState())
	}
	if applies != 2 {
		t.Fatalf("the 409 must be retried on a later approved poll, got %d apply calls", applies)
	}
	if reads != 4 {
		t.Fatalf("expected four polls, got %d", reads)
	}
}

// TestAutoApproveAndApplyToleratesBusyApply 批准后 apply 撞上单飞 409 不算失败：
// 这一步静默交回轮询排队——交付已经批准，等执行槽空出来即可。
func TestAutoApproveAndApplyToleratesBusyApply(t *testing.T) {
	pending := `{"success":true,"message":"ok","data":{"delivery_id":"ci-busy",` +
		`"state":"pending-approval","plan":{"plan_digest":"sha256:ab","steps":[{"name":"switch","action":"modify"}]}}}`
	var approves int
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(req.URL.Path, "/approve"):
			approves++
			return respond(req, http.StatusOK, `{"success":true,"message":"ok"}`), nil
		case strings.HasSuffix(req.URL.Path, "/apply"):
			return respond(req, http.StatusConflict, `{"success":false,"message":"another apply is in flight"}`), nil
		default:
			return respond(req, http.StatusOK, pending), nil
		}
	})
	d := newDeployClient("https://deploy.example.com", "deploy-token", transport)
	var out bytes.Buffer
	st := &applyDrive{backoff: time.Millisecond}
	if err := d.autoApproveAndApply(t.Context(), "ci-busy", time.Millisecond, time.Now().Add(5*time.Second), &out, st); err != nil {
		t.Fatalf("a busy apply must not fail the approval step: %v\n%s", err, out.String())
	}
	if st.nextApply.IsZero() {
		t.Fatal("a busy apply must arm the queue backoff")
	}
	if approves != 1 {
		t.Fatalf("exactly one approve is expected, got %d", approves)
	}
	if !strings.Contains(out.String(), "apply queued") {
		t.Fatalf("the queueing must be visible in the progress:\n%s", out.String())
	}
}

// TestAutoApproveSkipsDuplicateApproveForSamePlan 计划指纹没变就不再重复
// approve：节点把批准做成幂等计数，但每次 approve 都在节点侧同步重导一遍计划
// （实测 5 秒以上），轮询期内反复重批就是有效段里最大的一笔 churn。
func TestAutoApproveSkipsDuplicateApproveForSamePlan(t *testing.T) {
	pending := `{"success":true,"message":"ok","data":{"delivery_id":"ci-dup",` +
		`"state":"pending-approval","plan":{"plan_digest":"sha256:ab","steps":[{"name":"switch","action":"modify"}]}}}`
	var approves, applies int
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(req.URL.Path, "/approve"):
			approves++
			return respond(req, http.StatusOK, `{"success":true,"message":"ok"}`), nil
		case strings.HasSuffix(req.URL.Path, "/apply"):
			applies++
			return respond(req, http.StatusAccepted, `{"success":true,"message":"accepted"}`), nil
		default:
			return respond(req, http.StatusOK, pending), nil
		}
	})
	d := newDeployClient("https://deploy.example.com", "deploy-token", transport)
	var out bytes.Buffer
	st := &applyDrive{backoff: time.Millisecond, approvedDigest: "sha256:ab"}
	if err := d.autoApproveAndApply(t.Context(), "ci-dup", time.Millisecond, time.Now().Add(5*time.Second), &out, st); err != nil {
		t.Fatalf("re-driving an approved plan must succeed: %v\n%s", err, out.String())
	}
	if approves != 0 {
		t.Fatalf("the same plan digest must not be approved twice, got %d approves", approves)
	}
	if applies != 1 {
		t.Fatalf("apply must still be retried, got %d applies", applies)
	}

	// 退避窗口内连批准探针都不打：整次调用零上游请求。
	st.noteBusy(time.Millisecond)
	readsBefore := approves + applies
	if err := d.autoApproveAndApply(t.Context(), "ci-dup", time.Millisecond, time.Now().Add(5*time.Second), &out, st); err != nil {
		t.Fatalf("backoff window must be a silent no-op: %v", err)
	}
	if approves+applies != readsBefore {
		t.Fatal("no upstream call may happen inside the backoff window")
	}
}

// TestApplyDriveBackoffGrowsAndResets 排队退避：每次撞 409 翻倍、不低于轮询
// 节奏、封顶上限；apply 受理后恢复常态节奏。
func TestApplyDriveBackoffGrowsAndResets(t *testing.T) {
	interval := 2 * time.Second
	st := applyDrive{backoff: interval}
	want := []time.Duration{4 * time.Second, 8 * time.Second, 16 * time.Second, 32 * time.Second,
		applyBackoffCap, applyBackoffCap}
	for i, exp := range want {
		st.noteBusy(interval)
		if st.backoff != exp {
			t.Fatalf("backoff after busy %d = %s, want %s", i+1, st.backoff, exp)
		}
		if !st.nextApply.After(time.Now()) {
			t.Fatalf("busy %d must push nextApply into the future", i+1)
		}
	}
	st.reset(interval)
	if st.backoff != interval || !st.nextApply.IsZero() {
		t.Fatalf("reset must restore the steady cadence, got %+v", st)
	}
	// 轮询节奏比上限还大时，退避不得倒退到节奏之下。
	st = applyDrive{backoff: 2 * time.Minute}
	st.noteBusy(2 * time.Minute)
	if st.backoff != applyBackoffCap && st.backoff != 2*time.Minute {
		t.Fatalf("backoff must never drop below the poll interval, got %s", st.backoff)
	}
}

// TestDriveDeploySurvivesDeployAPIBlip Cupbearer 自更新重启会把在途轮询连接打断
// （EOF/拒连）：这是瞬时故障不是交付失败，driveDeploy 必须继续轮询到终态。
func TestDriveDeploySurvivesDeployAPIBlip(t *testing.T) {
	states := []string{
		busyDeployBody,
		`{"success":true,"message":"ok","data":{"delivery_id":"ci-busy","state":"applying"}}`,
		`{"success":true,"message":"ok","data":{"delivery_id":"ci-busy","state":"applied"}}`,
	}
	reads, blips := 0, 0
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPost {
			return respond(req, http.StatusAccepted, `{"success":true,"message":"accepted"}`), nil
		}
		if blips == 0 { // 第一次状态查询正好落在编排面重启窗口里。
			blips++
			return nil, io.ErrUnexpectedEOF
		}
		body := states[min(reads, len(states)-1)]
		reads++
		return respond(req, http.StatusOK, body), nil
	})
	d := newDeployClient("https://deploy.example.com", "deploy-token", transport)
	var out bytes.Buffer
	detail, err := driveDeploy(t.Context(), d, "ci-busy", time.Millisecond, 5*time.Second, &out)
	if err != nil {
		t.Fatalf("a transient outage must not abandon the delivery: %v\n%s", err, out.String())
	}
	if detail.DeployState() != model.DeployStateApplied {
		t.Fatalf("must reach applied, got %s", detail.DeployState())
	}
	if !strings.Contains(out.String(), "deploy api blip") {
		t.Fatalf("the tolerated blip must be visible in the progress:\n%s", out.String())
	}
}

// TestDriveDeployReapprovesAfterDrift 并行交付下计划可能因漂移作废批准（apply 400）：
// 编排面把交付退回 pending-approval，driveDeploy 要用新摘要重新批准再应用。
func TestDriveDeployReapprovesAfterDrift(t *testing.T) {
	approved := busyDeployBody
	pending := `{"success":true,"message":"ok","data":{"delivery_id":"ci-busy",` +
		`"state":"pending-approval","plan":{"plan_digest":"sha256:cd","steps":[{"name":"switch","action":"modify"}]}}}`
	states := []string{
		approved,
		pending, pending, // 漂移后的回合：pending 状态与 currentPlanDigest 各读一次。
		`{"success":true,"message":"ok","data":{"delivery_id":"ci-busy","state":"applying"}}`,
		`{"success":true,"message":"ok","data":{"delivery_id":"ci-busy","state":"applied"}}`,
	}
	reads, applies := 0, 0
	var approvedDigests []string
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(req.URL.Path, "/approve"):
			raw, _ := io.ReadAll(req.Body)
			approvedDigests = append(approvedDigests, string(raw))
			return respond(req, http.StatusOK, `{"success":true,"message":"ok"}`), nil
		case strings.HasSuffix(req.URL.Path, "/apply"):
			applies++
			if applies == 1 {
				return respond(req, http.StatusBadRequest,
					`{"success":false,"message":"plan changed since it was approved (drift); approval invalidated, re-approve plan sha256:cd",`+
						`"data":{"plan_digest":"sha256:cd"}}`), nil
			}
			return respond(req, http.StatusAccepted, `{"success":true,"message":"accepted"}`), nil
		default:
			body := states[min(reads, len(states)-1)]
			reads++
			return respond(req, http.StatusOK, body), nil
		}
	})
	d := newDeployClient("https://deploy.example.com", "deploy-token", transport)
	var out bytes.Buffer
	detail, err := driveDeploy(t.Context(), d, "ci-busy", time.Millisecond, 5*time.Second, &out)
	if err != nil {
		t.Fatalf("a drift rejection must trigger re-approval, not fail: %v\n%s", err, out.String())
	}
	if detail.DeployState() != model.DeployStateApplied {
		t.Fatalf("must reach applied, got %s", detail.DeployState())
	}
	if len(approvedDigests) != 1 || !strings.Contains(approvedDigests[0], "sha256:cd") {
		t.Fatalf("the re-approval must quote the fresh plan digest, got %v", approvedDigests)
	}
}

// TestDriveDeployReapprovesWithoutRoundCap 串行 apply 队列下基线会反复漂移，
// 队列尾部的仓要在 pending-approval 上重批远超 3 轮才轮得到执行槽：
// driveDeploy 不得设轮数上限，必须持续重批直到 applied。
func TestDriveDeployReapprovesWithoutRoundCap(t *testing.T) {
	pending := `{"success":true,"message":"ok","data":{"delivery_id":"ci-busy",` +
		`"state":"pending-approval","plan":{"plan_digest":"sha256:cd","steps":[{"name":"switch","action":"modify"}]}}}`
	const driftRounds = 5 // 旧实现撑到第 3 轮就报废；这里必须熬过去。
	// 每轮重批消耗两次 GET（状态 + currentPlanDigest），第 6 轮 apply 才被受理。
	states := []string{
		pending, pending, pending, pending, pending, pending,
		pending, pending, pending, pending, pending, pending,
		`{"success":true,"message":"ok","data":{"delivery_id":"ci-busy","state":"applying"}}`,
		`{"success":true,"message":"ok","data":{"delivery_id":"ci-busy","state":"applied"}}`,
	}
	reads, applies, approves := 0, 0, 0
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(req.URL.Path, "/approve"):
			approves++
			return respond(req, http.StatusOK, `{"success":true,"message":"ok"}`), nil
		case strings.HasSuffix(req.URL.Path, "/apply"):
			applies++
			if applies <= driftRounds {
				return respond(req, http.StatusBadRequest,
					`{"success":false,"message":"plan changed since it was approved (drift); approval invalidated, re-approve plan sha256:cd",`+
						`"data":{"plan_digest":"sha256:cd"}}`), nil
			}
			return respond(req, http.StatusAccepted, `{"success":true,"message":"accepted"}`), nil
		default:
			body := states[min(reads, len(states)-1)]
			reads++
			return respond(req, http.StatusOK, body), nil
		}
	})
	d := newDeployClient("https://deploy.example.com", "deploy-token", transport)
	var out bytes.Buffer
	detail, err := driveDeploy(t.Context(), d, "ci-busy", time.Millisecond, 5*time.Second, &out)
	if err != nil {
		t.Fatalf("repeated drift must keep re-approving, not give up: %v\n%s", err, out.String())
	}
	if detail.DeployState() != model.DeployStateApplied {
		t.Fatalf("must reach applied, got %s", detail.DeployState())
	}
	if approves != driftRounds+1 || applies != driftRounds+1 {
		t.Fatalf("expected %d approve/apply rounds, got approves=%d applies=%d", driftRounds+1, approves, applies)
	}
}
