package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strings"
)

// errCheckFailed 标记检查阶段失败：调用方据此把项目记为 check-failed，
// 并阻止该产物的发布以及任何依赖它的交付。
var errCheckFailed = errors.New("check failed")

// builtArtifact 是一个刚构建出来的本地产物。
type builtArtifact struct {
	Resource string
	Platform string
	Path     string // 绝对路径
	Digest   string // sha256:<64hex>
	Size     int64
}

// buildProject 在项目仓库目录里按声明顺序执行检查与构建命令，返回各平台产物。
// 检查失败立即停止（不构建）；构建失败或产物缺失显式报错。
func buildProject(ctx context.Context, project *projectConfig, dir string, out io.Writer) ([]builtArtifact, error) {
	if err := runCommands(ctx, dir, "check", project.Build.Check, project.Build.Env, out); err != nil {
		return nil, fmt.Errorf("%w: %w", errCheckFailed, err)
	}
	if err := runCommands(ctx, dir, "build", project.Build.Build, project.Build.Env, out); err != nil {
		return nil, err
	}
	return collectArtifacts(dir, project.Build.Artifacts)
}

// runCommands 依次执行声明的命令；命令用 sh -c 在仓库目录执行，
// 环境 = 进程环境 + 配置声明的环境变量（声明值覆盖同名进程变量）。
func runCommands(ctx context.Context, dir, stage string, commands []string, env map[string]string, out io.Writer) error {
	for i, command := range commands {
		progressf(out, "  %s[%d]: %s\n", stage, i+1, command)
		if err := runCommand(ctx, dir, command, env, out); err != nil {
			return fmt.Errorf("%s %d (%s): %w", stage, i+1, command, err)
		}
	}
	return nil
}

// progressf 输出一行进度；out 为 nil 时静默（供只关心结果的调用方使用）。
func progressf(out io.Writer, format string, args ...any) {
	if out == nil {
		return
	}
	fmt.Fprintf(out, format, args...)
}

func runCommand(ctx context.Context, dir, command string, env map[string]string, out io.Writer) error {
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), envPairs(env)...)
	var captured bytes.Buffer
	if out != nil {
		cmd.Stdout = io.MultiWriter(&captured, out)
		cmd.Stderr = io.MultiWriter(&captured, out)
	} else {
		cmd.Stdout = &captured
		cmd.Stderr = &captured
	}
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%w\n%s", err, tail(captured.String(), 2000))
	}
	return nil
}

// collectArtifacts 确认每个声明的产物都已生成，并计算摘要与大小。
func collectArtifacts(dir string, declared []artifactConfig) ([]builtArtifact, error) {
	artifacts := make([]builtArtifact, 0, len(declared))
	for _, artifact := range declared {
		path := resolveRelative(dir, *artifact.Path)
		digest, size, err := digestFile(path)
		if err != nil {
			return nil, fmt.Errorf("artifact %s (%s) was not produced: %w", *artifact.Resource, *artifact.Platform, err)
		}
		artifacts = append(artifacts, builtArtifact{
			Resource: *artifact.Resource, Platform: *artifact.Platform, Path: path, Digest: digest, Size: size,
		})
	}
	return artifacts, nil
}

func digestFile(path string) (string, int64, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer file.Close()
	hash := sha256.New()
	size, err := io.Copy(hash, file)
	if err != nil {
		return "", 0, err
	}
	return fmt.Sprintf("sha256:%x", hash.Sum(nil)), size, nil
}

// envPairs 把声明环境展开为按变量名排序的 K=V 列表。
func envPairs(env map[string]string) []string {
	keys := make([]string, 0, len(env))
	for key := range env {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	pairs := make([]string, 0, len(keys))
	for _, key := range keys {
		pairs = append(pairs, key+"="+env[key])
	}
	return pairs
}

func tail(text string, limit int) string {
	text = strings.TrimRight(text, "\n")
	if len(text) <= limit {
		return text
	}
	return "..." + text[len(text)-limit:]
}
