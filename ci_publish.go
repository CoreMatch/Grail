package main

import (
	"context"
	"fmt"
	"io"
	"time"

	"Grail/internal/client"
	"Grail/internal/model"
)

// ciBuilder 写进构建来源的构建器标识。
const ciBuilder = "grail-ci"

// artifactRef 是交付清单可引用的一个已签发产物。
type artifactRef struct {
	Project  string
	Channel  string
	Version  string
	Platform string
	Resource string
	Digest   string
	Size     int64
}

// lookupIdentity 查询身份版本是否已发布：nil 表示远端没有这个版本（无变更），
// 远端故障返回错误——绝不把故障当成无变更。
func lookupIdentity(ctx context.Context, cl *client.Client, project, channel, version string) (*model.ResolveResponse, error) {
	resolved, err := cl.LookupVersion(ctx, project, channel, version)
	if err != nil {
		return nil, fmt.Errorf("query published build identity %s/%s/%s: %w", project, channel, version, err)
	}
	return resolved, nil
}

// reusableArtifacts 校验已发布版本能否覆盖全部声明产物，返回交付可引用的产物。
// 被 yank、处于宽限期或缺资源的版本不可复用，显式报错。
func reusableArtifacts(resolved *model.ResolveResponse, project, channel string, declared []artifactConfig) ([]artifactRef, error) {
	if resolved.Yanked || resolved.Grace != nil {
		return nil, fmt.Errorf("%s/%s/%s is not selectable (yanked or in grace); pass --force to publish a new version",
			project, channel, resolved.Version)
	}
	published := map[string]model.Resource{}
	for _, resource := range resolved.Resources {
		published[resource.Name+"/"+resource.Platform] = resource
	}
	refs := make([]artifactRef, 0, len(declared))
	for _, artifact := range declared {
		resource, ok := published[*artifact.Resource+"/"+*artifact.Platform]
		if !ok || resource.Digest == "" {
			return nil, fmt.Errorf("%s/%s/%s does not publish %s on %s",
				project, channel, resolved.Version, *artifact.Resource, *artifact.Platform)
		}
		refs = append(refs, artifactRef{
			Project: project, Channel: channel, Version: resolved.Version,
			Platform: resource.Platform, Resource: resource.Name, Digest: resource.Digest, Size: resource.Size,
		})
	}
	return refs, nil
}

// publishProject 上传全部产物并请求原站签发版本，随后回读签名清单取真实摘要：
// 交付引用的每个产物都必须确认已发布，且与本地构建的摘要、大小逐项一致。
// 回读走读凭据（resolve 端点要求 dist read），上传与签发走发布凭据。
func publishProject(ctx context.Context, cl, readCl *client.Client, project, channel, version, commit string, artifacts []builtArtifact, out io.Writer) ([]artifactRef, error) {
	req := model.PublishRequest{
		Version: version,
		Provenance: model.Provenance{
			Builder: ciBuilder, Commit: commit, BuiltAt: time.Now().UTC().Format(time.RFC3339),
		},
	}
	for _, artifact := range artifacts {
		progressf(out, "  upload %s (%s) %s\n", artifact.Resource, artifact.Platform, artifact.Digest)
		item, err := upload(ctx, cl, artifact.Resource, artifact.Platform, artifact.Path)
		if err != nil {
			return nil, fmt.Errorf("upload %s: %w", artifact.Path, err)
		}
		if item.Digest != artifact.Digest || item.Size != artifact.Size {
			return nil, fmt.Errorf("artifact %s changed while uploading", artifact.Path)
		}
		req.Resources = append(req.Resources, item)
	}
	progressf(out, "  publish %s/%s/%s\n", project, channel, version)
	if _, err := publishVersion(ctx, cl, project, channel, req); err != nil {
		return nil, err
	}
	resolved, err := readCl.LookupVersion(ctx, project, channel, version)
	if err != nil {
		return nil, fmt.Errorf("read back %s/%s/%s: %w", project, channel, version, err)
	}
	if resolved == nil {
		return nil, fmt.Errorf("published version %s/%s/%s cannot be read back", project, channel, version)
	}
	refs, err := reusableArtifacts(resolved, project, channel, declaredFrom(artifacts))
	if err != nil {
		return nil, err
	}
	return refs, verifyPublished(artifacts, refs, project, channel, version)
}

// verifyPublished 逐项比对本地构建产物与原站回读的已签发产物：交付清单引用的
// 必须就是刚构建的这份东西，摘要或大小不符（漏发、被改写、指到旧资源）一律失败。
func verifyPublished(artifacts []builtArtifact, refs []artifactRef, project, channel, version string) error {
	local := make(map[string]builtArtifact, len(artifacts))
	for _, artifact := range artifacts {
		local[artifact.Resource+"/"+artifact.Platform] = artifact
	}
	for _, ref := range refs {
		built, ok := local[ref.Resource+"/"+ref.Platform]
		if !ok {
			return fmt.Errorf("published version %s/%s/%s references %s on %s which was not built",
				project, channel, version, ref.Resource, ref.Platform)
		}
		if ref.Digest != built.Digest || ref.Size != built.Size {
			return fmt.Errorf("published artifact %s on %s differs from the local build: origin %s (%d bytes), local %s (%d bytes)",
				ref.Resource, ref.Platform, ref.Digest, ref.Size, built.Digest, built.Size)
		}
	}
	return nil
}

// declaredFrom 把刚构建的产物还原为声明形态，供发布后回读校验。
func declaredFrom(artifacts []builtArtifact) []artifactConfig {
	declared := make([]artifactConfig, 0, len(artifacts))
	for _, artifact := range artifacts {
		resource, platform, path := artifact.Resource, artifact.Platform, artifact.Path
		declared = append(declared, artifactConfig{Resource: &resource, Platform: &platform, Path: &path})
	}
	return declared
}
