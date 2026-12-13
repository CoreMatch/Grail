package model

// 本文件定义交付版本（delivery version）线上结构：字段名与声明顺序即规范
// JSON（见包注释的规范化约定）。服务端分配 seq 与 issuer，提交请求体是
// DeliveryManifest 去掉这两个字段的 SubmitDeliveryRequest。

// EnvManifestRef 是环境清单的固定引用：路径、环境仓修订与文件内容摘要。
type EnvManifestRef struct {
	Path     string `json:"path"`
	Revision string `json:"revision"` // 环境清单所属仓库的提交
	Digest   string `json:"digest"`   // sha256:<64hex>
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

// DeliveryManifest 是被签名的交付版本负载。
type DeliveryManifest struct {
	DeliveryID  string              `json:"delivery_id"`
	Seq         int64               `json:"seq"`    // 服务端分配
	Issuer      string              `json:"issuer"` // 服务端分配
	IssuedAt    string              `json:"issued_at"`
	Environment string              `json:"environment"`
	EnvManifest EnvManifestRef      `json:"env_manifest"`
	Services    []DeliveryService   `json:"services"`
	Migrations  []DeliveryMigration `json:"migrations"`
	Constraints DeliveryConstraints `json:"constraints"`
}

// SubmitDeliveryRequest 是 POST /v1/deliveries 的请求体：
// DeliveryManifest 去掉服务端分配的 seq 与 issuer。
type SubmitDeliveryRequest struct {
	DeliveryID  string              `json:"delivery_id"`
	IssuedAt    string              `json:"issued_at"`
	Environment string              `json:"environment"`
	EnvManifest EnvManifestRef      `json:"env_manifest"`
	Services    []DeliveryService   `json:"services"`
	Migrations  []DeliveryMigration `json:"migrations"`
	Constraints DeliveryConstraints `json:"constraints"`
}

// DeliverySummary 是交付版本的摘要视图（GET /v1/deliveries 列表元素）。
// 提交与按 ID 查询的响应是签名信封，不是这个摘要：见 grail ci 的验签流程。
type DeliverySummary struct {
	DeliveryID   string `json:"delivery_id"`
	Seq          int64  `json:"seq"`
	Issuer       string `json:"issuer"`
	IssuedAt     string `json:"issued_at"`
	Environment  string `json:"environment"`
	ServiceCount int    `json:"service_count"`
	EnvRevision  string `json:"env_revision"`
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
