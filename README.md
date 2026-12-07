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
