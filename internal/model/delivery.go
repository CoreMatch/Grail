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
type DeliveryService struct {
	ServiceID string           `json:"service_id"`
	GitRepo   string           `json:"git_repo"`
	PanelName string           `json:"panel_name"`
	Commit    string           `json:"commit"`
	Artifact  DeliveryArtifact `json:"artifact"`
	Desired   DesiredState     `json:"desired"`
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

// DeliverySummary 是交付版本的摘要视图（列表与提交响应共用）。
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

// DeployEffectiveVersion 是部署侧记录的某个服务实际生效的版本。
type DeployEffectiveVersion struct {
	ServiceID string `json:"service_id"`
	Version   string `json:"version"`
	Digest    string `json:"digest,omitempty"`
	Outcome   string `json:"outcome,omitempty"`
}

// DeployRollback 是部署失败后的回滚结果。
type DeployRollback struct {
	Performed bool   `json:"performed"`
	State     string `json:"state,omitempty"`
	Detail    string `json:"detail,omitempty"`
}

// DeployDeliveryStatus 是 Cupbearer 部署侧对一次交付的执行记录
// （GET /api/v1/deploy/deliveries/{id}）。部署侧的契约仍在演进：解码只
// 取已知字段，state 与 status 两种字段名都接受，缺 state 视为契约不符。
type DeployDeliveryStatus struct {
	DeliveryID        string                   `json:"delivery_id"`
	State             string                   `json:"state"`
	Status            string                   `json:"status"`
	Environment       string                   `json:"environment,omitempty"`
	Detail            string                   `json:"detail,omitempty"`
	EffectiveVersions []DeployEffectiveVersion `json:"effective_versions"`
	Rollback          *DeployRollback          `json:"rollback"`
	ManualAction      string                   `json:"manual_action"`
	UpdatedAt         string                   `json:"updated_at,omitempty"`
}

// DeployState 返回部署状态值（state 优先，其次 status）。
func (s DeployDeliveryStatus) DeployState() string {
	if s.State != "" {
		return s.State
	}
	return s.Status
}
