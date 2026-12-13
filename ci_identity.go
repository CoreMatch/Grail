package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sort"
	"time"
)

// identityVersion 是构建身份算法的版本号：配方语义变化时递增，
// 旧算法算出的身份不会被误判为"同一构建"。
const identityVersion = 1

// identityInput 是构建身份的规范化输入：仓库提交、工作区是否脏、目标项目与
// 渠道、以及会影响产物的全部构建配方（检查/构建命令、环境、平台、产物映射）。
// 拓扑字段（期望配置、迁移、约束、依赖）不进身份——只改拓扑时复用已签发产物。
type identityInput struct {
	Version      int                `json:"identity_version"`
	Commit       string             `json:"commit"`
	Dirty        bool               `json:"dirty"`
	GrailProject string             `json:"grail_project"`
	Channel      string             `json:"channel"`
	Check        []string           `json:"check"`
	Build        []string           `json:"build"`
	Env          map[string]string  `json:"env"`
	Platforms    []string           `json:"platforms"`
	Artifacts    []identityArtifact `json:"artifacts"`
}

type identityArtifact struct {
	Resource string `json:"resource"`
	Path     string `json:"path"`
	Platform string `json:"platform"`
}

// identityFor 由项目配置与固定输入算出构建身份（十六进制摘要）与确定性版本号。
func identityFor(project *projectConfig, pin repoPin) (string, string) {
	input := identityInput{
		Version:      identityVersion,
		Commit:       pin.Commit,
		Dirty:        pin.Dirty,
		GrailProject: *project.GrailProject,
		Channel:      *project.Channel,
		Check:        project.Build.Check,
		Build:        project.Build.Build,
		Env:          project.Build.Env,
		Platforms:    project.Build.Platforms,
	}
	for _, artifact := range project.Build.Artifacts {
		input.Artifacts = append(input.Artifacts, identityArtifact{
			Resource: *artifact.Resource, Path: *artifact.Path, Platform: *artifact.Platform,
		})
	}
	identity := buildIdentity(input)
	return identity, identityVersionName(pin.Commit, identity, pin.Dirty)
}

// buildIdentity 计算构建身份。输入先规范化（平台、产物按内容排序），再对
// 规范 JSON 取摘要：结构体按字段序、map 按键序序列化，结果确定。
func buildIdentity(input identityInput) string {
	input.Version = identityVersion
	input.Check = append([]string{}, input.Check...)
	input.Build = append([]string{}, input.Build...)
	input.Platforms = append([]string{}, input.Platforms...)
	sort.Strings(input.Platforms)
	input.Artifacts = append([]identityArtifact{}, input.Artifacts...)
	sort.Slice(input.Artifacts, func(i, j int) bool {
		left, right := input.Artifacts[i], input.Artifacts[j]
		if left.Platform != right.Platform {
			return left.Platform < right.Platform
		}
		if left.Resource != right.Resource {
			return left.Resource < right.Resource
		}
		return left.Path < right.Path
	})
	if input.Env == nil {
		input.Env = map[string]string{}
	}
	raw, err := json.Marshal(input)
	if err != nil {
		// identityInput 只含可序列化的基本类型，序列化不会失败。
		panic(fmt.Sprintf("marshal identity input: %v", err))
	}
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}

// identityVersionName 把身份映射为确定性版本号：同一身份重复运行得到同一
// 版本号，原站据此判定"同一构建已发布"。版本号是不透明标识符。
func identityVersionName(commit, identity string, dirty bool) string {
	name := fmt.Sprintf("ci-%s-%s", shortHash(commit, 12), identity[:12])
	if dirty {
		name += "-dirty"
	}
	return name
}

// forcedVersionName 在强制重跑且身份版本号已被占用时生成新版本号。
func forcedVersionName(base string, now time.Time) string {
	return fmt.Sprintf("%s-f%s", base, now.UTC().Format("20060102T150405Z"))
}

func shortHash(value string, n int) string {
	if len(value) < n {
		return value
	}
	return value[:n]
}
