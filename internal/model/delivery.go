package model

// 本文件定义交付版本（delivery version）线上结构：字段名与声明顺序即规范
// JSON（见包注释的规范化约定）。服务端分配 seq 与 issuer，提交请求体是
// DeliveryManifest 去掉这两个字段的 SubmitDeliveryRequest。

// EnvManifestRef 是环境清单的固定引用：路径、环境仓修订与文件内容摘要。
// Sites 是环境清单为本次交付各站点解析出的绑定（一站一条），随信封一起签名；
// 纯服务交付省略该数组，清单字节不变。
type EnvManifestRef struct {
	Path     string                `json:"path"`
	Revision string                `json:"revision"` // 环境清单所属仓库的提交
	Digest   string                `json:"digest"`   // sha256:<64hex>
	Sites    []DeliverySiteBinding `json:"sites,omitempty"`
}

// DeliverySiteTLS 是站点的 TLS 意图：http 不启用 TLS；existing 复用面板已有
// 证书（cert_ref 必填）；uploaded 由目标管理员凭据现场安装。mode 为 http 时
// redirect_https 必须为 false。
type DeliverySiteTLS struct {
	Mode          string `json:"mode"` // http | existing | uploaded
	CertRef       string `json:"cert_ref,omitempty"`
	RedirectHTTPS bool   `json:"redirect_https"`
}

// DeliverySiteBinding 是环境清单为一个站点解析出的部署绑定（env_manifest.sites
// 与 sites[].binding 共用同一形状）：面板管理器、目标服务器、域名与 TLS 意图。
// install_root 对 grail 站点必填；producer 站点由 producer 的输出目录推导。
type DeliverySiteBinding struct {
	ServiceID     string          `json:"service_id"`
	Manager       string          `json:"manager"` // aapanel | bt
	Server        string          `json:"server"`
	PrimaryDomain string          `json:"primary_domain"`
	Aliases       []string        `json:"aliases"`
	InstallRoot   string          `json:"install_root,omitempty"`
	TLS           DeliverySiteTLS `json:"tls"`
	Intent        string          `json:"intent"` // present | retire
}

// DeliverySiteProbe 是站点部署后的一个探测路径；file 可选（校验落盘文件）。
type DeliverySiteProbe struct {
	Path   string `json:"path"`
	Status int    `json:"status"`
	File   string `json:"file,omitempty"`
}

// DeliverySiteRedirect 是站点的一条重定向规则。
type DeliverySiteRedirect struct {
	From   string `json:"from"`
	To     string `json:"to"`
	Status int    `json:"status"` // 301 | 302 | 307 | 308
}

// DeliverySiteDesired 是站点的服务意图（routing/index/probes 必填）；
// redirects 与 depends_on 规范化为空数组而不是省略。
type DeliverySiteDesired struct {
	Routing   string                 `json:"routing"` // static | spa
	Index     string                 `json:"index"`
	Probes    []DeliverySiteProbe    `json:"probes"`
	Redirects []DeliverySiteRedirect `json:"redirects"`
	DependsOn []string               `json:"depends_on"`
}

// DeliverySite 是交付中的一个静态站点。content_source 为 grail 时携带
// git_repo/commit/artifact（产物平台必须是 static）；为 producer 时携带
// producer_service_id（必须是同一交付 services[] 的成员），不带产物与源码坐标。
// binding 是环境清单解析出的绑定，随交付一起签名。
type DeliverySite struct {
	ServiceID         string              `json:"service_id"`
	ContentSource     string              `json:"content_source"` // grail | producer
	GitRepo           string              `json:"git_repo,omitempty"`
	Commit            string              `json:"commit,omitempty"`
	ProducerServiceID string              `json:"producer_service_id,omitempty"`
	Artifact          *DeliveryArtifact   `json:"artifact,omitempty"`
	Desired           DeliverySiteDesired `json:"desired"`
	Binding           DeliverySiteBinding `json:"binding"`
}

// DeliveryArtifact 是交付引用的一个已签发产物（跨项目可引用此前签发的产物）。
type DeliveryArtifact struct {
	Project  string `json:"project"`
	Channel  string `json:"channel"`
	Version  string `json:"version"`
	Platform string `json:"platform"`
	Resource string `json:"resource"`
	Digest   string `json:"digest"` // sha256:<64hex>
	Size     int64  `json:"size"`
}

// DeliveryPort 是服务监听的一个端口。
type DeliveryPort struct {
	Name string `json:"name"`
	Port int    `json:"port"`
}

// HealthCheck 是部署后的健康判定。
type HealthCheck struct {
	Kind         string `json:"kind"`
	Target       string `json:"target"`
	ExpectStatus int    `json:"expect_status"`
}

// DesiredState 是服务的期望运行配置；DependsOn 填依赖服务的 service_id。
type DesiredState struct {
	Manager     string         `json:"manager"`
	InstallRoot string         `json:"install_root"`
	WorkDir     string         `json:"work_dir"`
	BinaryName  string         `json:"binary_name"`
	Ports       []DeliveryPort `json:"ports"`
	Domains     []string       `json:"domains"`
	DependsOn   []string       `json:"depends_on"`
	Health      HealthCheck    `json:"health"`
	ConfigRefs  []string       `json:"config_refs"`
}

// DeliveryService 是交付中的一个服务：构建来源、产物与期望配置。
// 服务 ID 与 Git 仓名、面板显示名分别记录。
// Artifact 是可执行产物（旧契约的单产物字段，消费方仍在读）；Artifacts 按声明
// 顺序给出该服务交付的全部产物（可执行产物 + 前端归档等附属产物），首个即
// Artifact。只有一个产物时省略该数组，单产物服务的清单与交付 ID 逐字节不变。
type DeliveryService struct {
	ServiceID string             `json:"service_id"`
	GitRepo   string             `json:"git_repo"`
	PanelName string             `json:"panel_name"`
	Commit    string             `json:"commit"`
	Artifact  DeliveryArtifact   `json:"artifact"`
	Artifacts []DeliveryArtifact `json:"artifacts,omitempty"`
	Desired   DesiredState       `json:"desired"`
}

// DeliveryMigration 是跨仓拓扑迁移意图。
type DeliveryMigration struct {
	Kind          string   `json:"kind"`
	From          []string `json:"from"`
	To            []string `json:"to"`
	Preconditions []string `json:"preconditions"`
	Cutover       []string `json:"cutover"`
	RetireWhen    string   `json:"retire_when"`
	DataHandling  string   `json:"data_handling"`
	Recovery      string   `json:"recovery"`
}

// DeliveryConstraints 是部署约束：可部署基线、变更范围、所需适配器能力、
// 验证条件与运维审批要求。
type DeliveryConstraints struct {
	Baseline             string   `json:"baseline"`
	ChangeScope          []string `json:"change_scope"`
	RequiredCapabilities []string `json:"required_capabilities"`
	Verification         []string `json:"verification"`
	ApprovalRequired     bool     `json:"approval_required"`
}

// DeliveryManifest 是被签名的交付版本负载。含静态站点时 schema_version 为 2
// 且 sites 非空；纯服务交付省略这两个字段，清单与交付 ID 逐字节不变。
type DeliveryManifest struct {
	SchemaVersion int                 `json:"schema_version,omitempty"`
	DeliveryID    string              `json:"delivery_id"`
	Seq           int64               `json:"seq"`    // 服务端分配
	Issuer        string              `json:"issuer"` // 服务端分配
	IssuedAt      string              `json:"issued_at"`
	Environment   string              `json:"environment"`
	EnvManifest   EnvManifestRef      `json:"env_manifest"`
	Services      []DeliveryService   `json:"services"`
	Sites         []DeliverySite      `json:"sites,omitempty"`
	Migrations    []DeliveryMigration `json:"migrations"`
	Constraints   DeliveryConstraints `json:"constraints"`
}

// SubmitDeliveryRequest 是 POST /v1/deliveries 的请求体：
// DeliveryManifest 去掉服务端分配的 seq 与 issuer。
type SubmitDeliveryRequest struct {
	DeliveryID    string              `json:"delivery_id"`
	SchemaVersion int                 `json:"schema_version,omitempty"`
	IssuedAt      string              `json:"issued_at"`
	Environment   string              `json:"environment"`
	EnvManifest   EnvManifestRef      `json:"env_manifest"`
	Services      []DeliveryService   `json:"services"`
	Sites         []DeliverySite      `json:"sites,omitempty"`
	Migrations    []DeliveryMigration `json:"migrations"`
	Constraints   DeliveryConstraints `json:"constraints"`
}

// DeliverySummary 是交付版本的摘要视图（GET /v1/deliveries 列表元素）。
// 提交与按 ID 查询的响应是签名信封，不是这个摘要：见 grail ci 的验签流程。
type DeliverySummary struct {
	DeliveryID   string   `json:"delivery_id"`
	Seq          int64    `json:"seq"`
	Issuer       string   `json:"issuer"`
	IssuedAt     string   `json:"issued_at"`
	Environment  string   `json:"environment"`
	ServiceCount int      `json:"service_count"`
	Sites        []string `json:"sites,omitempty"` // 站点 service_id 列表
	EnvRevision  string   `json:"env_revision"`
}

// DeliveryList 是交付版本的分页列表（GET /v1/deliveries）。
type DeliveryList struct {
	Deliveries []DeliverySummary `json:"deliveries"`
	Cursor     string            `json:"cursor"`
}

// DeployDeliveryState 是部署侧对一次已发现交付的本地处置状态
// （MC-Contract ha-cupbearer.yaml 1.18.0 的 DeployDeliveryState 枚举）。
const (
	DeployStateDiscovered      = "discovered"
	DeployStateRegistered      = "registered"
	DeployStatePendingApproval = "pending-approval"
	DeployStateApproved        = "approved"
	DeployStateApplying        = "applying"
	DeployStateApplied         = "applied"
	DeployStateFailed          = "failed"
	DeployStateRejected        = "rejected"
)

// DeployPlanStep 是计划中的一个有序步骤（1.18.0 的 DeployPlanStep）。
type DeployPlanStep struct {
	Name           string `json:"name"`
	Action         string `json:"action"`
	Target         string `json:"target,omitempty"`
	Detail         string `json:"detail,omitempty"`
	DetailCode     string `json:"detail_code,omitempty"`
	Rollbackable   bool   `json:"rollbackable,omitempty"`
	Downtime       bool   `json:"downtime,omitempty"`
	Data           bool   `json:"data,omitempty"`
	ManualRecovery bool   `json:"manual_recovery,omitempty"`
}

// DeployDeliveryPlan 是部署侧为一次交付推导出的计划（1.18.0 的 DeployDeliveryPlan）。
type DeployDeliveryPlan struct {
	PlanDigest    string           `json:"plan_digest"`
	Baseline      string           `json:"baseline"`
	PolicyVersion string           `json:"policy_version"`
	CreatedAt     string           `json:"created_at,omitempty"`
	Steps         []DeployPlanStep `json:"steps"`
}

// DeployDeliveryApproval 是当前计划的批准状态（1.18.0 的 DeployDeliveryApproval）。
type DeployDeliveryApproval struct {
	Required   bool   `json:"required"`
	Approved   bool   `json:"approved"`
	PlanDigest string `json:"plan_digest,omitempty"`
	ApprovedAt string `json:"approved_at,omitempty"`
	ApprovedBy string `json:"approved_by,omitempty"`
}

// DeployStepRecord 是执行记录中的一个步骤结果（1.18.0 的 OrchestrationStepRecord）。
type DeployStepRecord struct {
	Name       string `json:"name"`
	OK         bool   `json:"ok"`
	Detail     string `json:"detail,omitempty"`
	DetailCode string `json:"detail_code,omitempty"`
}

// DeployExecutionRecord 是一次计划执行尝试（1.18.0 的 DeployExecutionRecord）。
type DeployExecutionRecord struct {
	ID         string             `json:"id"`
	PlanDigest string             `json:"plan_digest,omitempty"`
	State      string             `json:"state"` // running | done | failed
	StartedAt  string             `json:"started_at"`
	FinishedAt string             `json:"finished_at,omitempty"`
	Steps      []DeployStepRecord `json:"steps,omitempty"`
	Notes      []string           `json:"notes,omitempty"`
}

// DeployDeliveryDetail 是部署侧对一次交付的完整本地视图
// （GET /api/v1/deploy/deliveries/{id}，1.18.0 的 DeployDeliveryDetail）。
type DeployDeliveryDetail struct {
	DeliveryID        string                  `json:"delivery_id"`
	Seq               int64                   `json:"seq,omitempty"`
	Environment       string                  `json:"environment,omitempty"`
	IssuedAt          string                  `json:"issued_at,omitempty"`
	DiscoveredAt      string                  `json:"discovered_at,omitempty"`
	State             string                  `json:"state"`
	PolicyDecision    string                  `json:"policy_decision,omitempty"`
	MatchedRule       string                  `json:"matched_rule,omitempty"`
	PendingReason     string                  `json:"pending_reason,omitempty"`
	PendingReasonCode string                  `json:"pending_reason_code,omitempty"`
	Services          []string                `json:"services,omitempty"`
	Plan              *DeployDeliveryPlan     `json:"plan,omitempty"`
	Approval          *DeployDeliveryApproval `json:"approval,omitempty"`
	Executions        []DeployExecutionRecord `json:"executions,omitempty"`
}

// DeployEnvelope 是部署面统一响应外壳（1.18.0 的 ResponseEnvelope + data）。
type DeployEnvelope struct {
	Success bool                 `json:"success"`
	Message string               `json:"message"`
	Error   string               `json:"error,omitempty"`
	Data    DeployDeliveryDetail `json:"data"`
}

// DeployState 返回部署状态值。
func (s DeployDeliveryDetail) DeployState() string {
	return s.State
}

// DeployTerminal 判断部署状态是否为终态（1.18.0 枚举）：
// applied / failed / rejected 是终态；pending-approval 与 registered 也视为
// 终态——前者要人批准、后者只登记不应用，轮询推不动，必须报告为待人工动作。
func DeployTerminal(state string) bool {
	switch state {
	case DeployStateApplied, DeployStateFailed, DeployStateRejected,
		DeployStatePendingApproval, DeployStateRegistered:
		return true
	}
	return false
}

// DeploySucceeded 判断终态是否为成功应用。
func DeploySucceeded(state string) bool {
	return state == DeployStateApplied
}

// DeployNeedsOperator 判断终态是否仍需运维动作（等待批准或仅登记）。
func DeployNeedsOperator(state string) bool {
	return state == DeployStatePendingApproval || state == DeployStateRegistered
}
