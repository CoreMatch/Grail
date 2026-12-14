# Grail

Grail uploads already-built artifacts and asks a Cupbearer origin to publish a signed release. Run a separate deployment operation in Cupbearer when the release is ready to deploy.

Build with Go 1.26.10 or later using `go build -o grail .`. Set `GRAIL_PUBLISH_TOKEN` to a Cupbearer publish token authorized for the requested channel.

```sh
./grail --base-url https://artifacts.example.com \
  --project demo --channel release --version 1.0.0 \
  --resource demo:linux-amd64:./dist/demo
```

Repeat `--resource` for additional platforms. Retrying an identical version returns the existing signed release. Different artifacts at the same version require a new version.

For build provenance, use `--builder` and `--commit`. To record the source
release, pass `--derived-channel` and `--derived-version`, with optional
`--derived-note` and `--same-content`.

Commit dedup: when `--commit` is given, Grail resolves the channel's latest
version first and silently skips publishing (exit 0) if it was built from the
same commit. Pass `--force` to publish anyway. The resolve uses
`GRAIL_READ_TOKEN` (falling back to `GRAIL_PUBLISH_TOKEN`); a failed resolve
is a hard error, never a silent skip.

## grail ci（交付入口）

`grail ci` 由一份 `delivery.yaml` 驱动「固定输入 → 检查/构建 → 发布 → 提交交付版本」，
用于取代工作区里的发布脚本。原有的标志位发布方式（`grail --project …`）保持不变。

```sh
grail ci --config delivery.yaml --environment production --project hrpauth
grail ci --config delivery.yaml --environment production --group backend --wait
grail ci --config delivery.yaml --environment production --delivery-id ci-… --wait
grail ci all                      # 在工作区根目录：发现各级 delivery.yaml，并行发布并自动批准/应用
grail login                       # 一次性录入并持久化凭据（本地凭据库）
```

| 参数 | 作用 |
| --- | --- |
| `--config` | 交付配置文件，必填 |
| `--environment` | 目标环境名，必填，取自配置 |
| `--project` / `--group` | 单个项目或项目组，只能给一个；选中项连同其传递依赖一起交付 |
| `--validate-only` | 只解析并校验配置与 Git 输入，不构建、不上传、不发起任何网络请求 |
| `--build-only` | 只运行检查与构建，保留本地产物，不访问远端 |
| `--publish` | 默认行为：检查、构建、上传、发布并提交交付版本 |
| `--no-submit-delivery` | 只发布、不提交交付（库、资产等没有部署目标的项目） |
| `--force` | 显式重跑：身份已发布也重新构建并发布新版本；允许从脏工作区发布 |
| `--delivery-id` | 不构建不提交，按 ID 查询或接续等待已有交付 |
| `--wait` | 提交后轮询部署状态直到终态，报告结果与所需人工动作 |
| `--approve` | 配合 `--wait`：遇到 `pending-approval` 自动取当前 plan_digest 批准并 apply，继续轮询到真终态 |
| `--jobs` | 配合 `all`：同时运行的仓数。`N>0` 用 N；`N=0` 或不给用 CPU 核数（`runtime.NumCPU()`）；`N<0` 不限并发 |
| `all`（位置参数，须在最前） | 从当前目录向下最多 3 级发现全部 `delivery.yaml`，**默认并行**执行各仓的完整协议（见下「多仓并行与跨仓顺序」）；环境缺省 `production`，发布模式自动 `--wait --approve`；没有任何项目声明 `desired` 的纯产物仓自动降级为只发布不提交交付；单仓失败不阻断其余仓库，末尾汇总 |

### 多仓并行与跨仓顺序

`grail ci all` 默认把所有仓一起跑（并发上限 = CPU 核数，`--jobs` 可调，`--jobs -1` 不限），
只有清单显式声明先后时才排队：

```yaml
after:                      # 可省略：省略即与其他仓并行；单仓执行（--config）时忽略
  - hrpauth                 # 相对扫描根目录的清单目录
  - matchcore/MatchCoreArena-Server
  - Avalon                  # 只写目录名也可以，前提是本次发现里全局唯一
```

- `after` 的每一项都必须在本次发现的仓里，且不能指向自己；目标认不出、目录名有歧义（多个同名仓）
  或首尾相接成环，都在起跑前整体报错，一个仓也不跑。
- 仓内仍按 `depends_on` 的拓扑顺序构建；仓间的顺序只由 `after` 决定，依赖满足即起跑。
- 每仓的进度先进各自的缓冲，跑完再整块刷出（保留 `===== [i/n] label =====` 头），
  并行时输出不交错；末尾汇总始终按发现顺序列出全部仓的 `ok` / `failed`。
- 某仓失败不影响它下游的仓继续跑（与单仓失败不阻断其余仓库同口径）；`Ctrl-C` 取消后已起跑的仓收尾，
  没起跑的在汇总里记为 `not run`。
- 编排面的 apply 是单飞的：并行时后到的仓会撞上 409，Grail 把它当作「排队」而不是失败，
  继续在 `approved` 上重试直到 `applied`，不会把交付卡在已批准状态。

### 凭据：一次录入，自动持久化

`grail login` 交互式录入四类凭据，写入本地凭据库 `<UserConfigDir>/grail/credentials.json`
（目录 0700、文件 0600，原子替换）；可选 `--grail-url` / `--cupbearer-url` 在录入时探测令牌有效性。
运行期取用顺序恒为 **显式环境变量 > 本地凭据库 > 交互输入并自动落盘**；凭据被原站拒绝（401/403）时
CLI 现场重新索取该凭据、覆盖保存并整轮重试（ci 全链路幂等，重跑安全）。非交互环境下取不到凭据则报错并提示 login。

环境变量仍可显式覆盖（CI 机器等场景），秘密不写进 `delivery.yaml`：

| 环境变量 | 用途 |
| --- | --- |
| `GRAIL_PUBLISH_TOKEN` | 上传产物、请求签发版本、提交交付版本 |
| `GRAIL_READ_TOKEN` | 查询已发布构建身份、回读签名清单、查询交付版本（缺省回退到发布令牌） |
| `CUPBEARER_DEPLOY_TOKEN` | `--wait` 轮询部署状态（`X-Deploy-Token`） |
| `GRAIL_ROOT_PUBLIC_KEY` | 钉住的原站根公钥（base64 的 ed25519），交付信封用它验签；优先于配置里的 `environments.<env>.root_public_key` |

### 执行流程

1. **固定输入**：每个参与仓库的 HEAD 提交（`git -C <repo> rev-parse HEAD`）、工作区是否脏、
   写进清单的仓库名（未声明 `git_repo` 时从 `origin` 远端推导），环境清单的摘要与所属仓库修订，
   以及交付配置文件本身的摘要，全部先打印再使用。工作区脏（含未跟踪文件）会明确报出并阻止发布，
   `--force` 才放行，且版本号带 `-dirty`。
2. **构建身份**：对（提交、脏标记、目标项目与渠道、检查/构建命令、环境、平台、产物映射）取规范 JSON 摘要，
   版本号为 `ci-<提交前12位>-<身份前12位>`。构建前按该版本号查询原站：已发布且覆盖全部声明产物、
   未被 yank 或宽限，就报告 `skipped` 并引用现有版本与摘要，不重编译不上传；查询失败是显式错误，
   不会被当成「无变更」。拓扑字段（期望配置、迁移、约束、依赖）不进身份，只改拓扑时复用已签发产物并形成新交付。
3. **检查与构建**：按 `depends_on` 拓扑顺序（依赖在前、同层按项目名字典序）执行；命令用 `sh -c` 在仓库目录运行，
   环境为进程环境叠加配置声明值（声明值覆盖同名进程变量）。检查失败记为 `check-failed` 且不构建；
   构建失败或声明的产物未生成都显式报错。检查失败同时阻止该产物的发布，以及任何依赖它的交付。
4. **发布**：上传 blob、请求签发版本（来源记录 `builder=grail-ci`、提交、构建时间），随后回读签名清单，
   取原站真正签发的摘要与大小，并与本地构建产物逐项比对（缺资源、摘要或大小不符都报错）。
   交付清单引用的每个产物都必须确认已签发，缺一个就报出缺哪个并**不提交**。
5. **提交交付版本**：组装并 `POST /v1/deliveries`，用钉住的原站根公钥验签返回的信封（见「信任边界」），
   只采用验签通过的负载；`--wait` 时轮询部署 API 到终态。失败时错误信息带交付 ID，
   可用 `--delivery-id` 接续查询（查询结果同样验签）。

输出是逐项目汇总表（`skipped` / `check-failed` / `build-failed` / `built` / `published` / `validated` / `error`）、
交付 ID 与部署状态（最终状态、生效版本、回滚结果、所需人工动作）。任何失败都以非零退出码结束。

### 信任边界（交付信封验签）

Grail CI 不轻信原站的回复。`POST /v1/deliveries` 与 `GET /v1/deliveries/{delivery_id}` 返回的是
**签名信封** `{payload, signature{key_id, alg, value}}`，Grail 用本地钉住的原站根公钥按 ed25519 验签，
只有验签通过的负载才被当作交付记录使用：

- 锚点来源：环境变量 `GRAIL_ROOT_PUBLIC_KEY` 优先，其次本地凭据库（`grail login` 录入），再次
  `environments.<env>.root_public_key`；交互式终端下都没有时现场索取并持久化。
  这些都是公开的签名密钥（base64 的 32 字节 ed25519 公钥），不是秘密，但由运行者掌控而不是由配置文件说了算。
- 缺锚点、信封未签名或只回裸清单、签名不匹配钉住的根、负载里的 `delivery_id` 与请求不一致——
  一律显式报错并以非零退出码结束，绝不退化为「按字段名解析摘要」。
- 打印出的 `seq`、`issuer` 以及 `--wait` 跟随的交付 ID 都取自验签后的负载。
- 只有会消费交付信封的路径需要锚点：提交交付与 `--delivery-id` 查询；`--validate-only`、`--build-only`、
  `--no-submit-delivery` 不要求锚点。
- 验签之外不做「负载与本地提交内容逐字段相等」的强校验：原站会丢弃它尚不支持的字段（如 `artifacts[]`），
  逐字段比对只会制造假失败。内容一致性由内容推导的交付 ID 与原站的 409 摘要语义保证。

### delivery.yaml

```yaml
after: []                                 # 可省略：`grail ci all` 里本仓必须排在其后的其他仓，见上
projects:
  hrpauth:
    repo: ../hrpauth/Armorial-Core        # 相对配置文件所在目录
    git_repo: CoreMatch/Armorial-Core     # 可省略：缺省从 origin 远端推导
    service_id: hrpauth-core
    grail_project: hrpauth
    channel: release
    build:
      check: ["go vet ./..."]             # 可省略：空表示不跑检查
      build: ["go build -o dist/hrpauth ."]
      env: {CGO_ENABLED: "0", GOOS: linux, GOARCH: amd64}
      platforms: [linux-amd64]
      artifacts:
        - {resource: hrpauth, path: dist/hrpauth, platform: linux-amd64}
        # 同一平台可继续声明附属产物（如前端归档），交付清单按声明顺序引用该平台的全部产物
    depends_on: []
    desired:
      manager: aapanel
      install_root: /www/wwwroot/armorial/hrpauth
      work_dir: ""
      binary_name: hrpauth
      panel_name: hrpauth
      ports: [{name: http, port: 2778}]
      domains: [auth.example]
      health: {kind: http, target: /healthz, expect_status: 200}
      config_refs: []
    migrations: []
    constraints:
      baseline: ""
      change_scope: [binary]
      required_capabilities: [read, stop, start]
      verification: []
      approval_required: false
groups:
  backend: [hrpauth, haygg]
environments:
  production:
    grail_base_url: https://artifacts.example.com
    cupbearer_base_url: https://deploy.example.com   # 不部署时可留空或省略
    env_manifest: deploy/production.yaml             # 环境清单文件，须位于某个 git 检出内
    platform: linux-amd64                            # 可省略：项目声明多个产物时必填
    root_public_key: <base64 ed25519>                # 可省略：钉住的原站根公钥，交付信封用它验签
```

校验是严格的，不会静默补默认值：

- 未知字段、重复键、多文档、类型不符在解析期直接报错。
- 必填：`repo`、`service_id`（全局唯一）、`grail_project`、`channel`、`build`（`build` 命令、`platforms`、`artifacts` 非空；
  产物的 `resource`/`path`/`platform` 必填，平台必须在 `platforms` 内声明，且每个平台都要有产物）。
- 提交交付时另需：`desired`（`manager`/`install_root`/`binary_name`/`panel_name`/`health{kind,target,expect_status}`）、
  `constraints`（`change_scope`、`required_capabilities` 非空，`approval_required` 必须显式声明）、环境的 `env_manifest`。
  `--no-submit-delivery` 与 `--delivery-id` 模式不要求这些拓扑字段。
- `depends_on` 只能引用已声明的项目，不得自引用、不得重复、不得成环；`groups` 的成员必须存在。
- 顶层 `after` 只在 `grail ci all` 里生效（单仓执行时忽略）：每一项必须是本次发现的某个清单目录
  （相对扫描根的路径，或全局唯一的目录名），不得自引用、不得成环，否则起跑前整体报错。
- `environments.*.grail_base_url`（以及非空的 `cupbearer_base_url`）必须是 HTTP(S) origin。
- `environments.*.root_public_key` 可省略；给出时必须能解码成 ed25519 根公钥，否则报「不是钉住的原站根公钥」。

交付清单相关约定：

- 选中项 = `--project`/`--group` 指定的项目及其全部传递依赖；依赖方的产物必须同批可用，所以依赖也进交付。
- 一个服务交付所选平台上声明的**全部**产物：环境 `platform` 命中该平台的所有产物声明，按声明顺序写进
  `services[].artifacts[]`，首个同时写入旧字段 `services[].artifact`（部署方要执行的那个产物）。
  未声明 `platform` 时要求项目只声明一个产物；声明多个产物就必须显式给出平台——「随便挑一个」不是交付语义。
- 只有一个产物时不写 `artifacts` 键：单产物服务的清单字节与交付 ID 逐字节不变，老部署方读 `artifact` 即可。
- `publish` 上传的是 `build.artifacts` 声明的全部产物（含其他平台的），交付只引用本平台的那批。
- `desired.depends_on` 写依赖项目的 `service_id`；`desired.panel_name` 写进清单的服务 `panel_name`。
- 迁移按依赖顺序拼接；约束按依赖顺序去重合并，`approval_required` 任一为真即为真，`baseline` 必须唯一（冲突报错）。
- 交付 ID 由提交内容（含 `issued_at`）推导：同一请求重试是幂等的（原站返回 200），内容不同则 ID 不同。

### 线上契约

交付版本（原站签发，字段名与顺序即规范 JSON）：

```
POST /v1/deliveries                      Authorization: Bearer <发布令牌>，仅原站
  body = DeliveryManifest 去掉服务端分配的 seq 与 issuer
  201 新建 | 200 同一 delivery_id 的相同内容重试 | 409 同一 delivery_id 不同内容
  响应 = 签名信封（与 GET 同形状），必须用钉住的根公钥验签后才采用
GET  /v1/deliveries?since=<cursor>&limit=<n>
  -> {"deliveries":[{delivery_id,seq,issuer,issued_at,environment,service_count,env_revision}],"cursor":"…"}
GET  /v1/deliveries/{delivery_id}
  -> {"payload":<DeliveryManifest JSON 原文>,"signature":{key_id,alg,value}}
```

```json
{
  "delivery_id": "ci-…", "seq": 0, "issuer": "", "issued_at": "2026-12-14T01:02:03Z",
  "environment": "production",
  "env_manifest": {"path": "deploy/production.yaml", "revision": "<git sha>", "digest": "sha256:<64hex>"},
  "services": [{
    "service_id": "hrpauth-core", "git_repo": "CoreMatch/Armorial-Core", "panel_name": "hrpauth", "commit": "<git sha>",
    "artifact": {"project": "hrpauth", "channel": "release", "version": "ci-…", "platform": "linux-amd64",
                 "resource": "hrpauth", "digest": "sha256:<64hex>", "size": 1024},
    "artifacts": ["同 artifact 形状，按声明顺序，首个等于 artifact；只有一个产物时省略这个键"],
    "desired": {"manager": "aapanel", "install_root": "/www/wwwroot/armorial/hrpauth", "work_dir": "",
                "binary_name": "hrpauth", "ports": [{"name": "http", "port": 2778}], "domains": ["auth.example"],
                "depends_on": [], "health": {"kind": "http", "target": "/healthz", "expect_status": 200},
                "config_refs": []}
  }],
  "migrations": [{"kind": "rename", "from": ["old"], "to": ["new"], "preconditions": [], "cutover": [],
                  "retire_when": "", "data_handling": "", "recovery": ""}],
  "constraints": {"baseline": "", "change_scope": ["binary"], "required_capabilities": ["read", "stop", "start"],
                  "verification": [], "approval_required": false}
}
```

`services[].artifacts[]` 是契约 1.19.0 的数组化多产物字段（`baremetal.artifacts[]`）：一个服务可以交付
二进制加前端归档等多个产物，单数 `artifact` 保留兼容并始终等于数组首个元素。原站与部署面都会忽略它们
还不支持的字段，所以 Grail 先于 Cupbearer 发出 `artifacts[]` 是安全的；但部署面真正消费附属产物
仍要等 Cupbearer 实现 `baremetal.artifacts[]`。MC-Contract 的 `grail.yaml` 目前仍是 openapi 0.3.0、
DeliveryService 只有单数 `artifact`，需要契约 owner 同步。

产物上传与发布沿用既有接口：`POST /v1/blobs`（`X-Grail-Digest`）、`POST /v1/projects/{project}/channels/{channel}/versions`，
读取用 `GET …/resolve?version=<版本号>`。契约的权威来源是 MC-Contract 的 `docs/api/openapi/grail.yaml`。

部署状态（`--wait`）：`GET <cupbearer_base_url>/api/v1/deploy/deliveries/{id}`，带 `X-Deploy-Token`。
响应是统一外壳 `{success, message, data}`，`data` 即契约 1.18.0 的 `DeployDeliveryDetail`：
`state`、`policy_decision`、`matched_rule`、`pending_reason`、`services`、
`plan{plan_digest, baseline, policy_version, steps[{name, action, target, detail, rollbackable, downtime, data, manual_recovery}]}`、
`approval{required, approved, plan_digest, approved_at, approved_by}`、
`executions[{id, plan_digest, state, started_at, finished_at, steps[{name, ok, detail}], notes}]`。
缺 `state` 视为契约不符并报错；响应里的 `delivery_id` 与请求不一致也报错。
状态枚举：`discovered | registered | pending-approval | approved | applying | applied | failed | rejected`。
终态：`applied`、`failed`、`rejected`，以及 `pending-approval` 与 `registered`——后两者轮询推不动，
报告为需要运维动作（批准或人工应用）；其余状态继续轮询，超时报错并给出交付 ID。
只有 `applied` 才以零退出码结束。

## Desktop app

The Wails desktop app covers every CLI flag and adds the surrounding workflow:

- **渠道现状**：查询渠道 latest（版本、发布序号、提交、构建器、资源），并在 Commit 与 latest 相同时提示会被跳过。
- **产物**：文件对话框多选，或直接输入路径添加；每个资源可单独设置资源名与平台。
- **构建来源**：一键从产物所在仓库读取 Git 提交。
- **发布后校验**：回读签名清单，并按规范取件 URL 逐个下载比对摘要与大小；失败会明确标红而不是静默通过。
- **复制等效 CLI 命令**：把当前表单转成可直接粘贴的 `grail …` 命令（令牌仍走环境变量）。
- **本次会话**：保留最近 10 次发布记录，可一键回填参数。

Set tokens in the form or leave them blank to use the same environment variables as the CLI.

Grail remembers the origin, project, channel, default platform, builder, and the
verification toggle in `grail/preferences.json` under the OS user configuration directory (for
example, `~/.config/grail/preferences.json` on Linux). Changes are saved when
you leave a preference field. Tokens, version, commit, release lineage, and
selected files are entered per session.

Build and launch from the repository root on Linux with GTK 3 and WebKitGTK 4.1
development packages installed:

```sh
go build -tags "desktop,production,webkit2_41" -o grail-desktop .
./grail-desktop
```

On macOS or Windows use `-tags "desktop,production"` and name the Windows
binary `grail-desktop.exe`. The desktop build uses embedded assets and does
not require Node.js or the Wails CLI.
