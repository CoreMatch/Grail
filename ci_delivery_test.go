package main

import (
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"Grail/internal/model"
)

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
		Artifacts: map[string]artifactRef{
			"hrpauth": {
				Project: "hrpauth", Channel: "release", Version: "ci-111111111111-aaaaaaaaaaaa",
				Platform: "linux-amd64", Resource: "hrpauth", Digest: "sha256:" + strings.Repeat("a", 64), Size: 1024,
			},
			"haygg": {
				Project: "haygg", Channel: "release", Version: "ci-222222222222-bbbbbbbbbbbb",
				Platform: "linux-amd64", Resource: "haygg", Digest: "sha256:" + strings.Repeat("b", 64), Size: 2048,
			},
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
	changed.Artifacts["haygg"] = artifactRef{
		Project: "haygg", Channel: "release", Version: "ci-222222222222-cccccccccccc",
		Platform: "linux-amd64", Resource: "haygg", Digest: "sha256:" + strings.Repeat("d", 64), Size: 2048,
	}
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

// deployTransport 按顺序返回若干部署状态响应。
func deployTransport(t *testing.T, bodies ...string) roundTripFunc {
	t.Helper()
	calls := 0
	return func(req *http.Request) (*http.Response, error) {
		if !strings.HasPrefix(req.URL.Path, "/api/v1/deploy/deliveries/ci-") {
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
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	}
}

func TestWaitForDeployPollsUntilTerminal(t *testing.T) {
	transport := deployTransport(t,
		`{"delivery_id":"ci-abc","state":"running"}`,
		`{"delivery_id":"ci-abc","state":"done","effective_versions":[{"service_id":"hrpauth-core","version":"ci-1","digest":"sha256:aa","outcome":"updated"}],"rollback":{"performed":false},"manual_action":""}`,
	)
	d := newDeployClient("https://deploy.example.com", "deploy-token", transport)
	status, err := waitForDeploy(t.Context(), d, "ci-abc", time.Millisecond, time.Second, nil)
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if status.DeployState() != "done" || len(status.EffectiveVersions) != 1 || status.EffectiveVersions[0].Version != "ci-1" {
		t.Fatalf("unexpected terminal status: %+v", status)
	}
	if !deploySucceeded(status.DeployState()) || !deployTerminal(status.DeployState()) {
		t.Fatal("done must be a successful terminal state")
	}
}

func TestWaitForDeployTimesOutWithDeliveryID(t *testing.T) {
	transport := deployTransport(t, `{"delivery_id":"ci-abc","state":"running"}`)
	d := newDeployClient("https://deploy.example.com", "deploy-token", transport)
	_, err := waitForDeploy(t.Context(), d, "ci-abc", time.Millisecond, 5*time.Millisecond, nil)
	if err == nil || !strings.Contains(err.Error(), "ci-abc") {
		t.Fatalf("a timeout must name the delivery so it can be resumed, got %v", err)
	}
}

func TestDeployStatusRequiresState(t *testing.T) {
	transport := deployTransport(t, `{"delivery_id":"ci-abc"}`)
	d := newDeployClient("https://deploy.example.com", "deploy-token", transport)
	if _, err := d.status(t.Context(), "ci-abc"); err == nil || !strings.Contains(err.Error(), "carries no state") {
		t.Fatalf("a status without state must fail, got %v", err)
	}
}

func TestDeployTerminalStates(t *testing.T) {
	for _, state := range []string{"running", "pending", "planning", "applying", "verifying", "rolling_back", ""} {
		if deployTerminal(state) {
			t.Fatalf("%q must not be terminal", state)
		}
	}
	for _, state := range []string{"done", "failed", "rolled_back", "rejected", "blocked", "awaiting_approval"} {
		if !deployTerminal(state) {
			t.Fatalf("%q must be terminal", state)
		}
	}
	for _, state := range []string{"failed", "rolled_back", "awaiting_approval", "blocked"} {
		if deploySucceeded(state) {
			t.Fatalf("%q must not count as applied", state)
		}
	}
}
