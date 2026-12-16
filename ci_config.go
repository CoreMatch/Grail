package main

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"Grail/internal/signing"
)

// delivery.yaml 是交付配置的单一事实源：项目声明构建配方与运行需求，
// 项目组声明跨仓组合，环境声明原站、部署端与环境清单。解析是严格的：
// 未知字段、缺失必填、类型不符一律报错，绝不静默补默认值。
// 秘密不进文件：令牌只从环境变量读取（见 README）。

type deliveryConfig struct {
	Projects     map[string]*projectConfig     `yaml:"projects"`
	Groups       map[string][]string           `yaml:"groups"`
	Environments map[string]*environmentConfig `yaml:"environments"`
	// After 是本仓在 `grail ci all` 里必须排在其后的其他仓：值为相对扫描根目录的
	// 清单目录标签（如 hrpauth、matchcore/MatchCoreArena-Server），也接受全局唯一
	// 的目录名。只声明跨仓顺序，单仓执行（--config/--project/--group）时忽略。
	After []string `yaml:"after"`
}

type projectConfig struct {
	Repo         *string `yaml:"repo"`
	GitRepo      string  `yaml:"git_repo"`
	ServiceID    *string `yaml:"service_id"`
	GrailProject *string `yaml:"grail_project"`
	Channel      *string `yaml:"channel"`
	// Kind 区分服务与静态站点：缺省 service；static_site 交付站点而不是进程。
	Kind string `yaml:"kind"`
	// ContentSource 仅 static_site 使用：grail 由本仓构建站点归档；producer
	// 站点不在 delivery.yaml 声明（单一事实源是 producer 的 deploy-manifest
	// facts.static_site），此处声明 producer 会被拒绝。
	ContentSource string             `yaml:"content_source"`
	Site          *siteConfig        `yaml:"site"`
	Build         *buildConfig       `yaml:"build"`
	DependsOn     []string           `yaml:"depends_on"`
	Desired       *desiredConfig     `yaml:"desired"`
	Migrations    []migrationConfig  `yaml:"migrations"`
	Constraints   *constraintsConfig `yaml:"constraints"`
}

// siteConfig 是静态站点的服务意图（routing/index/probes/redirects）。
// 环境归属的字段（manager/域名/install_root/TLS）只来自环境清单的 sites 绑定，
// 不在此声明；depends_on 缺省回落到项目级 depends_on。
type siteConfig struct {
	Routing   string               `yaml:"routing"` // static（缺省）| spa
	Index     string               `yaml:"index"`   // 缺省 index.html
	Probes    []siteProbeConfig    `yaml:"probes"`
	Redirects []siteRedirectConfig `yaml:"redirects"`
	DependsOn []string             `yaml:"depends_on"`
}

type siteProbeConfig struct {
	Path   *string `yaml:"path"`
	Status *int    `yaml:"status"`
	File   string  `yaml:"file"`
}

type siteRedirectConfig struct {
	From   *string `yaml:"from"`
	To     *string `yaml:"to"`
	Status *int    `yaml:"status"`
}

type buildConfig struct {
	Check     []string          `yaml:"check"`
	Build     []string          `yaml:"build"`
	Env       map[string]string `yaml:"env"`
	Platforms []string          `yaml:"platforms"`
	Artifacts []artifactConfig  `yaml:"artifacts"`
}

type artifactConfig struct {
	Resource *string `yaml:"resource"`
	Path     *string `yaml:"path"`
	Platform *string `yaml:"platform"`
}

type desiredConfig struct {
	Manager     *string       `yaml:"manager"`
	InstallRoot *string       `yaml:"install_root"`
	WorkDir     string        `yaml:"work_dir"`
	BinaryName  *string       `yaml:"binary_name"`
	PanelName   *string       `yaml:"panel_name"`
	Ports       []portConfig  `yaml:"ports"`
	Domains     []string      `yaml:"domains"`
	Health      *healthConfig `yaml:"health"`
	ConfigRefs  []string      `yaml:"config_refs"`
}

type portConfig struct {
	Name *string `yaml:"name"`
	Port *int    `yaml:"port"`
}

type healthConfig struct {
	Kind         *string `yaml:"kind"`
	Target       *string `yaml:"target"`
	ExpectStatus *int    `yaml:"expect_status"`
}

type migrationConfig struct {
	Kind          *string   `yaml:"kind"`
	From          *[]string `yaml:"from"`
	To            *[]string `yaml:"to"`
	Preconditions []string  `yaml:"preconditions"`
	Cutover       []string  `yaml:"cutover"`
	RetireWhen    string    `yaml:"retire_when"`
	DataHandling  string    `yaml:"data_handling"`
	Recovery      string    `yaml:"recovery"`
}

type constraintsConfig struct {
	Baseline             string   `yaml:"baseline"`
	ChangeScope          []string `yaml:"change_scope"`
	RequiredCapabilities []string `yaml:"required_capabilities"`
	Verification         []string `yaml:"verification"`
	ApprovalRequired     *bool    `yaml:"approval_required"`
}

type environmentConfig struct {
	GrailBaseURL     *string `yaml:"grail_base_url"`
	CupbearerBaseURL string  `yaml:"cupbearer_base_url"`
	EnvManifest      *string `yaml:"env_manifest"`
	Platform         string  `yaml:"platform"`
	// RootPublicKey 是本环境原站的根公钥（base64 的 ed25519 公钥，32 字节）：
	// 交付记录必须先用它验签才被信任。它是公开的签名密钥、不是秘密，但环境变量
	// GRAIL_ROOT_PUBLIC_KEY 优先，便于运行者集中钉住同一把锚点。
	RootPublicKey string `yaml:"root_public_key"`
}

// loadDeliveryConfig 读取并严格解析交付配置，返回配置、配置文件所在目录
// 与文件内容摘要（本次交付固定的输入之一）。
func loadDeliveryConfig(path string) (*deliveryConfig, string, string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, "", "", fmt.Errorf("read delivery config: %w", err)
	}
	cfg := &deliveryConfig{}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(cfg); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, "", "", fmt.Errorf("%s is empty", path)
		}
		return nil, "", "", fmt.Errorf("parse %s: %w", path, err)
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, "", "", fmt.Errorf("%s must contain exactly one YAML document", path)
	}
	baseDir, err := filepath.Abs(filepath.Dir(path))
	if err != nil {
		return nil, "", "", err
	}
	return cfg, baseDir, digestBytes(data), nil
}

// validate 校验整份配置（不只选中项）。deliver 为真时要求每个项目都声明
// 期望配置与部署约束、环境声明环境清单——交付必须完整，缺项即报错。
func (c *deliveryConfig) validate(deliver bool) error {
	v := &configErrors{}
	if len(c.Projects) == 0 {
		v.add("projects must not be empty")
	}
	if len(c.Environments) == 0 {
		v.add("environments must not be empty")
	}
	serviceIDs := map[string]string{}
	for _, name := range sortedKeys(c.Projects) {
		project := c.Projects[name]
		if project == nil {
			v.addf("projects.%s must be a mapping", name)
			continue
		}
		c.validateProject(name, project, serviceIDs, deliver, v)
	}
	for _, name := range sortedKeys(c.Groups) {
		c.validateGroup(name, c.Groups[name], v)
	}
	for _, name := range sortedKeys(c.Environments) {
		c.validateEnvironment(name, c.Environments[name], deliver, v)
	}
	if cycle := c.dependencyCycle(); cycle != nil {
		v.addf("depends_on forms a cycle: %s", strings.Join(cycle, " -> "))
	}
	return v.err()
}

func (c *deliveryConfig) validateProject(name string, project *projectConfig, serviceIDs map[string]string, deliver bool, v *configErrors) {
	path := "projects." + name
	if project.Repo == nil || *project.Repo == "" {
		v.addf("%s.repo is required", path)
	}
	if project.GitRepo != "" && strings.ContainsAny(project.GitRepo, " \t\n") {
		v.addf("%s.git_repo must not contain whitespace", path)
	}
	if project.ServiceID == nil || *project.ServiceID == "" {
		v.addf("%s.service_id is required", path)
	} else if other, ok := serviceIDs[*project.ServiceID]; ok {
		v.addf("%s.service_id %q is already used by %s", path, *project.ServiceID, other)
	} else {
		serviceIDs[*project.ServiceID] = name
	}
	if project.GrailProject == nil || *project.GrailProject == "" {
		v.addf("%s.grail_project is required", path)
	}
	if project.Channel == nil || *project.Channel == "" {
		v.addf("%s.channel is required", path)
	}
	switch project.Kind {
	case "", "service":
		if project.ContentSource != "" {
			v.addf("%s.content_source is only valid for kind static_site", path)
		}
		if project.Site != nil {
			v.addf("%s.site is only valid for kind static_site", path)
		}
	case "static_site":
		c.validateStaticSite(name, path, project, v)
	default:
		v.addf("%s.kind %q must be service or static_site", path, project.Kind)
	}
	validateBuild(path+".build", project.Build, v)

	seen := map[string]bool{}
	for _, dep := range project.DependsOn {
		switch {
		case dep == name:
			v.addf("%s.depends_on must not reference itself", path)
		case c.Projects[dep] == nil:
			v.addf("%s.depends_on references unknown project %q", path, dep)
		case seen[dep]:
			v.addf("%s.depends_on lists %q twice", path, dep)
		}
		seen[dep] = true
	}

	for i, migration := range project.Migrations {
		validateMigration(fmt.Sprintf("%s.migrations[%d]", path, i), migration, v)
	}

	if project.Desired == nil {
		if deliver && project.Kind != "static_site" {
			v.addf("%s.desired is required when submitting a delivery", path)
		}
	} else {
		validateDesired(path+".desired", project.Desired, v)
	}
	if project.Constraints == nil {
		if deliver {
			v.addf("%s.constraints is required when submitting a delivery", path)
		}
	} else {
		validateConstraints(path+".constraints", project.Constraints, v)
	}
}

// validateStaticSite 校验静态站点项目：内容来源只接受 grail（producer 站点的
// 单一事实源是 producer 的 deploy-manifest facts.static_site）；服务意图在 site
// 块，环境归属字段不在项目里声明；站点归档只有 static 平台。
func (c *deliveryConfig) validateStaticSite(name, path string, project *projectConfig, v *configErrors) {
	switch project.ContentSource {
	case "grail":
	case "producer":
		v.addf("%s.content_source producer sites are declared by the producer's deploy-manifest facts.static_site, not in delivery.yaml", path)
	case "":
		v.addf("%s.content_source is required for kind static_site", path)
	default:
		v.addf("%s.content_source %q must be grail or producer", path, project.ContentSource)
	}
	if project.Desired != nil {
		v.addf("%s.desired is not used for static_site: serving intent lives in site, environment binding lives in the env manifest sites", path)
	}
	if project.Site == nil {
		v.addf("%s.site is required for kind static_site", path)
	} else {
		c.validateSite(name, path+".site", project.Site, v)
	}
	if project.Build != nil {
		for _, platform := range project.Build.Platforms {
			if platform != "static" {
				v.addf("%s.build.platforms must be exactly [static] for static_site", path)
				break
			}
		}
		for i, artifact := range project.Build.Artifacts {
			if artifact.Platform != nil && *artifact.Platform != "static" {
				v.addf("%s.build.artifacts[%d].platform must be static for static_site", path, i)
			}
		}
	}
}

func (c *deliveryConfig) validateSite(name, path string, site *siteConfig, v *configErrors) {
	switch site.Routing {
	case "", "static", "spa":
	default:
		v.addf("%s.routing %q must be static or spa", path, site.Routing)
	}
	if len(site.Probes) == 0 {
		v.addf("%s.probes must list at least one probe", path)
	}
	for i, probe := range site.Probes {
		item := fmt.Sprintf("%s.probes[%d]", path, i)
		if probe.Path == nil || !strings.HasPrefix(*probe.Path, "/") {
			v.addf("%s.path must start with /", item)
		}
		if probe.Status == nil || *probe.Status < 100 || *probe.Status > 599 {
			v.addf("%s.status must be within 100..599", item)
		}
	}
	for i, redirect := range site.Redirects {
		item := fmt.Sprintf("%s.redirects[%d]", path, i)
		if redirect.From == nil || !strings.HasPrefix(*redirect.From, "/") {
			v.addf("%s.from must start with /", item)
		}
		if redirect.To == nil || *redirect.To == "" {
			v.addf("%s.to is required", item)
		}
		if redirect.Status == nil {
			v.addf("%s.status is required", item)
		} else if *redirect.Status != 301 && *redirect.Status != 302 && *redirect.Status != 307 && *redirect.Status != 308 {
			v.addf("%s.status must be 301, 302, 307 or 308", item)
		}
	}
	seen := map[string]bool{}
	for _, dep := range site.DependsOn {
		switch {
		case dep == name:
			v.addf("%s.depends_on must not reference itself", path)
		case c.Projects[dep] == nil:
			v.addf("%s.depends_on references unknown project %q", path, dep)
		case seen[dep]:
			v.addf("%s.depends_on lists %q twice", path, dep)
		}
		seen[dep] = true
	}
}

func validateBuild(path string, build *buildConfig, v *configErrors) {
	if build == nil {
		v.addf("%s is required", path)
		return
	}
	if len(build.Build) == 0 {
		v.addf("%s.build must list at least one command", path)
	}
	for i, command := range build.Check {
		if strings.TrimSpace(command) == "" {
			v.addf("%s.check[%d] must not be empty", path, i)
		}
	}
	for i, command := range build.Build {
		if strings.TrimSpace(command) == "" {
			v.addf("%s.build[%d] must not be empty", path, i)
		}
	}
	for _, key := range sortedKeys(build.Env) {
		if key == "" {
			v.addf("%s.env has an empty key", path)
		}
	}
	if len(build.Platforms) == 0 {
		v.addf("%s.platforms must list at least one platform", path)
	}
	platforms := map[string]bool{}
	for i, platform := range build.Platforms {
		if platform == "" {
			v.addf("%s.platforms[%d] must not be empty", path, i)
			continue
		}
		if platforms[platform] {
			v.addf("%s.platforms lists %q twice", path, platform)
		}
		platforms[platform] = true
	}
	if len(build.Artifacts) == 0 {
		v.addf("%s.artifacts must list at least one artifact", path)
	}
	covered := map[string]bool{}
	resources := map[string]bool{}
	for i, artifact := range build.Artifacts {
		item := fmt.Sprintf("%s.artifacts[%d]", path, i)
		if artifact.Resource == nil || *artifact.Resource == "" {
			v.addf("%s.resource is required", item)
		}
		if artifact.Path == nil || *artifact.Path == "" {
			v.addf("%s.path is required", item)
		}
		if artifact.Platform == nil || *artifact.Platform == "" {
			v.addf("%s.platform is required", item)
			continue
		}
		if !platforms[*artifact.Platform] {
			v.addf("%s.platform %q is not declared in platforms", item, *artifact.Platform)
		}
		if artifact.Resource != nil {
			key := *artifact.Resource + "/" + *artifact.Platform
			if resources[key] {
				v.addf("%s duplicates resource %q on platform %q", item, *artifact.Resource, *artifact.Platform)
			}
			resources[key] = true
		}
		covered[*artifact.Platform] = true
	}
	for _, platform := range build.Platforms {
		if !covered[platform] {
			v.addf("%s declares platform %q without an artifact", path, platform)
		}
	}
}

func validateMigration(path string, migration migrationConfig, v *configErrors) {
	if migration.Kind == nil || *migration.Kind == "" {
		v.addf("%s.kind is required", path)
	}
	if migration.From == nil || len(*migration.From) == 0 {
		v.addf("%s.from must list at least one service", path)
	} else {
		validateStrings(path+".from", *migration.From, v)
	}
	if migration.To == nil {
		v.addf("%s.to is required (an empty list retires every service in from)", path)
	} else {
		validateStrings(path+".to", *migration.To, v)
	}
	validateStrings(path+".preconditions", migration.Preconditions, v)
	validateStrings(path+".cutover", migration.Cutover, v)
}

func validateDesired(path string, desired *desiredConfig, v *configErrors) {
	if desired.Manager == nil || *desired.Manager == "" {
		v.addf("%s.manager is required", path)
	}
	if desired.InstallRoot == nil || *desired.InstallRoot == "" {
		v.addf("%s.install_root is required", path)
	}
	if desired.BinaryName == nil || *desired.BinaryName == "" {
		v.addf("%s.binary_name is required", path)
	}
	if desired.PanelName == nil || *desired.PanelName == "" {
		v.addf("%s.panel_name is required", path)
	}
	if desired.Health == nil {
		v.addf("%s.health is required", path)
	} else {
		if desired.Health.Kind == nil || *desired.Health.Kind == "" {
			v.addf("%s.health.kind is required", path)
		}
		if desired.Health.Target == nil || *desired.Health.Target == "" {
			v.addf("%s.health.target is required", path)
		}
		if desired.Health.ExpectStatus == nil {
			v.addf("%s.health.expect_status is required", path)
		} else if *desired.Health.ExpectStatus < 100 || *desired.Health.ExpectStatus > 599 {
			v.addf("%s.health.expect_status %d is not an HTTP status", path, *desired.Health.ExpectStatus)
		}
	}
	names := map[string]bool{}
	for i, port := range desired.Ports {
		item := fmt.Sprintf("%s.ports[%d]", path, i)
		if port.Name == nil || *port.Name == "" {
			v.addf("%s.name is required", item)
		} else {
			if names[*port.Name] {
				v.addf("%s.name %q is declared twice", item, *port.Name)
			}
			names[*port.Name] = true
		}
		if port.Port == nil {
			v.addf("%s.port is required", item)
		} else if *port.Port < 1 || *port.Port > 65535 {
			v.addf("%s.port %d is out of range", item, *port.Port)
		}
	}
	validateStrings(path+".domains", desired.Domains, v)
	validateStrings(path+".config_refs", desired.ConfigRefs, v)
}

func validateConstraints(path string, constraints *constraintsConfig, v *configErrors) {
	if len(constraints.ChangeScope) == 0 {
		v.addf("%s.change_scope must list at least one scope", path)
	}
	validateStrings(path+".change_scope", constraints.ChangeScope, v)
	if len(constraints.RequiredCapabilities) == 0 {
		v.addf("%s.required_capabilities must list at least one capability", path)
	}
	validateStrings(path+".required_capabilities", constraints.RequiredCapabilities, v)
	validateStrings(path+".verification", constraints.Verification, v)
	if constraints.ApprovalRequired == nil {
		v.addf("%s.approval_required is required (declare it explicitly)", path)
	}
}

func validateStrings(path string, values []string, v *configErrors) {
	for i, value := range values {
		if strings.TrimSpace(value) == "" {
			v.addf("%s[%d] must not be empty", path, i)
		}
	}
}

func (c *deliveryConfig) validateGroup(name string, members []string, v *configErrors) {
	path := "groups." + name
	if len(members) == 0 {
		v.addf("%s must list at least one project", path)
	}
	seen := map[string]bool{}
	for _, member := range members {
		switch {
		case c.Projects[member] == nil:
			v.addf("%s references unknown project %q", path, member)
		case seen[member]:
			v.addf("%s lists %q twice", path, member)
		}
		seen[member] = true
	}
}

func (c *deliveryConfig) validateEnvironment(name string, env *environmentConfig, deliver bool, v *configErrors) {
	path := "environments." + name
	if env == nil {
		v.addf("%s must be a mapping", path)
		return
	}
	if env.GrailBaseURL == nil || *env.GrailBaseURL == "" {
		v.addf("%s.grail_base_url is required", path)
	} else if !validOrigin(*env.GrailBaseURL) {
		v.addf("%s.grail_base_url %q must be an HTTP(S) origin URL", path, *env.GrailBaseURL)
	}
	if env.CupbearerBaseURL != "" && !validOrigin(env.CupbearerBaseURL) {
		v.addf("%s.cupbearer_base_url %q must be an HTTP(S) origin URL", path, env.CupbearerBaseURL)
	}
	if env.EnvManifest == nil || *env.EnvManifest == "" {
		if deliver {
			v.addf("%s.env_manifest is required when submitting a delivery", path)
		}
	}
	// 信任锚可以是文件里钉住的公钥（公开的签名密钥），格式错了要早报。
	if env.RootPublicKey != "" {
		if _, err := signing.DecodePublicKey(env.RootPublicKey); err != nil {
			v.addf("%s.root_public_key is not a pinned Grail root public key: %s", path, err)
		}
	}
}

// dependencyCycle 返回首个依赖环（项目名序列）；无环时返回 nil。
func (c *deliveryConfig) dependencyCycle() []string {
	const (
		visiting = 1
		done     = 2
	)
	state := map[string]int{}
	var stack []string
	var cycle []string
	var walk func(name string) bool
	walk = func(name string) bool {
		state[name] = visiting
		stack = append(stack, name)
		project := c.Projects[name]
		if project != nil {
			for _, dep := range project.DependsOn {
				if c.Projects[dep] == nil {
					continue
				}
				switch state[dep] {
				case visiting:
					for i, entry := range stack {
						if entry == dep {
							cycle = append(append([]string{}, stack[i:]...), dep)
							break
						}
					}
					return true
				case done:
				default:
					if walk(dep) {
						return true
					}
				}
			}
		}
		stack = stack[:len(stack)-1]
		state[name] = done
		return false
	}
	for _, name := range sortedKeys(c.Projects) {
		if state[name] == 0 && walk(name) {
			return cycle
		}
	}
	return nil
}

// environment 按名称取环境配置；未知环境显式报错并列出可选值。
func (c *deliveryConfig) environment(name string) (*environmentConfig, error) {
	env, ok := c.Environments[name]
	if !ok || env == nil {
		return nil, fmt.Errorf("unknown environment %q (known: %s)", name, strings.Join(sortedKeys(c.Environments), ", "))
	}
	return env, nil
}

// resolveSelection 把 --project/--group 解析为本次交付的项目集合：选中项
// 及其全部传递依赖（依赖方的产物必须同批可用），再按 depends_on 拓扑排序。
// 同层按项目名字典序，保证顺序确定。两者都不给即全量交付所有项目
// （`grail ci all` 的缺省语义）。
func (c *deliveryConfig) resolveSelection(project, group string) ([]string, error) {
	if project != "" && group != "" {
		return nil, fmt.Errorf("--project and --group are mutually exclusive")
	}
	var seeds []string
	switch {
	case project != "":
		if c.Projects[project] == nil {
			return nil, fmt.Errorf("unknown project %q (known: %s)", project, strings.Join(sortedKeys(c.Projects), ", "))
		}
		seeds = []string{project}
	case group != "":
		members, ok := c.Groups[group]
		if !ok {
			return nil, fmt.Errorf("unknown group %q (known: %s)", group, strings.Join(sortedKeys(c.Groups), ", "))
		}
		seeds = members
	default:
		seeds = sortedKeys(c.Projects)
	}
	selected := map[string]bool{}
	var include func(name string)
	include = func(name string) {
		if selected[name] {
			return
		}
		selected[name] = true
		project := c.Projects[name]
		if project == nil {
			return
		}
		for _, dep := range project.DependsOn {
			include(dep)
		}
	}
	for _, seed := range seeds {
		include(seed)
	}
	return topoOrder(c.Projects, selected)
}

// topoOrder 对选中项目按 depends_on 拓扑排序（依赖在前）。
func topoOrder(projects map[string]*projectConfig, selected map[string]bool) ([]string, error) {
	remaining := map[string]int{}
	for name := range selected {
		if projects[name] == nil {
			return nil, fmt.Errorf("unknown project %q", name)
		}
		remaining[name] = 0
	}
	for name := range selected {
		for _, dep := range projects[name].DependsOn {
			if selected[dep] {
				remaining[name]++
			}
		}
	}
	names := sortedKeys(selected)
	order := make([]string, 0, len(names))
	placed := map[string]bool{}
	for len(order) < len(names) {
		next := ""
		for _, name := range names {
			if !placed[name] && remaining[name] == 0 {
				next = name
				break
			}
		}
		if next == "" {
			return nil, fmt.Errorf("depends_on forms a cycle among: %s", strings.Join(names, ", "))
		}
		placed[next] = true
		order = append(order, next)
		for name := range remaining {
			if placed[name] {
				continue
			}
			for _, dep := range projects[name].DependsOn {
				if dep == next {
					remaining[name]--
				}
			}
		}
	}
	return order, nil
}

// artifactsFor 返回项目在指定平台上交付的全部产物声明，顺序即交付清单里的
// 引用顺序，首个是可执行产物（binary）。平台为空时要求项目只声明一个产物：
// 多产物项目必须显式声明环境平台，"随便挑一个"不是交付语义。
func (p *projectConfig) artifactsFor(platform string) ([]artifactConfig, error) {
	if p.Build == nil {
		return nil, fmt.Errorf("build is not declared")
	}
	if platform == "" {
		if len(p.Build.Artifacts) != 1 {
			return nil, fmt.Errorf("declares %d artifacts; set environments.<env>.platform to pick the deployable ones",
				len(p.Build.Artifacts))
		}
		return []artifactConfig{p.Build.Artifacts[0]}, nil
	}
	var declared []artifactConfig
	for _, artifact := range p.Build.Artifacts {
		if artifact.Platform != nil && *artifact.Platform == platform {
			declared = append(declared, artifact)
		}
	}
	if len(declared) == 0 {
		return nil, fmt.Errorf("declares no artifact for platform %q", platform)
	}
	return declared, nil
}

// configErrors 汇总配置校验错误，一次性报出全部问题。
type configErrors struct{ messages []string }

func (c *configErrors) add(message string) { c.messages = append(c.messages, message) }

func (c *configErrors) addf(format string, args ...any) {
	c.messages = append(c.messages, fmt.Sprintf(format, args...))
}

func (c *configErrors) err() error {
	if len(c.messages) == 0 {
		return nil
	}
	return fmt.Errorf("invalid delivery config:\n  %s", strings.Join(c.messages, "\n  "))
}

func digestBytes(data []byte) string {
	return fmt.Sprintf("sha256:%x", sha256.Sum256(data))
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// resolveRelative 把配置里声明的路径解析为绝对路径（相对配置文件目录）。
func resolveRelative(baseDir, path string) string {
	if path == "" || filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(baseDir, path)
}
