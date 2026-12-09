package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"strings"

	"Grail/internal/client"
	"Grail/internal/model"
)

type latestResource struct {
	Name     string `json:"name"`
	Platform string `json:"platform"`
	Digest   string `json:"digest"`
	Size     int64  `json:"size"`
}

type latestInfo struct {
	Version   string           `json:"version"`
	Seq       int64            `json:"seq"`
	Commit    string           `json:"commit"`
	Builder   string           `json:"builder"`
	BuiltAt   string           `json:"builtAt"`
	Resources []latestResource `json:"resources"`
}

type verifiedResource struct {
	Name     string `json:"name"`
	Platform string `json:"platform"`
	Digest   string `json:"digest"`
	Size     int64  `json:"size"`
	Matched  bool   `json:"matched"`
	Error    string `json:"error,omitempty"`
}

type verifyReport struct {
	Project   string             `json:"project"`
	Channel   string             `json:"channel"`
	Version   string             `json:"version"`
	Seq       int64              `json:"seq"`
	Resources []verifiedResource `json:"resources"`
	OK        bool               `json:"ok"`
	Error     string             `json:"error,omitempty"`
}

// inspectLatest 读取渠道当前 latest；渠道没有可选版本时返回 nil。
func inspectLatest(ctx context.Context, baseURL, project, channel, token string, transport http.RoundTripper) (*latestInfo, error) {
	if !validOrigin(baseURL) {
		return nil, fmt.Errorf("--base-url must be an HTTP(S) origin URL")
	}
	cl := client.New(baseURL).WithBearer(token)
	cl.HTTP.Transport = transport
	resolved, err := cl.ResolveLatest(ctx, project, channel)
	if err != nil {
		return nil, err
	}
	if resolved == nil {
		return nil, nil
	}
	info := &latestInfo{
		Version: resolved.Version,
		Seq:     resolved.Seq,
		Commit:  resolved.Provenance.Commit,
		Builder: resolved.Provenance.Builder,
		BuiltAt: resolved.Provenance.BuiltAt,
	}
	for _, resource := range resolved.Resources {
		info.Resources = append(info.Resources, latestResource{
			Name: resource.Name, Platform: resource.Platform, Digest: resource.Digest, Size: resource.Size,
		})
	}
	return info, nil
}

// verifyRelease 回读已发布版本，并按规范取件 URL 逐个下载比对摘要。
// 清单读取失败记入 report.Error；单个资源失败记入该资源的 Error。
func verifyRelease(ctx context.Context, baseURL, project, channel, version, token string, transport http.RoundTripper, progress func(string)) verifyReport {
	report := verifyReport{Project: project, Channel: channel, Version: version}
	cl := client.New(baseURL).WithBearer(token)
	cl.HTTP.Transport = transport

	if progress != nil {
		progress(fmt.Sprintf("回读清单 %s/%s/%s", project, channel, version))
	}
	resolved, err := cl.ResolveVersion(ctx, project, channel, version)
	if err != nil {
		report.Error = err.Error()
		return report
	}
	if resolved.Project != project || resolved.Channel != channel || resolved.Version != version {
		report.Error = fmt.Sprintf("origin returned %s/%s/%s, expected %s/%s/%s",
			resolved.Project, resolved.Channel, resolved.Version, project, channel, version)
		return report
	}
	if resolved.Signature.Alg != "ed25519" || resolved.Signature.KeyID == "" || resolved.Signature.Value == "" {
		report.Error = "origin returned an unsigned manifest"
		return report
	}
	report.Seq = resolved.Seq
	report.OK = len(resolved.Resources) > 0

	for _, resource := range resolved.Resources {
		item := verifiedResource{Name: resource.Name, Platform: resource.Platform, Digest: resource.Digest, Size: resource.Size}
		if progress != nil {
			progress(fmt.Sprintf("下载校验 %s（%s）", resource.Name, resource.Platform))
		}
		if err := downloadAndCheck(ctx, cl, project, channel, version, resource); err != nil {
			item.Error = err.Error()
			report.OK = false
		} else {
			item.Matched = true
		}
		report.Resources = append(report.Resources, item)
	}
	return report
}

func downloadAndCheck(ctx context.Context, cl *client.Client, project, channel, version string, resource model.Resource) error {
	path := fmt.Sprintf("/%s/%s/%s/%s",
		url.PathEscape(project), url.PathEscape(channel), url.PathEscape(version), url.PathEscape(resource.Platform))
	resp, err := cl.Do(ctx, http.MethodGet, path, nil, nil, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("fetch %s -> %d", path, resp.StatusCode)
	}
	hash := sha256.New()
	size, err := io.Copy(hash, resp.Body)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	if digest := fmt.Sprintf("sha256:%x", hash.Sum(nil)); digest != resource.Digest {
		return fmt.Errorf("digest mismatch: got %s, manifest declares %s", digest, resource.Digest)
	}
	if size != resource.Size {
		return fmt.Errorf("size mismatch: got %d, manifest declares %d", size, resource.Size)
	}
	return nil
}

// gitCommit 读取目录所属仓库的 HEAD 提交。
func gitCommit(ctx context.Context, dir string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "HEAD")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if message := strings.TrimSpace(stderr.String()); message != "" {
			return "", fmt.Errorf("%s", message)
		}
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// equivalentCommand 生成与当前表单等价的 CLI 命令（不含令牌，令牌走环境变量）。
func equivalentCommand(input publishInput) string {
	args := []string{
		"grail",
		"--base-url", input.BaseURL,
		"--project", input.Project,
		"--channel", input.Channel,
		"--version", input.Version,
	}
	optional := [][2]string{
		{"--builder", input.Builder},
		{"--commit", input.Commit},
		{"--derived-channel", input.DerivedChannel},
		{"--derived-version", input.DerivedVersion},
		{"--derived-note", input.DerivedNote},
	}
	for _, pair := range optional {
		if pair[1] != "" {
			args = append(args, pair[0], pair[1])
		}
	}
	for _, resource := range input.Resources {
		args = append(args, "--resource", resource.Name+":"+resource.Platform+":"+resource.Path)
	}
	if input.SameContent {
		args = append(args, "--same-content")
	}
	if input.Force {
		args = append(args, "--force")
	}
	quoted := make([]string, 0, len(args))
	for _, arg := range args {
		quoted = append(quoted, shellQuote(arg))
	}
	return strings.Join(quoted, " ")
}

func shellQuote(value string) string {
	if value != "" && strings.IndexFunc(value, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("_@%+=:,./-", r))
	}) == -1 {
		return value
	}
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}
