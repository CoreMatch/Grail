package main

import (
	"bytes"
	"context"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"Grail/internal/model"
)

// repoPin 是一次交付固定的仓库输入：本地检出、HEAD 提交、工作区是否脏、
// 以及写进交付清单的仓库名（CoreMatch/Armorial-Core 形式）。
type repoPin struct {
	Dir     string
	Commit  string
	Dirty   bool
	GitRepo string
}

// pinRepo 固定一个项目仓库的输入：HEAD 提交与工作区状态。git_repo 未声明时
// 从 origin 远端推导，推导不出就报错——交付清单里的仓库名不允许留空。
func pinRepo(ctx context.Context, dir, declaredGitRepo string) (repoPin, error) {
	pin := repoPin{Dir: dir}
	info, err := os.Stat(dir)
	if err != nil {
		return pin, fmt.Errorf("repo %s: %w", dir, err)
	}
	if !info.IsDir() {
		return pin, fmt.Errorf("repo %s is not a directory", dir)
	}
	commit, err := gitCommit(ctx, dir)
	if err != nil {
		return pin, fmt.Errorf("repo %s is not a usable git checkout: %w", dir, err)
	}
	pin.Commit = commit
	dirty, err := gitDirty(ctx, dir)
	if err != nil {
		return pin, err
	}
	pin.Dirty = dirty
	if declaredGitRepo != "" {
		pin.GitRepo = declaredGitRepo
		return pin, nil
	}
	remote, err := gitOutput(ctx, dir, "remote", "get-url", "origin")
	if err != nil {
		return pin, fmt.Errorf("repo %s: cannot derive git_repo from origin (%w); declare git_repo in the config", dir, err)
	}
	pin.GitRepo, err = normalizeRemote(remote)
	if err != nil {
		return pin, fmt.Errorf("repo %s: cannot derive git_repo from origin %q (%w); declare git_repo in the config", dir, remote, err)
	}
	return pin, nil
}

// envManifestPin 是环境清单的固定引用：声明路径、环境仓修订、内容摘要，
// 以及清单为站点解析出的部署绑定（sites，规范化后随交付一起签名）。
type envManifestPin struct {
	Path     string
	Revision string
	Digest   string
	Dirty    bool
	Sites    []model.DeliverySiteBinding
}

// pinEnvManifest 固定环境清单：读取字节算摘要，并取其所属仓库的 HEAD 修订。
func pinEnvManifest(ctx context.Context, baseDir, declared string) (envManifestPin, error) {
	pin := envManifestPin{Path: declared}
	absolute := resolveRelative(baseDir, declared)
	data, err := os.ReadFile(absolute)
	if err != nil {
		return pin, fmt.Errorf("env manifest: %w", err)
	}
	pin.Digest = digestBytes(data)
	sites, err := parseEnvSiteBindings(data)
	if err != nil {
		return pin, fmt.Errorf("env manifest %s: %w", absolute, err)
	}
	pin.Sites = sites
	dir := filepath.Dir(absolute)
	revision, err := gitCommit(ctx, dir)
	if err != nil {
		return pin, fmt.Errorf("env manifest %s must live in a git checkout: %w", absolute, err)
	}
	pin.Revision = revision
	dirty, err := gitDirty(ctx, dir)
	if err != nil {
		return pin, err
	}
	pin.Dirty = dirty
	return pin, nil
}

// gitDirty 报告工作区是否有未提交改动（含未跟踪文件）。
func gitDirty(ctx context.Context, dir string) (bool, error) {
	out, err := gitOutput(ctx, dir, "status", "--porcelain")
	if err != nil {
		return false, fmt.Errorf("git status in %s: %w", dir, err)
	}
	return strings.TrimSpace(out) != "", nil
}

func gitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if message := strings.TrimSpace(stderr.String()); message != "" {
			return "", fmt.Errorf("%s", message)
		}
		return "", err
	}
	return strings.TrimSpace(string(bytes.TrimSpace(out))), nil
}

// normalizeRemote 把 git 远端地址归一化为 <owner>/<repo> 形式的仓库名。
func normalizeRemote(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("origin remote is empty")
	}
	var path string
	switch {
	case strings.Contains(raw, "://"):
		endpoint, err := url.Parse(raw)
		if err != nil {
			return "", err
		}
		if endpoint.Host == "" {
			return "", fmt.Errorf("remote has no host")
		}
		path = endpoint.Path
	case strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, ".") || strings.HasPrefix(raw, "~"):
		return "", fmt.Errorf("remote is a local path")
	default:
		// scp 形式：git@host:owner/repo.git
		host, rest, ok := strings.Cut(raw, ":")
		if !ok || host == "" || strings.Contains(host, "/") {
			return "", fmt.Errorf("unrecognised remote form")
		}
		path = rest
	}
	path = strings.Trim(path, "/")
	path = strings.TrimSuffix(path, ".git")
	if path == "" || !strings.Contains(path, "/") {
		return "", fmt.Errorf("remote does not name an owner/repo path")
	}
	if strings.ContainsAny(path, " \t\n") {
		return "", fmt.Errorf("remote path contains whitespace")
	}
	return path, nil
}
