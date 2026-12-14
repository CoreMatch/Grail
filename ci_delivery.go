package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"Grail/internal/client"
	"Grail/internal/model"
	"Grail/internal/signing"
)

// deliveryIDPattern 是交付标识的线上约束：[A-Za-z0-9._-]{1,128}。
var deliveryIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// errApplyBusy 表示编排面的单飞执行槽被别的交付占着（apply 返回 409）：
// 这不是失败，只是「还没轮到我们」，调用方据此排队重试。
var errApplyBusy = errors.New("another deploy apply is already in flight")

// rootPublicKeyEnv 是本地钉住的原站根公钥（base64 ed25519）；CI 侧优先用它，
// 这样同一份 delivery.yaml 可以指向不同原站而信任锚仍由运行者掌控。
const rootPublicKeyEnv = "GRAIL_ROOT_PUBLIC_KEY"

// deliveryInput 是组装交付清单所需的全部固定输入。
type deliveryInput struct {
	Environment string
	EnvManifest envManifestPin
	Names       []string // 拓扑序的项目名
	Projects    map[string]*projectConfig
	Pins        map[string]repoPin
	// Artifacts 按声明顺序给出每个项目已签发的交付产物，首个是可执行产物；
	// 缺任何一个产物都不组装清单（见 ci.go 的引用收集）。
	Artifacts map[string][]artifactRef
	Now       time.Time
}

// assembleDelivery 组装交付清单：服务按依赖顺序排列，产物取已签发的真实摘要，
// 环境清单、迁移与约束来自配置；交付 ID 由内容推导，同一请求重试即幂等。
func assembleDelivery(in deliveryInput) (model.DeliveryManifest, error) {
	manifest := model.DeliveryManifest{
		IssuedAt:    in.Now.UTC().Format(time.RFC3339),
		Environment: in.Environment,
		EnvManifest: model.EnvManifestRef{
			Path: in.EnvManifest.Path, Revision: in.EnvManifest.Revision, Digest: in.EnvManifest.Digest,
		},
		Services:   []model.DeliveryService{},
		Migrations: []model.DeliveryMigration{},
	}
	for _, name := range in.Names {
		project, ok := in.Projects[name]
		if !ok {
			return manifest, fmt.Errorf("unknown project %q", name)
		}
		pin, ok := in.Pins[name]
		if !ok {
			return manifest, fmt.Errorf("project %q has no pinned repository", name)
		}
		refs, ok := in.Artifacts[name]
		if !ok || len(refs) == 0 {
			return manifest, fmt.Errorf("project %q has no published artifact", name)
		}
		// 声明顺序的首个产物是可执行产物（沿用 artifact 字段），其余是同一服务
		// 交付的附属产物（如前端归档）。
		artifact := refs[0]
		desired := project.Desired
		if desired == nil {
			return manifest, fmt.Errorf("project %q declares no desired state", name)
		}
		service := model.DeliveryService{
			ServiceID: *project.ServiceID,
			GitRepo:   pin.GitRepo,
			PanelName: *desired.PanelName,
			Commit:    pin.Commit,
			Artifact:  deliveryArtifact(artifact),
			Desired: model.DesiredState{
				Manager: *desired.Manager, InstallRoot: *desired.InstallRoot, WorkDir: desired.WorkDir,
				BinaryName: *desired.BinaryName,
				Ports:      []model.DeliveryPort{},
				Domains:    append([]string{}, desired.Domains...),
				DependsOn:  []string{},
				Health: model.HealthCheck{
					Kind: *desired.Health.Kind, Target: *desired.Health.Target, ExpectStatus: *desired.Health.ExpectStatus,
				},
				ConfigRefs: append([]string{}, desired.ConfigRefs...),
			},
		}
		if len(refs) > 1 {
			// 多产物服务把全部产物引用写进清单：附属产物也必须是已签发、可寻址的
			// 产物，而不是靠部署方口头约定。单产物服务保持旧形状（只有 artifact），
			// 清单字节与交付 ID 不变。
			service.Artifacts = make([]model.DeliveryArtifact, 0, len(refs))
			for _, ref := range refs {
				service.Artifacts = append(service.Artifacts, deliveryArtifact(ref))
			}
		}
		for _, port := range desired.Ports {
			service.Desired.Ports = append(service.Desired.Ports, model.DeliveryPort{Name: *port.Name, Port: *port.Port})
		}
		for _, dep := range project.DependsOn {
			dependency, ok := in.Projects[dep]
			if !ok || dependency.ServiceID == nil {
				return manifest, fmt.Errorf("project %q depends on %q which is not part of this delivery", name, dep)
			}
			service.Desired.DependsOn = append(service.Desired.DependsOn, *dependency.ServiceID)
		}
		manifest.Services = append(manifest.Services, service)

		for _, migration := range project.Migrations {
			manifest.Migrations = append(manifest.Migrations, model.DeliveryMigration{
				Kind:          *migration.Kind,
				From:          append([]string{}, *migration.From...),
				To:            append([]string{}, *migration.To...),
				Preconditions: append([]string{}, migration.Preconditions...),
				Cutover:       append([]string{}, migration.Cutover...),
				RetireWhen:    migration.RetireWhen,
				DataHandling:  migration.DataHandling,
				Recovery:      migration.Recovery,
			})
		}
	}
	constraints, err := mergeConstraints(in.Names, in.Projects)
	if err != nil {
		return manifest, err
	}
	manifest.Constraints = constraints
	manifest.DeliveryID = newDeliveryID(submitRequest(manifest))
	return manifest, nil
}

// mergeConstraints 合并参与交付的各项目约束：列表按依赖顺序去重合并，
// approval_required 任一为真即为真；基线必须唯一，冲突显式报错。
func mergeConstraints(names []string, projects map[string]*projectConfig) (model.DeliveryConstraints, error) {
	merged := model.DeliveryConstraints{
		ChangeScope:          []string{},
		RequiredCapabilities: []string{},
		Verification:         []string{},
	}
	baselines := map[string]bool{}
	for _, name := range names {
		constraints := projects[name].Constraints
		if constraints == nil {
			return merged, fmt.Errorf("project %q declares no constraints", name)
		}
		if constraints.Baseline != "" {
			baselines[constraints.Baseline] = true
		}
		merged.ChangeScope = appendUnique(merged.ChangeScope, constraints.ChangeScope...)
		merged.RequiredCapabilities = appendUnique(merged.RequiredCapabilities, constraints.RequiredCapabilities...)
		merged.Verification = appendUnique(merged.Verification, constraints.Verification...)
		if *constraints.ApprovalRequired {
			merged.ApprovalRequired = true
		}
	}
	switch len(baselines) {
	case 0:
	case 1:
		for baseline := range baselines {
			merged.Baseline = baseline
		}
	default:
		return merged, fmt.Errorf("projects declare conflicting constraint baselines: %s", strings.Join(sortedKeys(baselines), ", "))
	}
	return merged, nil
}

func appendUnique(values []string, extra ...string) []string {
	seen := map[string]bool{}
	for _, value := range values {
		seen[value] = true
	}
	for _, value := range extra {
		if !seen[value] {
			seen[value] = true
			values = append(values, value)
		}
	}
	return values
}

// deliveryArtifact 把已签发产物的引用还原成清单里的产物坐标。
func deliveryArtifact(ref artifactRef) model.DeliveryArtifact {
	return model.DeliveryArtifact{
		Project: ref.Project, Channel: ref.Channel, Version: ref.Version,
		Platform: ref.Platform, Resource: ref.Resource, Digest: ref.Digest, Size: ref.Size,
	}
}

// submitRequest 把交付清单转成提交请求体：去掉服务端分配的 seq 与 issuer。
func submitRequest(manifest model.DeliveryManifest) model.SubmitDeliveryRequest {
	return model.SubmitDeliveryRequest{
		DeliveryID:  manifest.DeliveryID,
		IssuedAt:    manifest.IssuedAt,
		Environment: manifest.Environment,
		EnvManifest: manifest.EnvManifest,
		Services:    manifest.Services,
		Migrations:  manifest.Migrations,
		Constraints: manifest.Constraints,
	}
}

// newDeliveryID 由提交内容推导交付 ID：同一内容重试得到同一 ID（原站按幂等
// 重试处理），内容不同则 ID 不同，不会误撞 409。
func newDeliveryID(req model.SubmitDeliveryRequest) string {
	req.DeliveryID = ""
	raw, err := json.Marshal(req)
	if err != nil {
		// 请求体只含可序列化的基本类型，序列化不会失败。
		panic(fmt.Sprintf("marshal delivery request: %v", err))
	}
	sum := sha256.Sum256(raw)
	return "ci-" + hex.EncodeToString(sum[:])[:40]
}

// rootAnchor 取出本地钉住的原站根公钥：环境变量 GRAIL_ROOT_PUBLIC_KEY 优先，
// 其次 environments.<env>.root_public_key。两者都没有即报错——没有信任锚，
// 原站回来的签名就无从验证，交付记录一律不可信。
func rootAnchor(environment string, env *environmentConfig) (ed25519.PublicKey, error) {
	if pinned := os.Getenv(rootPublicKeyEnv); pinned != "" {
		key, err := signing.DecodePublicKey(pinned)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", rootPublicKeyEnv, err)
		}
		return key, nil
	}
	if store, err := loadStoredCredentials(); err == nil && store.RootPublicKey != "" {
		key, derr := signing.DecodePublicKey(store.RootPublicKey)
		if derr != nil {
			return nil, fmt.Errorf("stored %s: %w", rootPublicKeyEnv, derr)
		}
		return key, nil
	}
	if env != nil && env.RootPublicKey != "" {
		key, err := signing.DecodePublicKey(env.RootPublicKey)
		if err != nil {
			return nil, fmt.Errorf("environments.%s.root_public_key: %w", environment, err)
		}
		return key, nil
	}
	// 交互式终端：现场索取根公钥（公开值）并持久化到本地凭据库，一次录入后续免问。
	if inputInteractive() {
		value, perr := resolveCredential(credRootKey, "交付回执必须用本地钉住的原站根公钥验签")
		if perr == nil {
			key, derr := signing.DecodePublicKey(value)
			if derr != nil {
				return nil, fmt.Errorf("%s: %w", rootPublicKeyEnv, derr)
			}
			return key, nil
		}
	}
	return nil, fmt.Errorf("no pinned Grail root public key: set %s or environments.%s.root_public_key "+
		"(delivery records are only trusted after their envelope verifies against it)", rootPublicKeyEnv, environment)
}

// verifyDeliveryEnvelope 用钉住的根公钥校验原站签发的交付信封并取出清单负载。
// 未签名、非本锚点签发、负载被篡改、交付 ID 不符一律显式报错；验签通过的字节
// 才是唯一被信任的负载（绝不使用本地未验证的副本）。
func verifyDeliveryEnvelope(envelope *model.Envelope, root ed25519.PublicKey, wantID string) (model.DeliveryManifest, error) {
	var manifest model.DeliveryManifest
	if len(root) != ed25519.PublicKeySize {
		return manifest, fmt.Errorf("delivery %s: no pinned root public key to verify against", wantID)
	}
	if envelope == nil || len(envelope.Payload) == 0 {
		return manifest, fmt.Errorf("origin returned an unsigned or empty delivery envelope for %s", wantID)
	}
	if err := signing.VerifyEnvelope(envelope, root, &manifest); err != nil {
		return manifest, fmt.Errorf("delivery %s is not a valid signature of the pinned Grail root key: %w", wantID, err)
	}
	if manifest.DeliveryID != wantID {
		return manifest, fmt.Errorf("origin signed delivery %q, expected %q", manifest.DeliveryID, wantID)
	}
	return manifest, nil
}

// submitDelivery 提交交付清单，并用钉住的根公钥校验原站回给的签名信封；
// 返回状态码（201 新建 / 200 幂等重试）与原站签署的交付清单（含 seq、issuer）。
func submitDelivery(ctx context.Context, cl *client.Client, manifest model.DeliveryManifest, root ed25519.PublicKey) (int, model.DeliveryManifest, error) {
	status, envelope, err := cl.SubmitDelivery(ctx, submitRequest(manifest))
	if err != nil {
		return status, model.DeliveryManifest{}, fmt.Errorf("submit delivery %s: %w", manifest.DeliveryID, err)
	}
	signed, err := verifyDeliveryEnvelope(envelope, root, manifest.DeliveryID)
	if err != nil {
		return status, model.DeliveryManifest{}, err
	}
	return status, signed, nil
}

// describeDelivery 读取已提交交付版本的签名信封，验签后返回负载。
func describeDelivery(ctx context.Context, cl *client.Client, deliveryID string, root ed25519.PublicKey) (model.DeliveryManifest, error) {
	envelope, err := cl.GetDelivery(ctx, deliveryID)
	if err != nil {
		return model.DeliveryManifest{}, fmt.Errorf("query delivery %s: %w", deliveryID, err)
	}
	manifest, err := verifyDeliveryEnvelope(envelope, root, deliveryID)
	if err != nil {
		return model.DeliveryManifest{}, err
	}
	return manifest, nil
}

// deployClient 面向 Cupbearer 部署 API（凭据走 X-Deploy-Token）。
type deployClient struct {
	cl    *client.Client
	token string
}

func newDeployClient(baseURL, token string, transport http.RoundTripper) *deployClient {
	cl := client.New(baseURL)
	cl.HTTP.Transport = transport
	cl.Credential = credDeploy
	return &deployClient{cl: cl, token: token}
}

// status 读取一次交付的部署本地视图（契约 1.18.0：统一响应外壳包 data）。
func (d *deployClient) status(ctx context.Context, deliveryID string) (model.DeployDeliveryDetail, error) {
	var detail model.DeployDeliveryDetail
	path := "/api/v1/deploy/deliveries/" + url.PathEscape(deliveryID)
	headers := http.Header{}
	if d.token != "" {
		headers.Set("X-Deploy-Token", d.token)
	}
	resp, err := d.cl.Do(ctx, http.MethodGet, path, nil, nil, headers)
	if err != nil {
		return detail, fmt.Errorf("query deploy status of %s: %w", deliveryID, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return detail, &client.HTTPError{Method: http.MethodGet, Path: path, Status: resp.StatusCode,
			Snippet: strings.TrimSpace(string(snippet)), Credential: credDeploy}
	}
	var envelope model.DeployEnvelope
	if err := json.NewDecoder(resp.Body).Decode(&envelope); err != nil {
		return detail, fmt.Errorf("decode deploy status of %s: %w", deliveryID, err)
	}
	detail = envelope.Data
	if detail.DeployState() == "" {
		return detail, fmt.Errorf("deploy status of %s carries no state", deliveryID)
	}
	if detail.DeliveryID != "" && detail.DeliveryID != deliveryID {
		return detail, fmt.Errorf("deploy status answered for delivery %q, expected %q", detail.DeliveryID, deliveryID)
	}
	return detail, nil
}

// post 发送一次部署控制面写请求（X-Deploy-Token 鉴权），返回状态码与响应体。
// 非 2xx 一律给出携带 Credential 的 client.HTTPError，供鉴权失败重索取识别。
func (d *deployClient) post(ctx context.Context, path string, body any) (int, []byte, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return 0, nil, err
	}
	headers := http.Header{}
	headers.Set("Content-Type", "application/json")
	if d.token != "" {
		headers.Set("X-Deploy-Token", d.token)
	}
	resp, err := d.cl.Do(ctx, http.MethodPost, path, nil, bytes.NewReader(raw), headers)
	if err != nil {
		return 0, nil, fmt.Errorf("post %s: %w", path, err)
	}
	defer resp.Body.Close()
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, snippet, &client.HTTPError{Method: http.MethodPost, Path: path,
			Status: resp.StatusCode, Snippet: strings.TrimSpace(string(snippet)), Credential: credDeploy}
	}
	return resp.StatusCode, snippet, nil
}

// ping 用一次最小列表读取探测编排面的可达性与凭据有效性（`grail login` 校验用）。
func (d *deployClient) ping(ctx context.Context) error {
	path := "/api/v1/deploy/deliveries"
	headers := http.Header{}
	if d.token != "" {
		headers.Set("X-Deploy-Token", d.token)
	}
	resp, err := d.cl.Do(ctx, http.MethodGet, path, nil, nil, headers)
	if err != nil {
		return fmt.Errorf("ping cupbearer deploy api: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return &client.HTTPError{Method: http.MethodGet, Path: path, Status: resp.StatusCode,
			Snippet: strings.TrimSpace(string(snippet)), Credential: credDeploy}
	}
	return nil
}

// transientDeployErr 判定编排面错误是否为瞬时故障——连接被拒、EOF、超时这类
// 到不了 HTTP 状态层的失败。交付仍排在编排面队列里，未过截止时间就该继续轮询
// 等待：Cupbearer 自更新重启的那几十秒不能报废一批已受理的并行交付。
func transientDeployErr(err error) bool {
	var he *client.HTTPError
	return err != nil && !errors.As(err, &he)
}

// isDriftRejection 识别 apply 被"计划已漂移、批准作废"（400）挡回：编排面会把
// 交付退回 pending-approval，随后的轮询回合自然用新摘要重新批准，不必报废交付。
func isDriftRejection(err error) bool {
	var he *client.HTTPError
	if !errors.As(err, &he) || he.Status != http.StatusBadRequest {
		return false
	}
	return strings.Contains(he.Snippet, "plan changed since it was approved")
}

// approve 批准当前计划（POST .../approve）。409 且响应给出不同的最新 plan_digest
// 时不报错，而是把新摘要返回给调用方换摘要重试；其余失败照常报错。
func (d *deployClient) approve(ctx context.Context, deliveryID, planDigest, comment string) (int, string, error) {
	path := "/api/v1/deploy/deliveries/" + url.PathEscape(deliveryID) + "/approve"
	code, raw, err := d.post(ctx, path, map[string]string{"plan_digest": planDigest, "comment": comment})
	if err == nil {
		return code, "", nil
	}
	if code == http.StatusConflict {
		var envelope struct {
			Data struct {
				PlanDigest string `json:"plan_digest"`
			} `json:"data"`
		}
		if json.Unmarshal(raw, &envelope) == nil && envelope.Data.PlanDigest != "" && envelope.Data.PlanDigest != planDigest {
			return code, envelope.Data.PlanDigest, nil
		}
	}
	return code, "", err
}

// apply 触发计划执行（POST .../apply）。409 表示编排面的单飞执行槽已被占用，
// 返回 errApplyBusy 让调用方排队重试——吞掉它会让并行交付以为已经起跑，
// 实则停在 approved 直到轮询超时。
func (d *deployClient) apply(ctx context.Context, deliveryID string) error {
	path := "/api/v1/deploy/deliveries/" + url.PathEscape(deliveryID) + "/apply"
	_, _, err := d.post(ctx, path, map[string]any{})
	if err != nil {
		var he *client.HTTPError
		if errors.As(err, &he) && he.Status == http.StatusConflict {
			return fmt.Errorf("%s: %w", path, errApplyBusy)
		}
		return err
	}
	return nil
}

// currentPlanDigest 轮询直到编排面报出当前计划的 plan_digest。
func (d *deployClient) currentPlanDigest(ctx context.Context, deliveryID string, interval time.Duration, deadline time.Time) (string, error) {
	for {
		detail, err := d.status(ctx, deliveryID)
		if err != nil {
			return "", err
		}
		if detail.Plan != nil && detail.Plan.PlanDigest != "" {
			return detail.Plan.PlanDigest, nil
		}
		if !time.Now().Before(deadline) {
			return "", fmt.Errorf("delivery %s is pending approval but no plan_digest was reported", deliveryID)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(interval):
		}
	}
}

// autoApproveAndApply 自动走完 pending-approval 的升级协议：取当前 plan_digest、
// 批准（409 换新摘要重试一次）、触发 apply，然后交回 driveDeploy 继续轮询。
// apply 撞上单飞 409 不算失败：本仓已批准，等执行槽空出来即可。
func (d *deployClient) autoApproveAndApply(ctx context.Context, deliveryID string, interval time.Duration, deadline time.Time, out io.Writer) error {
	digest, err := d.currentPlanDigest(ctx, deliveryID, interval, deadline)
	if err != nil {
		return err
	}
	for attempt := 0; attempt < 2; attempt++ {
		code, fresh, aerr := d.approve(ctx, deliveryID, digest, "auto-approved by grail ci")
		if aerr != nil {
			return fmt.Errorf("approve delivery %s: %w", deliveryID, aerr)
		}
		progressf(out, "  approve http %d (plan %s)\n", code, digest)
		if fresh == "" {
			break
		}
		digest = fresh
	}
	if err := d.apply(ctx, deliveryID); err != nil {
		// 排队：执行槽被别人占着，交回 driveDeploy 继续轮询，下一轮 approved 再试。
		if errors.Is(err, errApplyBusy) {
			progressf(out, "  apply queued: another apply is in flight\n")
			return nil
		}
		if isDriftRejection(err) {
			progressf(out, "  apply rejected: plan drifted since approval, re-approving next round\n")
			return nil
		}
		return fmt.Errorf("apply delivery %s: %w", deliveryID, err)
	}
	progressf(out, "  apply requested\n")
	return nil
}

// driveDeploy 在 waitForDeploy 的基础上加入自动批准/应用：pending-approval 时
// 走 autoApproveAndApply，approved 时重试 apply（单飞被占就排队再试），直到
// applied/failed/rejected 等真终态。
// deadline 前的 404 视为交付尚未被编排面发现，deadline 前的瞬时连接故障视为
// 编排面在重启，两者都继续轮询而不是报废交付。
func driveDeploy(ctx context.Context, d *deployClient, deliveryID string, interval, timeout time.Duration, out io.Writer) (model.DeployDeliveryDetail, error) {
	deadline := time.Now().Add(timeout)
	approvalRounds := 0
	var last model.DeployDeliveryDetail
	for {
		detail, err := d.status(ctx, deliveryID)
		if err != nil {
			var he *client.HTTPError
			switch {
			case transientDeployErr(err) && time.Now().Before(deadline):
				progressf(out, "  deploy api blip: %v (retrying)\n", err)
			case errors.As(err, &he) && he.Status == http.StatusNotFound && time.Now().Before(deadline):
				// 编排面尚未发现这笔交付，等下一轮。
			default:
				return last, err
			}
		} else {
			last = detail
			state := detail.DeployState()
			progressf(out, "  deploy state: %s\n", state)
			if state == model.DeployStatePendingApproval {
				if approvalRounds >= 3 {
					return detail, fmt.Errorf("delivery %s is still pending approval after %d auto approve/apply rounds", deliveryID, approvalRounds)
				}
				if err := d.autoApproveAndApply(ctx, deliveryID, interval, deadline, out); err != nil {
					if transientDeployErr(err) && time.Now().Before(deadline) {
						progressf(out, "  approve/apply round interrupted: %v (retrying)\n", err)
					} else {
						return detail, err
					}
				} else {
					approvalRounds++
				}
				continue
			}
			if state == model.DeployStateApproved {
				// approved 却不是 applying：要么 apply 从没送达（含在途被连接故障
				// 吞掉），要么上一笔在途时被单飞挡回，要么批准因漂移作废。
				// 重试一次——受理、排队、瞬时失败、漂移退回都继续轮询（排队语义），
				// 不能让并行交付停在 approved 直到超时。不 continue，照走轮询节流。
				if err := d.apply(ctx, deliveryID); err != nil &&
					!errors.Is(err, errApplyBusy) && !transientDeployErr(err) && !isDriftRejection(err) {
					return detail, fmt.Errorf("apply delivery %s: %w", deliveryID, err)
				}
			}
			if model.DeployTerminal(state) {
				return detail, nil
			}
		}
		if !time.Now().Before(deadline) {
			return last, fmt.Errorf("delivery %s did not reach a terminal deploy state within %s (last state %q)", deliveryID, timeout, last.DeployState())
		}
		select {
		case <-ctx.Done():
			return last, ctx.Err()
		case <-time.After(interval):
		}
	}
}

// waitForDeploy 轮询部署状态直到终态或超时；deadline 前的瞬时连接故障继续
// 轮询等待，其余查询失败与超时显式报错，并带上交付 ID 以便用 --delivery-id 接续查询。
func waitForDeploy(ctx context.Context, d *deployClient, deliveryID string, interval, timeout time.Duration, out io.Writer) (model.DeployDeliveryDetail, error) {
	deadline := time.Now().Add(timeout)
	for {
		detail, err := d.status(ctx, deliveryID)
		if err != nil {
			if !transientDeployErr(err) || !time.Now().Before(deadline) {
				return detail, err
			}
			progressf(out, "  deploy api blip: %v (retrying)\n", err)
		} else {
			state := detail.DeployState()
			progressf(out, "  deploy state: %s\n", state)
			if model.DeployTerminal(state) {
				return detail, nil
			}
			if !time.Now().Before(deadline) {
				return detail, fmt.Errorf("delivery %s did not reach a terminal deploy state within %s (last state %q)", deliveryID, timeout, state)
			}
		}
		select {
		case <-ctx.Done():
			return detail, ctx.Err()
		case <-time.After(interval):
		}
	}
}

// reportDeployStatus 输出部署结果：处置状态、策略决定与待批原因、计划与
// 批准状态，以及每次执行的结果。
func reportDeployStatus(out io.Writer, detail model.DeployDeliveryDetail) {
	progressf(out, "deploy state: %s\n", detail.DeployState())
	if detail.PolicyDecision != "" {
		progressf(out, "policy decision: %s (rule %s)\n", detail.PolicyDecision, detail.MatchedRule)
	}
	if detail.PendingReason != "" {
		progressf(out, "pending reason: %s\n", detail.PendingReason)
	}
	if plan := detail.Plan; plan != nil {
		progressf(out, "plan %s baseline %s policy %s\n", plan.PlanDigest, plan.Baseline, plan.PolicyVersion)
		for _, step := range plan.Steps {
			flags := ""
			if step.Rollbackable {
				flags += " rollbackable"
			}
			if step.Downtime {
				flags += " downtime"
			}
			if step.Data {
				flags += " data"
			}
			if step.ManualRecovery {
				flags += " manual-recovery"
			}
			progressf(out, "  step %s %s %s%s\n", step.Name, step.Action, step.Target, flags)
		}
	} else {
		progressf(out, "plan: none reported\n")
	}
	if approval := detail.Approval; approval != nil {
		progressf(out, "approval: required=%t approved=%t digest=%s\n", approval.Required, approval.Approved, approval.PlanDigest)
	}
	if len(detail.Executions) == 0 {
		progressf(out, "executions: none reported\n")
	}
	for _, exec := range detail.Executions {
		progressf(out, "  execution %s state %s plan %s\n", exec.ID, exec.State, exec.PlanDigest)
		for _, step := range exec.Steps {
			progressf(out, "    %s ok=%t %s\n", step.Name, step.OK, step.Detail)
		}
		for _, note := range exec.Notes {
			progressf(out, "    note: %s\n", note)
		}
	}
	if model.DeployNeedsOperator(detail.DeployState()) {
		progressf(out, "manual action: delivery %s stays in state %q and needs an operator\n", detail.DeliveryID, detail.DeployState())
	}
}
