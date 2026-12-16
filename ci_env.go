package main

import (
	"bytes"
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"

	"Grail/internal/model"
)

// envSiteBinding 是环境清单 sites 条目的 YAML 形状。逐条严格解析：未知字段
// （routing/index 等服务意图）是竞争事实源，一律拒绝——服务意图在项目的 site
// 块或 producer 的 facts.static_site，环境清单只声明部署绑定。
type envSiteBinding struct {
	ServiceID     string   `yaml:"service_id"`
	Manager       string   `yaml:"manager"`
	Server        string   `yaml:"server"`
	PrimaryDomain string   `yaml:"primary_domain"`
	Aliases       []string `yaml:"aliases"`
	InstallRoot   string   `yaml:"install_root"`
	TLS           struct {
		Mode          string `yaml:"mode"`
		CertRef       string `yaml:"cert_ref"`
		RedirectHTTPS *bool  `yaml:"redirect_https"`
	} `yaml:"tls"`
	Intent string `yaml:"intent"`
}

// parseEnvSiteBindings 解析环境清单顶层 sites 列表并规范化为交付绑定。
// 文档其余内容不在此解释（环境清单还有别的环境内容）；没有 sites 时返回 nil，
// 纯服务交付的环境清单字节与行为不变。
func parseEnvSiteBindings(data []byte) ([]model.DeliverySiteBinding, error) {
	var doc struct {
		Sites []yaml.Node `yaml:"sites"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parse sites: %w", err)
	}
	if len(doc.Sites) == 0 {
		return nil, nil
	}
	bindings := make([]model.DeliverySiteBinding, 0, len(doc.Sites))
	seen := map[string]bool{}
	for i := range doc.Sites {
		raw, err := decodeEnvSiteBinding(&doc.Sites[i])
		if err != nil {
			return nil, fmt.Errorf("sites[%d]: %w", i, err)
		}
		binding, err := normalizeEnvSiteBinding(raw)
		if err != nil {
			return nil, fmt.Errorf("sites[%d]: %w", i, err)
		}
		if seen[binding.ServiceID] {
			return nil, fmt.Errorf("sites[%d]: duplicate service_id %q", i, binding.ServiceID)
		}
		seen[binding.ServiceID] = true
		bindings = append(bindings, binding)
	}
	return bindings, nil
}

// decodeEnvSiteBinding 把单个 sites 节点重新序列化后严格解码（KnownFields）。
func decodeEnvSiteBinding(node *yaml.Node) (envSiteBinding, error) {
	var raw envSiteBinding
	data, err := yaml.Marshal(node)
	if err != nil {
		return raw, err
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&raw); err != nil {
		return raw, fmt.Errorf("parse binding: %w", err)
	}
	return raw, nil
}

// normalizeEnvSiteBinding 校验并规范化一条绑定：manager 必填（aapanel|bt），
// server 缺省 apache（唯一取值），intent 缺省 present，tls 缺省 http；
// redirect_https 缺省在非 http 模式下为 true，http 模式下显式 true 拒绝；
// existing 模式必须给出 cert_ref。域名小写去空白，aliases 去重并剔除与主域同名。
func normalizeEnvSiteBinding(raw envSiteBinding) (model.DeliverySiteBinding, error) {
	binding := model.DeliverySiteBinding{
		ServiceID:     strings.TrimSpace(raw.ServiceID),
		Manager:       strings.TrimSpace(raw.Manager),
		Server:        strings.TrimSpace(raw.Server),
		PrimaryDomain: strings.ToLower(strings.TrimSpace(raw.PrimaryDomain)),
		InstallRoot:   strings.TrimSpace(raw.InstallRoot),
		Intent:        strings.TrimSpace(raw.Intent),
	}
	if binding.ServiceID == "" {
		return binding, fmt.Errorf("service_id is required")
	}
	switch binding.Manager {
	case "aapanel", "bt":
	case "":
		return binding, fmt.Errorf("manager is required (aapanel or bt)")
	default:
		return binding, fmt.Errorf("manager %q must be aapanel or bt", binding.Manager)
	}
	if binding.Server == "" {
		binding.Server = "apache"
	} else if binding.Server != "apache" {
		return binding, fmt.Errorf("server %q is not supported (only apache)", binding.Server)
	}
	if binding.PrimaryDomain == "" {
		return binding, fmt.Errorf("primary_domain is required")
	}
	if binding.Intent == "" {
		binding.Intent = "present"
	} else if binding.Intent != "present" && binding.Intent != "retire" {
		return binding, fmt.Errorf("intent %q must be present or retire", binding.Intent)
	}
	binding.Aliases = []string{}
	seen := map[string]bool{binding.PrimaryDomain: true}
	for _, alias := range raw.Aliases {
		alias = strings.ToLower(strings.TrimSpace(alias))
		if alias == "" || seen[alias] {
			continue
		}
		seen[alias] = true
		binding.Aliases = append(binding.Aliases, alias)
	}
	tls := model.DeliverySiteTLS{
		Mode:    strings.TrimSpace(raw.TLS.Mode),
		CertRef: strings.TrimSpace(raw.TLS.CertRef),
	}
	if tls.Mode == "" {
		tls.Mode = "http"
	}
	switch tls.Mode {
	case "http":
		if raw.TLS.RedirectHTTPS != nil && *raw.TLS.RedirectHTTPS {
			return binding, fmt.Errorf("tls.redirect_https must be false when tls.mode is http")
		}
	case "existing", "uploaded":
		if tls.Mode == "existing" && tls.CertRef == "" {
			return binding, fmt.Errorf("tls.cert_ref is required when tls.mode is existing")
		}
		tls.RedirectHTTPS = true
		if raw.TLS.RedirectHTTPS != nil {
			tls.RedirectHTTPS = *raw.TLS.RedirectHTTPS
		}
	default:
		return binding, fmt.Errorf("tls.mode %q must be http, existing or uploaded", tls.Mode)
	}
	binding.TLS = tls
	return binding, nil
}

// siteBindingFor 按 service_id 取环境清单解析出的站点绑定。
func siteBindingFor(sites []model.DeliverySiteBinding, serviceID string) (model.DeliverySiteBinding, bool) {
	for _, binding := range sites {
		if binding.ServiceID == serviceID {
			return binding, true
		}
	}
	return model.DeliverySiteBinding{}, false
}
