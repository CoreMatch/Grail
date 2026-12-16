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
	"reflect"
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
	// ProducerSites 是从各 producer 的 deploy-manifest facts.static_site 展开的
	// 站点声明（含已解析的环境绑定）；grail 站点仍由 Projects/Names 声明。
	ProducerSites []producerSiteDecl
	// PriorSiteArtifacts 让退役站点复用此前已签发的产物（退役不需要新构建）。
	PriorSiteArtifacts map[string]model.DeliveryArtifact
	Now                time.Time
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
	delivered := map[string]bool{}
	for _, name := range in.Names {
		delivered[name] = true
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
		if project.Kind != "static_site" {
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
				depID, err := deliveredServiceID(in, delivered, name, dep)
				if err != nil {
					return manifest, err
				}
				service.Desired.DependsOn = append(service.Desired.DependsOn, depID)
			}
			manifest.Services = append(manifest.Services, service)
		}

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
	sites, err := assembleSites(in, delivered)
	if err != nil {
		return manifest, err
	}
	// 服务与站点共享同一 ID 命名空间：重复即报错，依赖图才可解析。
	ids := map[string]bool{}
	for _, service := range manifest.Services {
		if ids[service.ServiceID] {
			return manifest, fmt.Errorf("duplicate service_id %q in delivery", service.ServiceID)
		}
		ids[service.ServiceID] = true
	}
	for _, site := range sites {
		if ids[site.ServiceID] {
			return manifest, fmt.Errorf("duplicate service_id %q in delivery", site.ServiceID)
		}
		ids[site.ServiceID] = true
		if site.ContentSource == "producer" && !ids[site.ProducerServiceID] {
			return manifest, fmt.Errorf("site %q references producer %q which is not a service in this delivery",
				site.ServiceID, site.ProducerServiceID)
		}
	}
	constraints, err := mergeConstraints(in.Names, in.Projects)
	if err != nil {
		return manifest, err
	}
	manifest.Constraints = constraints
	if len(sites) > 0 {
		manifest.SchemaVersion = 2
		manifest.Sites = sites
		// 站点能力按意图推导；退役必须人工审批，绝不自动批准。
		capabilities := []string{"site_read", "site_verify"}
		bindings := make([]model.DeliverySiteBinding, 0, len(sites))
		for _, site := range sites {
			bindings = append(bindings, site.Binding)
			if site.Binding.Intent == "retire" {
				capabilities = appendUnique(capabilities, "site_retire")
				manifest.Constraints.ApprovalRequired = true
				continue
			}
			if site.ContentSource == "grail" {
				capabilities = appendUnique(capabilities, "site_create", "site_bind", "site_configure")
			} else {
				capabilities = appendUnique(capabilities, "site_configure")
			}
			if site.Binding.TLS.Mode != "http" {
				capabilities = appendUnique(capabilities, "site_certificate")
			}
		}
		manifest.Constraints.RequiredCapabilities = appendUnique(manifest.Constraints.RequiredCapabilities, capabilities...)
		manifest.EnvManifest.Sites = bindings
	}
	manifest.DeliveryID = newDeliveryID(submitRequest(manifest))
	return manifest, nil
}

// deliveredServiceID 解析依赖目标的 service_id：服务与站点共享命名空间，
// 依赖必须指向本次交付内的项目（服务或站点），否则是悬空引用。
func deliveredServiceID(in deliveryInput, delivered map[string]bool, name, dep string) (string, error) {
	dependency, ok := in.Projects[dep]
	if !ok || dependency.ServiceID == nil || !delivered[dep] {
		return "", fmt.Errorf("project %q depends on %q which is not part of this delivery", name, dep)
	}
	return *dependency.ServiceID, nil
}

// assembleSites 组装站点：grail 站点按 Names 声明顺序，producer 站点按展开顺序。
// grail 站点必须已有环境绑定与 install_root；present 需要已签发的 static 产物，
// retire 优先复用此前签发的产物（退役不需要新内容）。
func assembleSites(in deliveryInput, delivered map[string]bool) ([]model.DeliverySite, error) {
	var sites []model.DeliverySite
	for _, name := range in.Names {
		project := in.Projects[name]
		if project.Kind != "static_site" {
			continue
		}
		pin := in.Pins[name]
		binding, ok := siteBindingFor(in.EnvManifest.Sites, *project.ServiceID)
		if !ok {
			return nil, fmt.Errorf("static site %q has no binding in env manifest sites (dist_delivery_sites_invalid)", *project.ServiceID)
		}
		if binding.InstallRoot == "" {
			return nil, fmt.Errorf("static site %q: env binding install_root is required for grail sites (dist_delivery_sites_invalid)", *project.ServiceID)
		}
		desired, err := siteDesired(in, delivered, name, project)
		if err != nil {
			return nil, err
		}
		site := model.DeliverySite{
			ServiceID:     *project.ServiceID,
			ContentSource: "grail",
			GitRepo:       pin.GitRepo,
			Commit:        pin.Commit,
			Desired:       desired,
			Binding:       binding,
		}
		refs := in.Artifacts[name]
		if binding.Intent == "retire" {
			if prior, ok := in.PriorSiteArtifacts[site.ServiceID]; ok {
				site.Artifact = &prior
			} else if len(refs) > 0 {
				artifact := deliveryArtifact(refs[0])
				site.Artifact = &artifact
			}
		} else {
			if len(refs) == 0 {
				return nil, fmt.Errorf("static site %q has no published artifact", site.ServiceID)
			}
			if refs[0].Platform != "static" {
				return nil, fmt.Errorf("static site %q artifact platform must be static, got %q", site.ServiceID, refs[0].Platform)
			}
			artifact := deliveryArtifact(refs[0])
			site.Artifact = &artifact
		}
		sites = append(sites, site)
	}
	for _, decl := range in.ProducerSites {
		sites = append(sites, model.DeliverySite{
			ServiceID:         decl.ServiceID,
			ContentSource:     "producer",
			ProducerServiceID: decl.ProducerServiceID,
			Desired:           decl.Desired,
			Binding:           decl.Binding,
		})
	}
	return sites, nil
}

// siteDesired 把 site 块规范化为交付形状；depends_on 缺省回落到项目级依赖，
// 依赖解析走服务+站点共享命名空间。
func siteDesired(in deliveryInput, delivered map[string]bool, name string, project *projectConfig) (model.DeliverySiteDesired, error) {
	site := project.Site
	desired := model.DeliverySiteDesired{
		Routing:   site.Routing,
		Index:     site.Index,
		Probes:    []model.DeliverySiteProbe{},
		Redirects: []model.DeliverySiteRedirect{},
		DependsOn: []string{},
	}
	if desired.Routing == "" {
		desired.Routing = "static"
	}
	if desired.Index == "" {
		desired.Index = "index.html"
	}
	for _, probe := range site.Probes {
		desired.Probes = append(desired.Probes, model.DeliverySiteProbe{Path: *probe.Path, Status: *probe.Status, File: probe.File})
	}
	for _, redirect := range site.Redirects {
		desired.Redirects = append(desired.Redirects, model.DeliverySiteRedirect{From: *redirect.From, To: *redirect.To, Status: *redirect.Status})
	}
	deps := site.DependsOn
	if deps == nil {
		deps = project.DependsOn
	}
	for _, dep := range deps {
		depID, err := deliveredServiceID(in, delivered, name, dep)
		if err != nil {
			return desired, err
		}
		desired.DependsOn = append(desired.DependsOn, depID)
	}
	return desired, nil
}

// hasRetireSite 报告交付里是否有退役意图的站点（退役审批必须人工完成）。
func hasRetireSite(sites []model.DeliverySite) bool {
	for _, site := range sites {
		if site.Binding.Intent == "retire" {
			return true
		}
	}
	return false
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
		DeliveryID:    manifest.DeliveryID,
		SchemaVersion: manifest.SchemaVersion,
		IssuedAt:      manifest.IssuedAt,
		Environment:   manifest.Environment,
		EnvManifest:   manifest.EnvManifest,
		Services:      manifest.Services,
		Sites:         manifest.Sites,
		Migrations:    manifest.Migrations,
		Constraints:   manifest.Constraints,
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
	// 验签通过还不够：原站签回的负载必须与本地提交意图一致。旧原站丢弃未知
	// 字段（sites/schema_version 被剥掉）时签名依然有效，但交付已不是我们提交
	// 的那一份——报 dist_delivery_intent_mismatch，绝不进入审批/应用。
	if err := verifyDeliveryIntent(manifest, signed); err != nil {
		return status, model.DeliveryManifest{}, err
	}
	return status, signed, nil
}

// verifyDeliveryIntent 逐字段比对原站签署的交付与本地提交意图（seq/issuer 是
// 服务端分配，不参与比对）。任何差异——schema_version 被降级、sites 被剥离、
// 服务/约束/环境清单被改动——都报 dist_delivery_intent_mismatch。
func verifyDeliveryIntent(local, signed model.DeliveryManifest) error {
	want, got := submitRequest(local), submitRequest(signed)
	if reflect.DeepEqual(want, got) {
		return nil
	}
	var differences []string
	if want.SchemaVersion != got.SchemaVersion {
		differences = append(differences, fmt.Sprintf("schema_version %d -> %d", want.SchemaVersion, got.SchemaVersion))
	}
	if !reflect.DeepEqual(want.Sites, got.Sites) {
		differences = append(differences, fmt.Sprintf("sites %d -> %d", len(want.Sites), len(got.Sites)))
	}
	if !reflect.DeepEqual(want.Services, got.Services) {
		differences = append(differences, "services differ")
	}
	if !reflect.DeepEqual(want.EnvManifest, got.EnvManifest) {
		differences = append(differences, "env_manifest differs")
	}
	if !reflect.DeepEqual(want.Migrations, got.Migrations) {
		differences = append(differences, "migrations differ")
	}
	if !reflect.DeepEqual(want.Constraints, got.Constraints) {
		differences = append(differences, "constraints differ")
	}
	if want.IssuedAt != got.IssuedAt || want.Environment != got.Environment || want.DeliveryID != got.DeliveryID {
		differences = append(differences, "identity fields differ")
	}
	return fmt.Errorf("dist_delivery_intent_mismatch: delivery %s signed by origin differs from the submitted intent (%s); refusing to approve or apply",
		local.DeliveryID, strings.Join(differences, ", "))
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
// 指纹与上次批准成功时相同就不再重批，只重试 apply；apply 撞上单飞 409 转入
// 指数退避（本仓已批准，等执行槽空出来即可），漂移则清空绑定指纹强制重批。
func (d *deployClient) autoApproveAndApply(ctx context.Context, deliveryID string, interval time.Duration, deadline time.Time, out io.Writer, st *applyDrive) error {
	if st.manualOnly {
		return nil // 退役交付：绝不自动批准
	}
	if time.Now().Before(st.nextApply) {
		return nil // 排队退避窗口内，连批准探针都不打
	}
	digest, err := d.currentPlanDigest(ctx, deliveryID, interval, deadline)
	if err != nil {
		return err
	}
	if st.approvedDigest != digest {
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
		st.approvedDigest = digest
	}
	if err := d.apply(ctx, deliveryID); err != nil {
		// 排队：执行槽被别人占着，退避后交回 driveDeploy 继续轮询，下一轮再试。
		if errors.Is(err, errApplyBusy) {
			st.noteBusy(interval)
			progressf(out, "  apply queued: another apply is in flight (back off %s)\n", st.backoff)
			return nil
		}
		if isDriftRejection(err) {
			st.approvedDigest = ""
			progressf(out, "  apply rejected: plan drifted since approval, re-approving next round\n")
			return nil
		}
		return fmt.Errorf("apply delivery %s: %w", deliveryID, err)
	}
	progressf(out, "  apply requested\n")
	return nil
}

// applyDrive 是单条交付跨轮询的本地驱动状态：批准已绑定在哪个计划指纹上、
// 排队退避到期前最早何时再打 apply。计划指纹没变就不重复 approve——节点把
// 批准做成幂等计数，但每次 approve 都在节点侧同步重导一遍计划，纯烧钱。
type applyDrive struct {
	approvedDigest string
	nextApply      time.Time
	backoff        time.Duration
	// manualOnly 表示交付含退役站点：审批必须人工完成，CI 不自动批准，
	// 待审批状态直接按待人工处置收尾（见 driveDeploy）。
	manualOnly bool
}

// applyBackoffCap 是排队退避的增长上限：节点单飞串行十来个交付，每个跑完
// 一轮才有空位，退避到上限后转为恒定节奏重试。
const applyBackoffCap = time.Minute

// noteBusy 记一次撞 409：退避时长翻倍（不低于轮询节奏、不高于上限），并给出
// 下次允许打 apply 的最早时间。
func (st *applyDrive) noteBusy(base time.Duration) {
	next := st.backoff * 2
	if next > applyBackoffCap {
		next = applyBackoffCap
	}
	if next < base {
		next = base
	}
	st.backoff = next
	st.nextApply = time.Now().Add(next)
}

// reset 在 apply 被受理（202）后恢复常态节奏。
func (st *applyDrive) reset(base time.Duration) {
	st.backoff = base
	st.nextApply = time.Time{}
}

// driveDeploy 在 waitForDeploy 的基础上加入自动批准/应用：pending-approval 时
// 走 autoApproveAndApply，approved 时按退避节奏重试 apply（单飞被占就指数退避
// 排队再试），直到 applied/failed/rejected 等真终态。
// deadline 前的 404 视为交付尚未被编排面发现，deadline 前的瞬时连接故障视为
// 编排面在重启，两者都继续轮询而不是报废交付。
// 重批不设轮数上限：多仓并行时编排面串行 apply，每次别仓 apply 完成都会让
// 本仓计划的基线漂移、批准被作废退回 pending-approval，队列尾部的仓要反复
// 重批多次才轮得到；唯一兜底是 deadline（超时显式报错）。
// opts 定制推进策略：含退役站点的交付置 manualOnly，待审批时不自动批准。
func driveDeploy(ctx context.Context, d *deployClient, deliveryID string, interval, timeout time.Duration, out io.Writer, opts ...func(*applyDrive)) (model.DeployDeliveryDetail, error) {
	deadline := time.Now().Add(timeout)
	var last model.DeployDeliveryDetail
	st := applyDrive{backoff: interval}
	for _, opt := range opts {
		opt(&st)
	}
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
			switch {
			case state == model.DeployStatePendingApproval:
				if st.manualOnly {
					// 退役交付：审批留给人工，按待人工处置收尾，绝不自动批准。
					return detail, nil
				}
				// 批准/应用轮照常走，但不再 continue 空转：统一落到轮询节流。
				if err := d.autoApproveAndApply(ctx, deliveryID, interval, deadline, out, &st); err != nil {
					if transientDeployErr(err) && time.Now().Before(deadline) {
						progressf(out, "  approve/apply round interrupted: %v (retrying)\n", err)
					} else {
						return detail, err
					}
				}
			case state == model.DeployStateApproved:
				// approved 却不是 applying：要么 apply 从没送达（含在途被连接故障
				// 吞掉），要么上一笔在途时被单飞挡回，要么批准因漂移作废。
				// 排队退避窗口内先不打，出窗再试——受理、排队、瞬时失败、漂移
				// 退回都继续轮询（排队语义），不能让并行交付停在 approved 直到超时。
				if !time.Now().Before(st.nextApply) {
					if err := d.apply(ctx, deliveryID); err != nil {
						switch {
						case errors.Is(err, errApplyBusy):
							st.noteBusy(interval)
							progressf(out, "  apply queued: another apply is in flight (back off %s)\n", st.backoff)
						case isDriftRejection(err):
							st.approvedDigest = "" // 批准绑定作废，重批前必须拿新指纹
						case transientDeployErr(err):
						default:
							return detail, fmt.Errorf("apply delivery %s: %w", deliveryID, err)
						}
					} else {
						st.reset(interval)
						progressf(out, "  apply requested\n")
					}
				}
			case model.DeployTerminal(state):
				return detail, nil
			}
		}
		if !time.Now().Before(deadline) {
			return last, fmt.Errorf("delivery %s did not reach a terminal deploy state within %s (last state %q)", deliveryID, timeout, last.DeployState())
		}
		// 排队退避窗口内把睡眠拉长到退避到期，busy 期间不做无效轮询。
		wait := interval
		if until := time.Until(st.nextApply); until > wait {
			wait = until
		}
		if rem := time.Until(deadline); wait > rem {
			wait = rem
		}
		select {
		case <-ctx.Done():
			return last, ctx.Err()
		case <-time.After(wait):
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
