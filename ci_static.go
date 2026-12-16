package main

import (
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"

	"Grail/internal/model"
)

// producerSiteDecl 是从 producer 的 deploy-manifest facts.static_site 展开的
// 站点声明：producer 服务拥有输出目录，站点本身不构建、不携带产物，内容随
// producer 服务的交付落盘，Cupbearer 只管理面板配置。
type producerSiteDecl struct {
	ServiceID         string
	ProducerServiceID string
	ProducerProject   string // delivery.yaml 里的项目名（报错定位用）
	Desired           model.DeliverySiteDesired
	Binding           model.DeliverySiteBinding // 已解析的环境绑定（install_root 填推导值）
}

// producerSiteFacts 是 deploy-manifest.yaml 的 facts.static_site 块。
type producerSiteFacts struct {
	ServiceID     string `yaml:"service_id"`
	ContentSource string `yaml:"content_source"`
	Routing       string `yaml:"routing"`
	Index         string `yaml:"index"`
	Probes        []struct {
		Path   string `yaml:"path"`
		Status int    `yaml:"status"`
		File   string `yaml:"file"`
	} `yaml:"probes"`
}

// producerManifest 是 producer 仓库 deploy-manifest.yaml 里与本站点交付相关
// 的事实。清单其余字段属于 producer 仓自己的部署语义，此处不解释。
type producerManifest struct {
	Project string `yaml:"project"`
	Facts   struct {
		// StaticAssets 是 producer 输出目录（相对 install_root 的路径字符串）。
		StaticAssets string             `yaml:"static_assets"`
		StaticSite   *producerSiteFacts `yaml:"static_site"`
	} `yaml:"facts"`
}

// readProducerManifest 读取 pinned 检出里的 deploy-manifest.yaml；文件不存在
// 返回 nil（该服务没有声明任何站点事实）。
func readProducerManifest(dir string) (*producerManifest, error) {
	data, err := os.ReadFile(filepath.Join(dir, "deploy-manifest.yaml"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var manifest producerManifest
	if err := yaml.Unmarshal(data, &manifest); err != nil {
		return nil, fmt.Errorf("parse deploy-manifest.yaml: %w", err)
	}
	return &manifest, nil
}

// expandProducerSites 对每个参与交付的服务项目读取其 pinned 检出的
// deploy-manifest.yaml：声明了 facts.static_site 的展开为一个 producer 站点。
// 只有 static_assets 没有 static_site 的服务不产生站点（保持原行为）。
// 环境清单没有对应绑定的站点不参与交付，打印 unmanaged 提示；绑定 install_root
// 与推导值冲突即报错（两个事实源不允许各说各话）。
func expandProducerSites(names []string, projects map[string]*projectConfig, pins map[string]repoPin,
	envSites []model.DeliverySiteBinding, out io.Writer) ([]producerSiteDecl, error) {
	var decls []producerSiteDecl
	seen := map[string]string{}
	for _, name := range names {
		project := projects[name]
		if project.Kind == "static_site" {
			continue // grail 站点在 delivery.yaml 声明，不走 producer 展开
		}
		manifest, err := readProducerManifest(pins[name].Dir)
		if err != nil {
			return nil, fmt.Errorf("project %s: %w", name, err)
		}
		if manifest == nil || manifest.Facts.StaticSite == nil {
			continue
		}
		facts := manifest.Facts.StaticSite
		// 提案 §3：manifest.project 必须匹配交付里的服务 ID（不是 grail_project，
		// 两者可以不同，如 SDKHandler 的 ha-webui-sdkhandler vs sdkhandler）。
		if manifest.Project != *project.ServiceID {
			return nil, fmt.Errorf("project %s: deploy-manifest project %q does not match service_id %q",
				name, manifest.Project, *project.ServiceID)
		}
		if facts.ContentSource != "producer" {
			return nil, fmt.Errorf("project %s: facts.static_site.content_source must be producer", name)
		}
		if strings.TrimSpace(facts.ServiceID) == "" {
			return nil, fmt.Errorf("project %s: facts.static_site.service_id is required", name)
		}
		if other, ok := seen[facts.ServiceID]; ok {
			return nil, fmt.Errorf("site %q is declared by both %s and %s", facts.ServiceID, other, name)
		}
		seen[facts.ServiceID] = name
		desired, err := producerSiteDesired(name, facts)
		if err != nil {
			return nil, err
		}
		if project.Desired == nil || project.Desired.InstallRoot == nil {
			return nil, fmt.Errorf("project %s: a producer site requires the producer's desired.install_root", name)
		}
		root, err := producerSiteRoot(name, *project.Desired.InstallRoot, manifest.Facts.StaticAssets)
		if err != nil {
			return nil, err
		}
		binding, ok := siteBindingFor(envSites, facts.ServiceID)
		if !ok {
			progressf(out, "site %s: unmanaged (no environment binding)\n", facts.ServiceID)
			continue
		}
		if binding.InstallRoot != "" && binding.InstallRoot != root {
			return nil, fmt.Errorf("site %s: env binding install_root %q conflicts with producer output dir %q",
				facts.ServiceID, binding.InstallRoot, root)
		}
		binding.InstallRoot = root
		producerServiceID := *project.ServiceID
		desired.DependsOn = []string{producerServiceID}
		decls = append(decls, producerSiteDecl{
			ServiceID:         facts.ServiceID,
			ProducerServiceID: producerServiceID,
			ProducerProject:   name,
			Desired:           desired,
			Binding:           binding,
		})
	}
	return decls, nil
}

// producerSiteDesired 把 facts.static_site 的服务意图规范化为交付形状。
func producerSiteDesired(name string, facts *producerSiteFacts) (model.DeliverySiteDesired, error) {
	desired := model.DeliverySiteDesired{
		Routing:   facts.Routing,
		Index:     facts.Index,
		Probes:    []model.DeliverySiteProbe{},
		Redirects: []model.DeliverySiteRedirect{},
		DependsOn: []string{},
	}
	if desired.Routing == "" {
		desired.Routing = "static"
	}
	if desired.Routing != "static" && desired.Routing != "spa" {
		return desired, fmt.Errorf("project %s: facts.static_site.routing %q must be static or spa", name, desired.Routing)
	}
	if desired.Index == "" {
		desired.Index = "index.html"
	}
	if len(facts.Probes) == 0 {
		return desired, fmt.Errorf("project %s: facts.static_site.probes must list at least one probe", name)
	}
	for i, probe := range facts.Probes {
		if !strings.HasPrefix(probe.Path, "/") {
			return desired, fmt.Errorf("project %s: facts.static_site.probes[%d].path must start with /", name, i)
		}
		if probe.Status < 100 || probe.Status > 599 {
			return desired, fmt.Errorf("project %s: facts.static_site.probes[%d].status must be within 100..599", name, i)
		}
		desired.Probes = append(desired.Probes, model.DeliverySiteProbe{Path: probe.Path, Status: probe.Status, File: probe.File})
	}
	return desired, nil
}

// producerSiteRoot 推导站点落盘目录：producer 的 install_root 加上 facts 声明
// 的相对输出目录；输出目录必须是相对路径且不得逃出 install_root。
func producerSiteRoot(name, installRoot, assets string) (string, error) {
	assets = strings.TrimSpace(assets)
	if assets == "" {
		return "", fmt.Errorf("project %s: facts.static_assets is required when facts.static_site is declared", name)
	}
	if path.IsAbs(assets) || filepath.IsAbs(assets) {
		return "", fmt.Errorf("project %s: facts.static_assets %q must be relative to the producer install_root", name, assets)
	}
	joined := path.Join(installRoot, filepath.ToSlash(assets))
	if joined != installRoot && !strings.HasPrefix(joined, installRoot+"/") {
		return "", fmt.Errorf("project %s: facts.static_assets %q escapes the producer install_root", name, assets)
	}
	return joined, nil
}
