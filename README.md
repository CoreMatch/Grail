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
