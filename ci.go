package main

import (
	"context"
	"crypto/ed25519"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"Grail/internal/client"
	"Grail/internal/model"
)

// grail ci 的三种执行方式：只验证、只构建、发布（默认）。
const (
	modeValidate = "validate"
	modeBuild    = "build"
	modePublish  = "publish"
)

// --wait 的轮询节奏与上限。
const (
	ciPollInterval = 5 * time.Second
	ciWaitTimeout  = 30 * time.Minute
)

// 汇总表里的项目状态。
const (
	statusValidated   = "validated"
	statusSkipped     = "skipped"
	statusCheckFailed = "check-failed"
	statusBuildFailed = "build-failed"
	statusBuilt       = "built"
	statusPublished   = "published"
	statusError       = "error"
)

type ciOptions struct {
	Config       string
	Environment  string
	Project      string
	Group        string
	Mode         string
	Wait         bool
	Approve      bool
	All          bool
	DeliveryID   string
	Force        bool
	NoSubmit     bool
	Jobs         int
	PollInterval time.Duration
	WaitTimeout  time.Duration
}

type projectStatus struct {
	Project string
	Status  string
	Detail  string
}

// parseCIOptions 解析 grail ci 的参数；--help 返回 nil, nil。
func parseCIOptions(args []string) (*ciOptions, error) {
	// `grail ci all`：全量模式，自动发现各级子目录的 delivery.yaml（该位置参数须在最前）。
	all := false
	if len(args) > 0 && args[0] == "all" {
		all = true
		args = args[1:]
	}
	flags := flag.NewFlagSet("grail ci", flag.ContinueOnError)
	config := flags.String("config", "", "path to delivery.yaml")
	environment := flags.String("environment", "", "target environment declared in the config")
	project := flags.String("project", "", "deliver a single project (with its dependencies)")
	group := flags.String("group", "", "deliver a project group")
	validateOnly := flags.Bool("validate-only", false, "parse and validate the config and git inputs only")
	buildOnly := flags.Bool("build-only", false, "run checks and build, keep local artifacts, no upload")
	publish := flags.Bool("publish", false, "checks, build, publish and submit a delivery (default)")
	wait := flags.Bool("wait", false, "poll the deploy status after submitting")
	approve := flags.Bool("approve", false, "auto approve/apply pending deliveries while waiting (implies --wait)")
	deliveryID := flags.String("delivery-id", "", "resume or query an existing delivery instead of submitting")
	force := flags.Bool("force", false, "re-run even if the build identity is already published; publish from a dirty worktree")
	noSubmit := flags.Bool("no-submit-delivery", false, "publish only, without submitting a delivery")
	jobs := flags.Int("jobs", 0, "concurrent repositories for ci all (0 = CPU count, negative = unlimited)")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil, nil
		}
		return nil, err
	}
	if flags.NArg() != 0 {
		return nil, fmt.Errorf("unexpected positional arguments")
	}
	modes := 0
	for _, set := range []bool{*validateOnly, *buildOnly, *publish} {
		if set {
			modes++
		}
	}
	if modes > 1 {
		return nil, fmt.Errorf("--validate-only, --build-only and --publish are mutually exclusive")
	}
	opts := &ciOptions{
		Config: *config, Environment: *environment, Project: *project, Group: *group,
		Mode: modePublish, Wait: *wait, Approve: *approve, All: all,
		DeliveryID: *deliveryID, Force: *force, NoSubmit: *noSubmit, Jobs: *jobs,
		PollInterval: ciPollInterval, WaitTimeout: ciWaitTimeout,
	}
	switch {
	case *validateOnly:
		opts.Mode = modeValidate
	case *buildOnly:
		opts.Mode = modeBuild
	}
	if opts.All {
		if opts.Config != "" || opts.Project != "" || opts.Group != "" || opts.DeliveryID != "" {
			return nil, fmt.Errorf("grail ci all discovers delivery.yaml files itself; drop --config/--project/--group/--delivery-id")
		}
		if opts.Environment == "" {
			opts.Environment = "production"
		}
		if opts.Mode == modePublish {
			// 全量模式就是「一条命令把新版本推到生产」：提交后自动跟进并批准应用。
			opts.Wait = true
			opts.Approve = true
		}
	}
	if opts.Approve {
		opts.Wait = true
	}
	if opts.Config == "" && !opts.All {
		return nil, fmt.Errorf("--config is required")
	}
	if opts.Environment == "" {
		return nil, fmt.Errorf("--environment is required")
	}
	if opts.DeliveryID != "" {
		if opts.Mode != modePublish || opts.NoSubmit || opts.Force || opts.Project != "" || opts.Group != "" {
			return nil, fmt.Errorf("--delivery-id only queries an existing delivery; drop --project/--group/--force/--no-submit-delivery/--validate-only/--build-only")
		}
	} else if opts.Mode != modePublish && (opts.Force || opts.NoSubmit || opts.Wait) {
		return nil, fmt.Errorf("--force, --no-submit-delivery and --wait need the publish mode")
	} else if opts.Wait && opts.NoSubmit {
		return nil, fmt.Errorf("--wait needs a delivery to follow; drop --no-submit-delivery")
	}
	return opts, nil
}

// runCI 是 grail ci 的入口：解析参数后执行固定输入 → 检查/构建 → 发布 → 提交交付版本。
func runCI(ctx context.Context, args []string, transport http.RoundTripper, out io.Writer) error {
	opts, err := parseCIOptions(args)
	if err != nil || opts == nil {
		return err
	}
	if opts.All {
		return runCIAll(ctx, opts, transport, out)
	}
	return runCIWithAuthRetry(ctx, opts, transport, out)
}

// runCIWithAuthRetry 执行一轮 CI；若凭据被原站拒绝（401/403），交互式重新索取该
// 类别凭据并落盘，然后整轮重试一次。ci 是幂等的（同 commit → skipped；交付 ID 由
// 内容推导 → 原站按重试接受），整轮重跑安全。非交互时把原错误与 login 指引抛出。
func runCIWithAuthRetry(ctx context.Context, opts *ciOptions, transport http.RoundTripper, out io.Writer) error {
	err := executeCI(ctx, opts, transport, out)
	kind, rejected := client.AuthRejected(err)
	if !rejected {
		return err
	}
	if !inputInteractive() {
		return fmt.Errorf("%w\ncredential %q was rejected and no terminal is available: run `grail login` to re-enter it", err, kind)
	}
	if _, rerr := refreshCredential(kind, "原站拒绝了已保存的凭据，请重新输入"); rerr != nil {
		return rerr
	}
	progressf(out, "credential refreshed, rerunning\n")
	return executeCI(ctx, opts, transport, out)
}

func executeCI(ctx context.Context, opts *ciOptions, transport http.RoundTripper, out io.Writer) error {
	cfg, baseDir, configDigest, err := loadDeliveryConfig(opts.Config)
	if err != nil {
		return err
	}
	deliver := opts.Mode == modePublish && !opts.NoSubmit && opts.DeliveryID == ""
	// `grail ci all`：没有任何项目声明 desired 的仓库（纯插件/纯库）自动降级为
	// 只发布产物、不提交交付——与其文档口径一致，全量流程因此可以闭眼跑通。
	if deliver && opts.All {
		if probe, perr := cfg.resolveSelection("", ""); perr == nil && !hasDesired(cfg, probe) {
			opts.NoSubmit, opts.Wait, opts.Approve, deliver = true, false, false, false
			progressf(out, "artifacts-only repo (no desired declared): publish without a delivery\n")
		}
	}
	if err := cfg.validate(deliver); err != nil {
		return err
	}
	env, err := cfg.environment(opts.Environment)
	if err != nil {
		return err
	}
	if opts.DeliveryID != "" {
		// 查询既有交付同样只信钉住的根公钥验过的信封，先取锚点再发请求。
		root, err := rootAnchor(opts.Environment, env)
		if err != nil {
			return err
		}
		return queryDelivery(ctx, opts, env, root, transport, out)
	}
	names, err := cfg.resolveSelection(opts.Project, opts.Group)
	if err != nil {
		return err
	}

	// 凭据取用顺序：显式 env > 本地凭据库（grail login）> 交互输入并持久化。
	// 只有 publish 模式才需要 grail 令牌；validate/build 干跑不必索取。
	var publishToken, readToken string
	if opts.Mode == modePublish {
		var terr error
		if publishToken, readToken, terr = grailTokens(true); terr != nil {
			return terr
		}
	}
	if opts.Wait || opts.Approve {
		if env.CupbearerBaseURL == "" {
			return fmt.Errorf("environments.%s.cupbearer_base_url is required for --wait/--approve", opts.Environment)
		}
		if _, err := resolveCredential(credDeploy, ""); err != nil {
			return err
		}
	}

	// 交付记录必须由本地钉住的原站根公钥验签；没有锚点就在动手前失败，
	// 绝不先上传再发现无法验证回执。
	var root ed25519.PublicKey
	if deliver {
		if root, err = rootAnchor(opts.Environment, env); err != nil {
			return err
		}
	}

	// 固定输入：每个参与仓库的提交与工作区状态、环境清单的摘要与修订。
	progressf(out, "delivery config %s digest %s\n", opts.Config, configDigest)
	pins := map[string]repoPin{}
	for _, name := range names {
		project := cfg.Projects[name]
		pin, err := pinRepo(ctx, resolveRelative(baseDir, *project.Repo), project.GitRepo)
		if err != nil {
			return fmt.Errorf("project %s: %w", name, err)
		}
		pins[name] = pin
		progressf(out, "[%s] repo %s commit %s dirty=%t git_repo %s\n", name, pin.Dir, pin.Commit, pin.Dirty, pin.GitRepo)
	}
	manifestPin := envManifestPin{}
	if deliver {
		manifestPin, err = pinEnvManifest(ctx, baseDir, *env.EnvManifest)
		if err != nil {
			return err
		}
		progressf(out, "[%s] env manifest %s revision %s digest %s dirty=%t\n",
			opts.Environment, manifestPin.Path, manifestPin.Revision, manifestPin.Digest, manifestPin.Dirty)
	}
	dirty := dirtyInputs(names, pins, manifestPin, deliver)
	if len(dirty) > 0 {
		if opts.Mode == modePublish && !opts.Force {
			return fmt.Errorf("dirty worktree blocks publishing: %s (commit the changes or pass --force)", strings.Join(dirty, ", "))
		}
		if opts.Force {
			progressf(out, "force: publishing from a dirty worktree: %s\n", strings.Join(dirty, ", "))
		} else {
			progressf(out, "warning: dirty worktree: %s (publishing would be blocked without --force)\n", strings.Join(dirty, ", "))
		}
	}

	selected, err := deliveryArtifacts(cfg, env.Platform, names, deliver)
	if err != nil {
		return err
	}

	switch opts.Mode {
	case modeValidate:
		rows := make([]projectStatus, 0, len(names))
		for _, name := range names {
			identity, version := identityFor(cfg.Projects[name], pins[name])
			rows = append(rows, projectStatus{
				Project: name, Status: statusValidated,
				Detail: fmt.Sprintf("commit %s identity %s version %s", pins[name].Commit, identity[:12], version),
			})
		}
		printTable(out, rows)
		return nil
	case modeBuild:
		return buildOnly(ctx, cfg, names, pins, out)
	}
	return publishAndDeliver(ctx, opts, cfg, env, names, pins, manifestPin, selected, root, publishToken, readToken, transport, out)
}

// dirtyInputs 列出工作区有未提交改动的输入（项目仓库与环境清单）。
func dirtyInputs(names []string, pins map[string]repoPin, manifestPin envManifestPin, deliver bool) []string {
	var dirty []string
	for _, name := range names {
		if pins[name].Dirty {
			dirty = append(dirty, name)
		}
	}
	if deliver && manifestPin.Dirty {
		dirty = append(dirty, "env manifest "+manifestPin.Path)
	}
	return dirty
}

// deliveryArtifacts 为每个参与交付的项目选定交付清单引用的产物：本平台上声明的
// 全部产物，按声明顺序，首个是可执行产物。
func deliveryArtifacts(cfg *deliveryConfig, platform string, names []string, deliver bool) (map[string][]artifactConfig, error) {
	selected := map[string][]artifactConfig{}
	if !deliver {
		return selected, nil
	}
	for _, name := range names {
		// 站点归档按 static 平台选取，与环境的服务运行平台无关。
		sitePlatform := platform
		if cfg.Projects[name].Kind == "static_site" {
			sitePlatform = "static"
		}
		declared, err := cfg.Projects[name].artifactsFor(sitePlatform)
		if err != nil {
			return nil, fmt.Errorf("project %s: %w", name, err)
		}
		selected[name] = declared
	}
	return selected, nil
}

func buildOnly(ctx context.Context, cfg *deliveryConfig, names []string, pins map[string]repoPin, out io.Writer) error {
	rows := make([]projectStatus, 0, len(names))
	failed := 0
	for _, name := range names {
		progressf(out, "[%s] check and build in %s\n", name, pins[name].Dir)
		artifacts, err := buildProject(ctx, cfg.Projects[name], pins[name].Dir, out)
		if err != nil {
			failed++
			rows = append(rows, projectStatus{Project: name, Status: buildStatus(err), Detail: firstLine(err.Error())})
			continue
		}
		rows = append(rows, projectStatus{Project: name, Status: statusBuilt, Detail: describeBuilt(artifacts)})
	}
	printTable(out, rows)
	if failed > 0 {
		return fmt.Errorf("%d project(s) failed checks or builds", failed)
	}
	return nil
}

func publishAndDeliver(ctx context.Context, opts *ciOptions, cfg *deliveryConfig, env *environmentConfig, names []string,
	pins map[string]repoPin, manifestPin envManifestPin, selected map[string][]artifactConfig, root ed25519.PublicKey,
	publishToken, readToken string, transport http.RoundTripper, out io.Writer) error {
	publishCl := client.New(*env.GrailBaseURL).WithBearer(publishToken)
	publishCl.HTTP.Transport = transport
	publishCl.Credential = credPublish
	readCl := client.New(*env.GrailBaseURL).WithBearer(readToken)
	readCl.HTTP.Transport = transport
	readCl.Credential = credRead

	rows := make([]projectStatus, 0, len(names))
	published := map[string][]artifactRef{}
	var failed []string
	for _, name := range names {
		project := cfg.Projects[name]
		pin := pins[name]
		identity, baseVersion := identityFor(project, pin)
		progressf(out, "[%s] build identity %s version %s\n", name, identity[:12], baseVersion)

		resolved, err := lookupIdentity(ctx, readCl, *project.GrailProject, *project.Channel, baseVersion)
		if err != nil {
			failed = append(failed, name)
			rows = append(rows, projectStatus{Project: name, Status: statusError, Detail: err.Error()})
			continue
		}
		version := baseVersion
		if resolved != nil && !opts.Force {
			refs, err := reusableArtifacts(resolved, *project.GrailProject, *project.Channel, project.Build.Artifacts)
			if err != nil {
				failed = append(failed, name)
				rows = append(rows, projectStatus{Project: name, Status: statusError, Detail: err.Error()})
				continue
			}
			published[name] = refs
			progressf(out, "[%s] skipped: build identity is already published\n", name)
			rows = append(rows, projectStatus{Project: name, Status: statusSkipped, Detail: describeRefs(refs)})
			continue
		}
		if opts.Force {
			if resolved != nil {
				version = forcedVersionName(baseVersion, time.Now())
				progressf(out, "[%s] force: identity version %s already exists, rebuilding and publishing %s\n", name, baseVersion, version)
			} else {
				progressf(out, "[%s] force: no published identity version, publishing %s\n", name, version)
			}
			if pin.Dirty {
				progressf(out, "[%s] force: dirty worktree, the version name carries -dirty\n", name)
			}
		}
		progressf(out, "[%s] check and build in %s\n", name, pin.Dir)
		artifacts, err := buildProject(ctx, project, pin.Dir, out)
		if err != nil {
			failed = append(failed, name)
			rows = append(rows, projectStatus{Project: name, Status: buildStatus(err), Detail: firstLine(err.Error())})
			continue
		}
		refs, err := publishProject(ctx, publishCl, readCl, *project.GrailProject, *project.Channel, version, pin.Commit, artifacts, out)
		if err != nil {
			failed = append(failed, name)
			rows = append(rows, projectStatus{Project: name, Status: statusError, Detail: err.Error()})
			continue
		}
		published[name] = refs
		rows = append(rows, projectStatus{Project: name, Status: statusPublished, Detail: describeRefs(refs)})
	}
	printTable(out, rows)

	if opts.NoSubmit {
		if len(failed) > 0 {
			return fmt.Errorf("%d project(s) failed; no delivery was submitted%s", len(failed), describeFailures(rows))
		}
		return nil
	}

	// 交付清单引用的每个产物都必须已签发，缺一个就不提交：多产物服务不能退化成
	// 只引用可执行产物，否则附属产物（前端归档等）就成了无人签发的口头约定。
	deliveryRefs := map[string][]artifactRef{}
	var missing []string
	for _, name := range names {
		refs, absent := publishedRefs(published[name], selected[name])
		if len(absent) > 0 {
			missing = append(missing, fmt.Sprintf("%s (%s)", name, strings.Join(absent, ", ")))
			continue
		}
		deliveryRefs[name] = refs
	}
	if len(missing) > 0 {
		return fmt.Errorf("delivery not submitted: missing published artifacts: %s%s%s",
			strings.Join(missing, ", "), describeBlocked(cfg, names, failed), describeFailures(rows))
	}

	// producer 站点从各服务 pinned 检出的 deploy-manifest facts.static_site 展开；
	// 没有环境绑定的站点不参与交付（打印 unmanaged），交付保持纯服务形状。
	producerSites, err := expandProducerSites(names, cfg.Projects, pins, manifestPin.Sites, out)
	if err != nil {
		return err
	}
	manifest, err := assembleDelivery(deliveryInput{
		Environment: opts.Environment, EnvManifest: manifestPin, Names: names,
		Projects: cfg.Projects, Pins: pins, Artifacts: deliveryRefs,
		ProducerSites: producerSites, Now: time.Now(),
	})
	if err != nil {
		return err
	}
	status, signed, err := submitDelivery(ctx, publishCl, manifest, root)
	if err != nil {
		return err
	}
	outcome := "created"
	if status == http.StatusOK {
		outcome = "identical retry accepted"
	}
	// seq、issuer 只取自验签通过的负载，不取本地推导的内容。
	progressf(out, "delivery %s submitted (%s) seq %d issuer %s services %d sites %d env revision %s\n",
		signed.DeliveryID, outcome, signed.Seq, signed.Issuer, len(manifest.Services), len(manifest.Sites), manifest.EnvManifest.Revision)
	if opts.Wait {
		return followDeploy(ctx, opts, env, manifest.DeliveryID, hasRetireSite(manifest.Sites), transport, out)
	}
	return nil
}

// describeFailures 列出未成功的项目及其原因，让最终错误自带根因。
func describeFailures(rows []projectStatus) string {
	var parts []string
	for _, row := range rows {
		if row.Status == statusSkipped || row.Status == statusPublished {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s %s: %s", row.Project, row.Status, row.Detail))
	}
	if len(parts) == 0 {
		return ""
	}
	return "; failures: " + strings.Join(parts, "; ")
}

// describeBlocked 说明因产物缺失而被阻止的依赖方（直接与传递依赖）。
func describeBlocked(cfg *deliveryConfig, names, failed []string) string {
	var blocked []string
	for _, name := range names {
		for _, dependency := range failed {
			if name != dependency && dependsOn(cfg, name, dependency) {
				blocked = append(blocked, name)
				break
			}
		}
	}
	if len(blocked) == 0 {
		return ""
	}
	return "; blocked dependents: " + strings.Join(blocked, ", ")
}

// dependsOn 报告 project 是否（传递）依赖 dependency。
func dependsOn(cfg *deliveryConfig, project, dependency string) bool {
	seen := map[string]bool{}
	var walk func(name string) bool
	walk = func(name string) bool {
		for _, dep := range cfg.Projects[name].DependsOn {
			if dep == dependency {
				return true
			}
			if seen[dep] {
				continue
			}
			seen[dep] = true
			if walk(dep) {
				return true
			}
		}
		return false
	}
	return walk(project)
}

// publishedRefs 按声明顺序取出一个项目已签发的全部交付产物，并列出缺失项。
// published 覆盖该项目构建出的所有平台产物，declared 是本环境要交付的那批。
func publishedRefs(published []artifactRef, declared []artifactConfig) ([]artifactRef, []string) {
	index := make(map[string]artifactRef, len(published))
	for _, ref := range published {
		index[ref.Resource+"/"+ref.Platform] = ref
	}
	refs := make([]artifactRef, 0, len(declared))
	var missing []string
	for _, artifact := range declared {
		if artifact.Resource == nil || artifact.Platform == nil {
			continue
		}
		ref, ok := index[*artifact.Resource+"/"+*artifact.Platform]
		if !ok {
			missing = append(missing, fmt.Sprintf("%s on %s", *artifact.Resource, *artifact.Platform))
			continue
		}
		refs = append(refs, ref)
	}
	return refs, missing
}

// queryDelivery 按 --delivery-id 查询已提交的交付版本（可继续 --wait）。
func queryDelivery(ctx context.Context, opts *ciOptions, env *environmentConfig, root ed25519.PublicKey, transport http.RoundTripper, out io.Writer) error {
	if !deliveryIDPattern.MatchString(opts.DeliveryID) {
		return fmt.Errorf("invalid --delivery-id %q, expected [A-Za-z0-9._-]{1,128}", opts.DeliveryID)
	}
	_, readToken, err := grailTokens(false)
	if err != nil {
		return err
	}
	if opts.Wait || opts.Approve {
		if env.CupbearerBaseURL == "" {
			return fmt.Errorf("environments.%s.cupbearer_base_url is required for --wait/--approve", opts.Environment)
		}
		if _, err := resolveCredential(credDeploy, ""); err != nil {
			return err
		}
	}
	cl := client.New(*env.GrailBaseURL).WithBearer(readToken)
	cl.HTTP.Transport = transport
	cl.Credential = credRead
	manifest, err := describeDelivery(ctx, cl, opts.DeliveryID, root)
	if err != nil {
		return err
	}
	progressf(out, "delivery %s seq %d issuer %s issued_at %s environment %s\n",
		manifest.DeliveryID, manifest.Seq, manifest.Issuer, manifest.IssuedAt, manifest.Environment)
	progressf(out, "env manifest %s revision %s digest %s\n",
		manifest.EnvManifest.Path, manifest.EnvManifest.Revision, manifest.EnvManifest.Digest)
	for _, service := range manifest.Services {
		progressf(out, "  %s %s commit %s\n", service.ServiceID, service.GitRepo, service.Commit)
		for _, artifact := range serviceArtifacts(service) {
			progressf(out, "    artifact %s/%s/%s %s %s (%d bytes)\n",
				artifact.Project, artifact.Channel, artifact.Version,
				artifact.Resource, artifact.Digest, artifact.Size)
		}
	}
	for _, site := range manifest.Sites {
		progressf(out, "  site %s (%s) intent %s domain %s\n",
			site.ServiceID, site.ContentSource, site.Binding.Intent, site.Binding.PrimaryDomain)
	}
	if opts.Wait {
		return followDeploy(ctx, opts, env, manifest.DeliveryID, hasRetireSite(manifest.Sites), transport, out)
	}
	return nil
}

// followDeploy 轮询部署状态并报告结果；失败时带上交付 ID 以便接续查询。
// manualOnly 表示交付含退役站点：即使 --approve 也不自动批准，待审批即收尾。
func followDeploy(ctx context.Context, opts *ciOptions, env *environmentConfig, deliveryID string, manualOnly bool, transport http.RoundTripper, out io.Writer) error {
	token, err := resolveCredential(credDeploy, "")
	if err != nil {
		return err
	}
	deploy := newDeployClient(env.CupbearerBaseURL, token, transport)
	var status model.DeployDeliveryDetail
	if opts.Approve {
		var driveOpts []func(*applyDrive)
		if manualOnly {
			driveOpts = append(driveOpts, func(st *applyDrive) { st.manualOnly = true })
		}
		status, err = driveDeploy(ctx, deploy, deliveryID, opts.PollInterval, opts.WaitTimeout, out, driveOpts...)
	} else {
		status, err = waitForDeploy(ctx, deploy, deliveryID, opts.PollInterval, opts.WaitTimeout, out)
	}
	if err != nil {
		return fmt.Errorf("%w (resume with grail ci --config <delivery.yaml> --environment %s --delivery-id %s --wait)",
			err, opts.Environment, deliveryID)
	}
	reportDeployStatus(out, status)
	if !model.DeploySucceeded(status.DeployState()) {
		return fmt.Errorf("delivery %s ended in deploy state %q (resume with grail ci --config <delivery.yaml> --environment %s --delivery-id %s --wait)",
			deliveryID, status.DeployState(), opts.Environment, deliveryID)
	}
	return nil
}

func printTable(out io.Writer, rows []projectStatus) {
	progressf(out, "\n===== summary =====\n")
	progressf(out, "%-16s %-13s %s\n", "project", "status", "detail")
	for _, row := range rows {
		progressf(out, "%-16s %-13s %s\n", row.Project, row.Status, row.Detail)
	}
}

func buildStatus(err error) string {
	if errors.Is(err, errCheckFailed) {
		return statusCheckFailed
	}
	return statusBuildFailed
}

func describeRefs(refs []artifactRef) string {
	parts := make([]string, 0, len(refs))
	for _, ref := range refs {
		parts = append(parts, fmt.Sprintf("%s %s %s (%d bytes)", ref.Version, ref.Resource, ref.Digest, ref.Size))
	}
	return strings.Join(parts, ", ")
}

// serviceArtifacts 给出一个服务交付的全部产物：多产物清单用 artifacts[]
// （首个即可执行产物），单产物清单只有 artifact，两种形状都要能如实展示。
func serviceArtifacts(service model.DeliveryService) []model.DeliveryArtifact {
	if len(service.Artifacts) > 0 {
		return service.Artifacts
	}
	return []model.DeliveryArtifact{service.Artifact}
}

func describeBuilt(artifacts []builtArtifact) string {
	parts := make([]string, 0, len(artifacts))
	for _, artifact := range artifacts {
		parts = append(parts, fmt.Sprintf("%s %s %s (%d bytes)", artifact.Path, artifact.Resource, artifact.Digest, artifact.Size))
	}
	return strings.Join(parts, ", ")
}

func firstLine(text string) string {
	if index := strings.IndexByte(text, '\n'); index >= 0 {
		return text[:index]
	}
	return text
}
