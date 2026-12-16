package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"Grail/internal/client"
	"Grail/internal/model"
)

// staticSiteYAML 是一份 grail 静态站点项目的最小完整交付配置。
const staticSiteYAML = `
projects:
  portal:
    repo: ../portal
    service_id: portal-site
    grail_project: portal
    channel: release
    kind: static_site
    content_source: grail
    build:
      build: ["npm run build"]
      platforms: [static]
      artifacts:
        - resource: portal
          path: dist/portal.tar.gz
          platform: static
    depends_on: []
    site:
      routing: spa
      index: index.html
      probes: [{path: /, status: 200}]
      redirects: [{from: /old, to: /new, status: 301}]
    constraints:
      change_scope: [static]
      required_capabilities: [site_read]
      approval_required: false
environments:
  production:
    grail_base_url: https://artifacts.example.com
    cupbearer_base_url: https://deploy.example.com
    env_manifest: deploy/production.yaml
`

func TestValidateStaticSiteConfig(t *testing.T) {
	loadConfig(t, staticSiteYAML) // 解析或校验失败即 Fatal
	cases := map[string]struct {
		body string
		want string
	}{
		"unknown kind":         {strings.Replace(staticSiteYAML, "kind: static_site", "kind: website", 1), "must be service or static_site"},
		"producer rejected":    {strings.Replace(staticSiteYAML, "content_source: grail", "content_source: producer", 1), "not in delivery.yaml"},
		"missing source":       {strings.Replace(staticSiteYAML, "    content_source: grail\n", "", 1), "content_source is required"},
		"bad source":           {strings.Replace(staticSiteYAML, "content_source: grail", "content_source: cdn", 1), "must be grail or producer"},
		"desired rejected":     {strings.Replace(staticSiteYAML, "    site:\n", "    desired: {manager: aapanel}\n    site:\n", 1), "desired is not used for static_site"},
		"missing site":         {strings.Replace(staticSiteYAML, "    site:\n      routing: spa\n      index: index.html\n      probes: [{path: /, status: 200}]\n      redirects: [{from: /old, to: /new, status: 301}]\n", "", 1), "site is required"},
		"non-static platform":  {strings.Replace(staticSiteYAML, "platforms: [static]", "platforms: [linux-amd64]", 1), "must be exactly [static]"},
		"non-static artifact":  {strings.Replace(staticSiteYAML, "platform: static", "platform: linux-amd64", 1), "must be static for static_site"},
		"bad routing":          {strings.Replace(staticSiteYAML, "routing: spa", "routing: proxy", 1), "must be static or spa"},
		"no probes":            {strings.Replace(staticSiteYAML, "probes: [{path: /, status: 200}]", "probes: []", 1), "at least one probe"},
		"probe path":           {strings.Replace(staticSiteYAML, "{path: /, status: 200}", "{path: index.html, status: 200}", 1), "must start with /"},
		"probe status":         {strings.Replace(staticSiteYAML, "status: 200}]", "status: 99}]", 1), "within 100..599"},
		"redirect status":      {strings.Replace(staticSiteYAML, "status: 301}]", "status: 303}]", 1), "301, 302, 307 or 308"},
		"unknown site dep":     {strings.Replace(staticSiteYAML, "      redirects: [{from: /old, to: /new, status: 301}]\n", "      redirects: [{from: /old, to: /new, status: 301}]\n      depends_on: [ghost]\n", 1), `references unknown project "ghost"`},
		"service with source":  {strings.Replace(validDeliveryYAML, "    channel: release\n", "    channel: release\n    content_source: grail\n", 1), "only valid for kind static_site"},
		"service with site":    {strings.Replace(validDeliveryYAML, "    channel: release\n", "    channel: release\n    site: {probes: [{path: /, status: 200}]}\n", 1), "site is only valid for kind static_site"},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			err := loadAndValidate(t, test.body, true)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("expected %q, got %v", test.want, err)
			}
		})
	}
}

func TestParseEnvSiteBindingsNormalizes(t *testing.T) {
	// 没有 sites：纯服务交付的环境清单不受影响。
	if sites, err := parseEnvSiteBindings([]byte("services: []\n")); err != nil || sites != nil {
		t.Fatalf("a manifest without sites must yield nil: %v %v", sites, err)
	}
	body := `
sites:
  - service_id: portal-site
    manager: aapanel
    primary_domain: Portal.Example
    aliases: [WWW.Portal.Example, portal.example, www.portal.example, ""]
    install_root: /www/wwwroot/portal
`
	sites, err := parseEnvSiteBindings([]byte(body))
	if err != nil || len(sites) != 1 {
		t.Fatalf("parse bindings: %v %v", sites, err)
	}
	want := model.DeliverySiteBinding{
		ServiceID: "portal-site", Manager: "aapanel", Server: "apache",
		PrimaryDomain: "portal.example", Aliases: []string{"www.portal.example"},
		InstallRoot: "/www/wwwroot/portal",
		TLS:         model.DeliverySiteTLS{Mode: "http"},
		Intent:      "present",
	}
	if !reflect.DeepEqual(sites[0], want) {
		t.Fatalf("unexpected normalized binding:\n got %+v\nwant %+v", sites[0], want)
	}
	if got, ok := siteBindingFor(sites, "portal-site"); !ok || got.PrimaryDomain != "portal.example" {
		t.Fatalf("binding lookup failed: %+v %t", got, ok)
	}
	if _, ok := siteBindingFor(sites, "ghost"); ok {
		t.Fatal("an unknown service must not resolve a binding")
	}
}

func TestParseEnvSiteBindingsTLSRules(t *testing.T) {
	base := "sites:\n  - service_id: portal-site\n    manager: bt\n    primary_domain: portal.example\n"
	// uploaded：redirect_https 缺省为 true。
	sites, err := parseEnvSiteBindings([]byte(base + "    tls: {mode: uploaded}\n"))
	if err != nil || !sites[0].TLS.RedirectHTTPS || sites[0].TLS.CertRef != "" {
		t.Fatalf("uploaded must default redirect_https to true: %v %+v", err, sites)
	}
	// existing：cert_ref 必填，显式 redirect_https: false 被尊重。
	sites, err = parseEnvSiteBindings([]byte(base + "    tls: {mode: existing, cert_ref: panel-cert-1, redirect_https: false}\n"))
	if err != nil || sites[0].TLS.CertRef != "panel-cert-1" || sites[0].TLS.RedirectHTTPS {
		t.Fatalf("existing binding must honour cert_ref and explicit redirect: %v %+v", err, sites)
	}
	// retire 意图原样保留。
	sites, err = parseEnvSiteBindings([]byte(base + "    intent: retire\n"))
	if err != nil || sites[0].Intent != "retire" {
		t.Fatalf("retire intent must survive: %v %+v", err, sites)
	}
}

func TestParseEnvSiteBindingsRejectsBadInput(t *testing.T) {
	base := "sites:\n  - service_id: portal-site\n    manager: aapanel\n    primary_domain: portal.example\n"
	cases := map[string]struct {
		body string
		want string
	}{
		"unknown field":     {base + "    routing: spa\n", "routing"},
		"missing manager":   {"sites:\n  - service_id: portal-site\n    primary_domain: portal.example\n", "manager is required"},
		"bad manager":       {strings.Replace(base, "manager: aapanel", "manager: nginx", 1), "must be aapanel or bt"},
		"bad server":        {base + "    server: nginx\n", "only apache"},
		"missing domain":    {"sites:\n  - service_id: portal-site\n    manager: aapanel\n", "primary_domain is required"},
		"missing id":        {"sites:\n  - manager: aapanel\n    primary_domain: portal.example\n", "service_id is required"},
		"bad intent":        {base + "    intent: absent\n", "present or retire"},
		"bad tls mode":      {base + "    tls: {mode: self_signed}\n", "http, existing or uploaded"},
		"existing no cert":  {base + "    tls: {mode: existing}\n", "cert_ref is required"},
		"http redirect":     {base + "    tls: {mode: http, redirect_https: true}\n", "must be false"},
		"duplicate id":      {base + "  - service_id: portal-site\n    manager: bt\n    primary_domain: two.example\n", "duplicate service_id"},
		"malformed yaml":    {"sites: [unclosed\n", "parse sites"},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := parseEnvSiteBindings([]byte(test.body))
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("expected %q, got %v", test.want, err)
			}
		})
	}
}

// producerFactsYAML 是 producer 仓 deploy-manifest.yaml 的站点事实样例。
const producerFactsYAML = `
project: hrpauth-core
facts:
  static_assets: web/dist
  static_site:
    service_id: portal-site
    content_source: producer
    probes: [{path: /, status: 200}]
`

func writeProducerManifest(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "deploy-manifest.yaml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func producerFixture(t *testing.T, body string) ([]string, map[string]*projectConfig, map[string]repoPin) {
	t.Helper()
	cfg, _ := loadConfig(t, validDeliveryYAML)
	return []string{"hrpauth"}, cfg.Projects, map[string]repoPin{"hrpauth": {Dir: writeProducerManifest(t, body)}}
}

func TestExpandProducerSitesDerivesBinding(t *testing.T) {
	names, projects, pins := producerFixture(t, producerFactsYAML)
	binding := portalBinding()
	binding.InstallRoot = "" // 由 producer 输出目录推导
	var out bytes.Buffer
	decls, err := expandProducerSites(names, projects, pins, []model.DeliverySiteBinding{binding}, &out)
	if err != nil || len(decls) != 1 {
		t.Fatalf("expand: %v %v", decls, err)
	}
	decl := decls[0]
	if decl.ServiceID != "portal-site" || decl.ProducerServiceID != "hrpauth-core" || decl.ProducerProject != "hrpauth" {
		t.Fatalf("unexpected declaration: %+v", decl)
	}
	if decl.Binding.InstallRoot != "/www/wwwroot/armorial/hrpauth/web/dist" {
		t.Fatalf("install_root must be derived from the producer output dir, got %q", decl.Binding.InstallRoot)
	}
	if decl.Desired.Routing != "static" || decl.Desired.Index != "index.html" {
		t.Fatalf("routing/index must default: %+v", decl.Desired)
	}
	if !reflect.DeepEqual(decl.Desired.DependsOn, []string{"hrpauth-core"}) {
		t.Fatalf("the site must depend on its producer service: %+v", decl.Desired.DependsOn)
	}
	if decl.Desired.Redirects == nil || len(decl.Desired.Probes) != 1 {
		t.Fatalf("desired must be normalized: %+v", decl.Desired)
	}
}

func TestExpandProducerSitesSkipsUnmanagedAndPlainServices(t *testing.T) {
	// 没有 deploy-manifest：不产生站点。
	names, projects, pins := producerFixture(t, producerFactsYAML)
	pins["hrpauth"] = repoPin{Dir: t.TempDir()}
	if decls, err := expandProducerSites(names, projects, pins, nil, nil); err != nil || decls != nil {
		t.Fatalf("a service without a manifest must not expand: %v %v", decls, err)
	}
	// 只有 static_assets 没有 static_site：保持原行为，不产生站点。
	names, projects, pins = producerFixture(t, "project: hrpauth\nfacts:\n  static_assets: web/dist\n")
	if decls, err := expandProducerSites(names, projects, pins, nil, nil); err != nil || decls != nil {
		t.Fatalf("bare static_assets must not expand: %v %v", decls, err)
	}
	// 有事实但没有环境绑定：unmanaged，提示后跳过。
	names, projects, pins = producerFixture(t, producerFactsYAML)
	var out bytes.Buffer
	decls, err := expandProducerSites(names, projects, pins, nil, &out)
	if err != nil || decls != nil {
		t.Fatalf("an unmanaged site must be skipped: %v %v", decls, err)
	}
	if !strings.Contains(out.String(), "site portal-site: unmanaged") {
		t.Fatalf("the unmanaged skip must be visible:\n%s", out.String())
	}
	// kind static_site 的项目不走 producer 展开。
	names, projects, pins = producerFixture(t, producerFactsYAML)
	projects["hrpauth"].Kind = "static_site"
	pins["hrpauth"] = repoPin{Dir: "/nonexistent"}
	if decls, err := expandProducerSites(names, projects, pins, nil, nil); err != nil || decls != nil {
		t.Fatalf("grail sites must not be expanded from producers: %v %v", decls, err)
	}
}

func TestExpandProducerSitesRejectsConflicts(t *testing.T) {
	cases := map[string]struct {
		body    string
		binding func(*model.DeliverySiteBinding)
		want    string
	}{
		"project mismatch":  {strings.Replace(producerFactsYAML, "project: hrpauth-core", "project: hrpauth", 1), nil, "does not match service_id"},
		"grail source":      {strings.Replace(producerFactsYAML, "content_source: producer", "content_source: grail", 1), nil, "must be producer"},
		"missing id":        {strings.Replace(producerFactsYAML, "    service_id: portal-site\n", "", 1), nil, "service_id is required"},
		"missing assets":    {strings.Replace(producerFactsYAML, "  static_assets: web/dist\n", "", 1), nil, "static_assets is required"},
		"absolute assets":   {strings.Replace(producerFactsYAML, "static_assets: web/dist", "static_assets: /var/www", 1), nil, "must be relative"},
		"escaping assets":   {strings.Replace(producerFactsYAML, "static_assets: web/dist", "static_assets: ../evil", 1), nil, "escapes"},
		"no probes":         {strings.Replace(producerFactsYAML, "    probes: [{path: /, status: 200}]\n", "", 1), nil, "at least one probe"},
		"bad routing":       {strings.Replace(producerFactsYAML, "    content_source: producer\n", "    content_source: producer\n    routing: proxy\n", 1), nil, "must be static or spa"},
		"bad probe path":    {strings.Replace(producerFactsYAML, "{path: /, status: 200}", "{path: index.html, status: 200}", 1), nil, "must start with /"},
		"bad probe status":  {strings.Replace(producerFactsYAML, "status: 200", "status: 700", 1), nil, "within 100..599"},
		"root conflict":     {producerFactsYAML, func(b *model.DeliverySiteBinding) { b.InstallRoot = "/elsewhere" }, "conflicts"},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			names, projects, pins := producerFixture(t, test.body)
			binding := portalBinding()
			binding.InstallRoot = ""
			if test.binding != nil {
				test.binding(&binding)
			}
			_, err := expandProducerSites(names, projects, pins, []model.DeliverySiteBinding{binding}, nil)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("expected %q, got %v", test.want, err)
			}
		})
	}
	// producer 没有 desired.install_root：无法推导站点目录。
	names, projects, pins := producerFixture(t, producerFactsYAML)
	projects["hrpauth"].Desired = nil
	if _, err := expandProducerSites(names, projects, pins, []model.DeliverySiteBinding{portalBinding()}, nil); err == nil ||
		!strings.Contains(err.Error(), "requires the producer's desired.install_root") {
		t.Fatalf("a producer without install_root must fail, got %v", err)
	}
	// 两个 producer 声明同一个站点 ID：拒绝。
	cfg, _ := loadConfig(t, validDeliveryYAML)
	pins = map[string]repoPin{
		"hrpauth": {Dir: writeProducerManifest(t, producerFactsYAML)},
		"haygg":   {Dir: writeProducerManifest(t, strings.Replace(producerFactsYAML, "project: hrpauth-core", "project: hrpauth-yggdrasil", 1))},
	}
	unbound := portalBinding()
	unbound.InstallRoot = ""
	_, err := expandProducerSites([]string{"hrpauth", "haygg"}, cfg.Projects, pins, []model.DeliverySiteBinding{unbound}, nil)
	if err == nil || !strings.Contains(err.Error(), "declared by both") {
		t.Fatalf("duplicate producer site ids must fail, got %v", err)
	}
}

func portalBinding() model.DeliverySiteBinding {
	return model.DeliverySiteBinding{
		ServiceID: "portal-site", Manager: "aapanel", Server: "apache",
		PrimaryDomain: "portal.example", Aliases: []string{},
		InstallRoot: "/www/wwwroot/portal",
		TLS:         model.DeliverySiteTLS{Mode: "http"},
		Intent:      "present",
	}
}

// siteFixture 在服务项目交付之上加一个 grail 静态站点。
func siteFixture(t *testing.T) deliveryInput {
	t.Helper()
	in := deliveryFixture(t)
	portalCfg, _ := loadConfig(t, staticSiteYAML)
	in.Projects["portal"] = portalCfg.Projects["portal"]
	in.Names = append(in.Names, "portal")
	in.Pins["portal"] = repoPin{Commit: strings.Repeat("4", 40), GitRepo: "CoreMatch/Portal"}
	in.Artifacts["portal"] = []artifactRef{{
		Project: "portal", Channel: "release", Version: "ci-444444444444-dddddddddddd",
		Platform: "static", Resource: "portal", Digest: "sha256:" + strings.Repeat("d", 64), Size: 4096,
	}}
	in.EnvManifest.Sites = []model.DeliverySiteBinding{portalBinding()}
	return in
}

func hasCapability(capabilities []string, want string) bool {
	for _, c := range capabilities {
		if c == want {
			return true
		}
	}
	return false
}

func TestAssembleDeliveryWithGrailSite(t *testing.T) {
	manifest, err := assembleDelivery(siteFixture(t))
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	if manifest.SchemaVersion != 2 || len(manifest.Sites) != 1 {
		t.Fatalf("sites must bump the schema to 2: %+v", manifest)
	}
	site := manifest.Sites[0]
	if site.ServiceID != "portal-site" || site.ContentSource != "grail" ||
		site.GitRepo != "CoreMatch/Portal" || site.Commit != strings.Repeat("4", 40) {
		t.Fatalf("grail site must carry source coordinates: %+v", site)
	}
	if site.Artifact == nil || site.Artifact.Platform != "static" {
		t.Fatalf("grail site must reference the static artifact: %+v", site.Artifact)
	}
	if site.Desired.Routing != "spa" || len(site.Desired.Probes) != 1 || len(site.Desired.Redirects) != 1 {
		t.Fatalf("serving intent must survive assembly: %+v", site.Desired)
	}
	if !reflect.DeepEqual(site.Binding, portalBinding()) {
		t.Fatalf("the env binding must be embedded: %+v", site.Binding)
	}
	if !reflect.DeepEqual(manifest.EnvManifest.Sites, []model.DeliverySiteBinding{portalBinding()}) {
		t.Fatalf("env_manifest.sites must be signed along: %+v", manifest.EnvManifest.Sites)
	}
	for _, want := range []string{"site_read", "site_verify", "site_create", "site_bind", "site_configure"} {
		if !hasCapability(manifest.Constraints.RequiredCapabilities, want) {
			t.Fatalf("missing capability %q: %v", want, manifest.Constraints.RequiredCapabilities)
		}
	}
	if hasCapability(manifest.Constraints.RequiredCapabilities, "site_certificate") {
		t.Fatal("an http site must not require certificate capability")
	}
	// routing/index 缺省规范化。
	in := siteFixture(t)
	in.Projects["portal"].Site.Routing = ""
	in.Projects["portal"].Site.Index = ""
	normalized, err := assembleDelivery(in)
	if err != nil || normalized.Sites[0].Desired.Routing != "static" || normalized.Sites[0].Desired.Index != "index.html" {
		t.Fatalf("routing/index must default: %v %+v", err, normalized.Sites)
	}
}

func TestAssembleDeliverySiteCapabilitiesAndGraph(t *testing.T) {
	// TLS 非 http：需要证书能力。
	in := siteFixture(t)
	in.EnvManifest.Sites[0].TLS = model.DeliverySiteTLS{Mode: "uploaded", RedirectHTTPS: true}
	manifest, err := assembleDelivery(in)
	if err != nil || !hasCapability(manifest.Constraints.RequiredCapabilities, "site_certificate") {
		t.Fatalf("uploaded TLS must require site_certificate: %v %v", err, manifest.Constraints.RequiredCapabilities)
	}
	// 站点依赖服务：共享命名空间解析成 service_id。
	in = siteFixture(t)
	in.Projects["portal"].DependsOn = []string{"hrpauth"}
	manifest, err = assembleDelivery(in)
	if err != nil || !reflect.DeepEqual(manifest.Sites[0].Desired.DependsOn, []string{"hrpauth-core"}) {
		t.Fatalf("site deps must resolve to service ids: %v %+v", err, manifest.Sites[0].Desired.DependsOn)
	}
	// site.depends_on 显式声明时覆盖项目级依赖。
	in.Projects["portal"].Site.DependsOn = []string{"haygg"}
	manifest, err = assembleDelivery(in)
	if err != nil || !reflect.DeepEqual(manifest.Sites[0].Desired.DependsOn, []string{"hrpauth-yggdrasil"}) {
		t.Fatalf("explicit site deps must win: %v %+v", err, manifest.Sites[0].Desired.DependsOn)
	}
	// static_site 项目的迁移仍然进清单。
	in = siteFixture(t)
	in.Projects["portal"].Migrations = in.Projects["haygg"].Migrations
	manifest, err = assembleDelivery(in)
	if err != nil || len(manifest.Migrations) != 2 {
		t.Fatalf("static_site migrations must be collected: %v %d", err, len(manifest.Migrations))
	}
}

func TestAssembleDeliveryRetireSiteRequiresManualApproval(t *testing.T) {
	in := siteFixture(t)
	in.EnvManifest.Sites[0].Intent = "retire"
	in.EnvManifest.Sites[0].InstallRoot = "/www/wwwroot/portal"
	no := false
	for _, name := range in.Names {
		in.Projects[name].Constraints.ApprovalRequired = &no
	}
	prior := model.DeliveryArtifact{
		Project: "portal", Channel: "release", Version: "ci-000000000000-eeeeeeeeeeee",
		Platform: "static", Resource: "portal", Digest: "sha256:" + strings.Repeat("e", 64), Size: 512,
	}
	in.PriorSiteArtifacts = map[string]model.DeliveryArtifact{"portal-site": prior}
	delete(in.Artifacts, "portal") // 退役不需要新构建
	manifest, err := assembleDelivery(in)
	if err != nil {
		t.Fatalf("assemble retire: %v", err)
	}
	if !manifest.Constraints.ApprovalRequired {
		t.Fatal("a retire site must force approval even when every project opts out")
	}
	if !hasCapability(manifest.Constraints.RequiredCapabilities, "site_retire") {
		t.Fatalf("retire capability missing: %v", manifest.Constraints.RequiredCapabilities)
	}
	if manifest.Sites[0].Artifact == nil || *manifest.Sites[0].Artifact != prior {
		t.Fatalf("retire must reuse the prior artifact: %+v", manifest.Sites[0].Artifact)
	}
	if !hasRetireSite(manifest.Sites) || hasRetireSite(nil) {
		t.Fatal("hasRetireSite must detect the retire intent")
	}
	// 没有历史产物也没有新产物：退役站点不带产物，照样可组装。
	in.PriorSiteArtifacts = nil
	manifest, err = assembleDelivery(in)
	if err != nil || manifest.Sites[0].Artifact != nil {
		t.Fatalf("retire without any artifact must assemble: %v %+v", err, manifest.Sites[0].Artifact)
	}
}

func TestAssembleDeliverySiteFailures(t *testing.T) {
	cases := map[string]struct {
		mutate func(*deliveryInput)
		want   string
	}{
		"no binding":       {func(in *deliveryInput) { in.EnvManifest.Sites = nil }, "dist_delivery_sites_invalid"},
		"no install root":  {func(in *deliveryInput) { in.EnvManifest.Sites[0].InstallRoot = "" }, "install_root is required"},
		"no artifact":      {func(in *deliveryInput) { delete(in.Artifacts, "portal") }, "has no published artifact"},
		"wrong platform":   {func(in *deliveryInput) { in.Artifacts["portal"][0].Platform = "linux-amd64" }, "platform must be static"},
		"duplicate id":     {func(in *deliveryInput) { *in.Projects["portal"].ServiceID = "hrpauth-core"; in.EnvManifest.Sites[0].ServiceID = "hrpauth-core" }, "duplicate service_id"},
		"dangling site dep": {func(in *deliveryInput) { in.Projects["portal"].Site.DependsOn = []string{"haygg"}; in.Names = []string{"hrpauth", "portal"} }, "not part of this delivery"},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			in := siteFixture(t)
			test.mutate(&in)
			_, err := assembleDelivery(in)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("expected %q, got %v", test.want, err)
			}
		})
	}
}

func TestAssembleDeliveryWithProducerSite(t *testing.T) {
	in := deliveryFixture(t)
	in.ProducerSites = []producerSiteDecl{{
		ServiceID: "portal-site", ProducerServiceID: "hrpauth-core", ProducerProject: "hrpauth",
		Desired: model.DeliverySiteDesired{
			Routing: "static", Index: "index.html",
			Probes: []model.DeliverySiteProbe{{Path: "/", Status: 200}}, Redirects: []model.DeliverySiteRedirect{},
			DependsOn: []string{"hrpauth-core"},
		},
		Binding: portalBinding(),
	}}
	manifest, err := assembleDelivery(in)
	if err != nil || len(manifest.Sites) != 1 {
		t.Fatalf("assemble producer site: %v %v", err, manifest.Sites)
	}
	site := manifest.Sites[0]
	if site.ContentSource != "producer" || site.ProducerServiceID != "hrpauth-core" ||
		site.Artifact != nil || site.GitRepo != "" || site.Commit != "" {
		t.Fatalf("producer sites carry no artifact or source coordinates: %+v", site)
	}
	caps := manifest.Constraints.RequiredCapabilities
	if !hasCapability(caps, "site_configure") || hasCapability(caps, "site_create") || hasCapability(caps, "site_bind") {
		t.Fatalf("producer sites only configure an existing panel site: %v", caps)
	}
	// producer_service_id 必须是本次交付 services[] 的成员。
	in.ProducerSites[0].ProducerServiceID = "ghost"
	if _, err := assembleDelivery(in); err == nil || !strings.Contains(err.Error(), "not a service in this delivery") {
		t.Fatalf("a dangling producer reference must fail, got %v", err)
	}
}

// legacySubmitBytes 是静态站点支持加入之前捕获的提交请求字节（同一 fixture）：
// 纯服务交付的请求体必须逐字节不变，旧原站的内容寻址交付 ID 才不会漂移。
const legacySubmitBytes = `{"delivery_id":"ci-133415b29cb43c6a9abf57f1441bd2b8c74b1f48","issued_at":"2026-12-14T01:02:03Z","environment":"production","env_manifest":{"path":"deploy/production.yaml","revision":"3333333333333333333333333333333333333333","digest":"sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"},"services":[{"service_id":"hrpauth-core","git_repo":"CoreMatch/Armorial-Core","panel_name":"hrpauth","commit":"1111111111111111111111111111111111111111","artifact":{"project":"hrpauth","channel":"release","version":"ci-111111111111-aaaaaaaaaaaa","platform":"linux-amd64","resource":"hrpauth","digest":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","size":1024},"desired":{"manager":"aapanel","install_root":"/www/wwwroot/armorial/hrpauth","work_dir":"","binary_name":"hrpauth","ports":[{"name":"http","port":2778}],"domains":["auth.example"],"depends_on":[],"health":{"kind":"http","target":"/healthz","expect_status":200},"config_refs":[]}},{"service_id":"hrpauth-yggdrasil","git_repo":"CoreMatch/HRPAuth-Yggdrasil-API","panel_name":"haygg","commit":"2222222222222222222222222222222222222222","artifact":{"project":"haygg","channel":"release","version":"ci-222222222222-bbbbbbbbbbbb","platform":"linux-amd64","resource":"haygg","digest":"sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","size":2048},"desired":{"manager":"aapanel","install_root":"/www/wwwroot/armorial/haygg","work_dir":"","binary_name":"haygg","ports":[{"name":"http","port":2779}],"domains":[],"depends_on":["hrpauth-core"],"health":{"kind":"http","target":"/healthz","expect_status":200},"config_refs":[]}}],"migrations":[{"kind":"rename","from":["old-haygg"],"to":["new-haygg"],"preconditions":["new-haygg healthy"],"cutover":["switch consumers"],"retire_when":"no consumer references old-haygg","data_handling":"keep the data directory","recovery":"point consumers back at old-haygg"}],"constraints":{"baseline":"","change_scope":["binary"],"required_capabilities":["read","stop","start"],"verification":[],"approval_required":true}}`

func TestLegacySubmitBytesUnchanged(t *testing.T) {
	manifest, err := assembleDelivery(deliveryFixture(t))
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	if manifest.SchemaVersion != 0 || manifest.Sites != nil || manifest.EnvManifest.Sites != nil {
		t.Fatalf("a service-only delivery must not carry site fields: %+v", manifest)
	}
	raw, err := json.Marshal(submitRequest(manifest))
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != legacySubmitBytes {
		t.Fatalf("legacy submit bytes drifted:\n got %s\nwant %s", raw, legacySubmitBytes)
	}
}

func TestVerifyDeliveryIntentRejectsDowngrade(t *testing.T) {
	local, err := assembleDelivery(siteFixture(t))
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	if err := verifyDeliveryIntent(local, local); err != nil {
		t.Fatalf("identical intent must verify: %v", err)
	}
	// 旧原站剥掉未知字段：schema_version 降级、sites 消失。
	stripped := local
	stripped.SchemaVersion = 0
	stripped.Sites = nil
	err = verifyDeliveryIntent(local, stripped)
	if err == nil || !strings.Contains(err.Error(), "dist_delivery_intent_mismatch") ||
		!strings.Contains(err.Error(), "schema_version 2 -> 0") || !strings.Contains(err.Error(), "sites 1 -> 0") {
		t.Fatalf("a stripped payload must be reported as intent mismatch, got %v", err)
	}
	// 服务被改动同样拒绝。
	tampered := local
	tampered.Services = append([]model.DeliveryService{}, local.Services...)
	tampered.Services[0].Commit = strings.Repeat("f", 40)
	if err := verifyDeliveryIntent(local, tampered); err == nil || !strings.Contains(err.Error(), "services differ") {
		t.Fatalf("tampered services must be reported, got %v", err)
	}
}

func TestSubmitDeliveryVerifiesSignedIntent(t *testing.T) {
	manifest, err := assembleDelivery(siteFixture(t))
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	// 正常原站：sites 与 env_manifest.sites 随信封签回，意图一致。
	f := newFakeOrigin(t)
	cl := client.New("https://origin.test").WithBearer("publish-token")
	cl.HTTP.Transport = f
	status, signed, err := submitDelivery(t.Context(), cl, manifest, f.rootPub)
	if err != nil || status != http.StatusCreated {
		t.Fatalf("submit: %v (http %d)", err, status)
	}
	if signed.SchemaVersion != 2 || !reflect.DeepEqual(signed.Sites, manifest.Sites) ||
		!reflect.DeepEqual(signed.EnvManifest.Sites, manifest.EnvManifest.Sites) {
		t.Fatalf("the signed payload must keep the site intent: %+v", signed)
	}
	// 旧原站丢弃未知字段：签名有效但意图已被降级，必须拒绝且不进入审批。
	legacy := newFakeOrigin(t)
	legacy.legacyStripping = true
	cl = client.New("https://origin.test").WithBearer("publish-token")
	cl.HTTP.Transport = legacy
	_, _, err = submitDelivery(t.Context(), cl, manifest, legacy.rootPub)
	if err == nil || !strings.Contains(err.Error(), "dist_delivery_intent_mismatch") {
		t.Fatalf("a legacy origin that strips sites must be rejected, got %v", err)
	}
	if len(legacy.submits) != 1 || legacy.submits[0].SchemaVersion != 2 || len(legacy.submits[0].Sites) != 1 {
		t.Fatalf("the submitted intent itself must carry sites: %+v", legacy.submits)
	}
}

func TestDriveDeployManualOnlyNeverApproves(t *testing.T) {
	pending := `{"success":true,"message":"ok","data":{"delivery_id":"ci-retire",` +
		`"state":"pending-approval","plan":{"plan_digest":"sha256:ab","steps":[{"name":"retire","action":"retire","target":"portal-site"}]}}}`
	posts := 0
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPost {
			posts++
			return respond(req, http.StatusOK, `{"success":true,"message":"ok"}`), nil
		}
		return respond(req, http.StatusOK, pending), nil
	})
	d := newDeployClient("https://deploy.example.com", "deploy-token", transport)
	var out bytes.Buffer
	detail, err := driveDeploy(t.Context(), d, "ci-retire", time.Millisecond, 5*time.Second, &out,
		func(st *applyDrive) { st.manualOnly = true })
	if err != nil {
		t.Fatalf("a manual-only delivery must settle on pending-approval, got %v", err)
	}
	if detail.DeployState() != model.DeployStatePendingApproval || !model.DeployNeedsOperator(detail.DeployState()) {
		t.Fatalf("the delivery must be left for an operator: %+v", detail)
	}
	if posts != 0 {
		t.Fatalf("no approve/apply may be issued for a retire delivery, got %d posts", posts)
	}
	// autoApproveAndApply 自身也必须对 manualOnly 免疫（防御第二道闸）。
	st := &applyDrive{manualOnly: true, backoff: time.Millisecond}
	if err := d.autoApproveAndApply(t.Context(), "ci-retire", time.Millisecond, time.Now().Add(5*time.Second), &out, st); err != nil || posts != 0 {
		t.Fatalf("manualOnly must skip the approval round entirely: %v posts=%d", err, posts)
	}
}
