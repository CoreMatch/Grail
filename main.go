package main

import (
	"context"
	"crypto/sha256"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"Grail/internal/client"
	"Grail/internal/model"
)

type resourceFlags []string

func (r *resourceFlags) String() string { return strings.Join(*r, ", ") }
func (r *resourceFlags) Set(value string) error {
	*r = append(*r, value)
	return nil
}

func run(ctx context.Context, args []string, transport http.RoundTripper) error {
	// grail ci 子命令：交付配置驱动的检查、构建、发布与交付版本提交。
	// grail login：一次性录入并持久化凭据到本地凭据库。
	// 其余参数仍是原有的标志位发布方式，行为不变。
	if len(args) > 0 && args[0] == "ci" {
		return runCI(ctx, args[1:], transport, os.Stdout)
	}
	if len(args) > 0 && args[0] == "login" {
		return runLogin(ctx, args[1:], transport, os.Stdout)
	}
	flags := flag.NewFlagSet("grail", flag.ContinueOnError)
	base := flags.String("base-url", "", "Cupbearer distribution origin")
	project := flags.String("project", "", "project name")
	channel := flags.String("channel", "", "release channel")
	version := flags.String("version", "", "version")
	builder := flags.String("builder", "", "build provenance: builder identifier")
	commit := flags.String("commit", "", "build provenance: source commit")
	derivedChannel := flags.String("derived-channel", "", "provenance: source release channel")
	derivedVersion := flags.String("derived-version", "", "provenance: source release version")
	derivedNote := flags.String("derived-note", "", "provenance: summary of changes")
	sameContent := flags.Bool("same-content", false, "declare bytes identical to the source release")
	force := flags.Bool("force", false, "publish even if the channel's latest version was built from the same commit")
	var resources resourceFlags
	flags.Var(&resources, "resource", "name:platform:path (repeatable)")
	if err := flags.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected positional arguments")
	}
	input := publishInput{
		BaseURL: *base, Project: *project, Channel: *channel, Version: *version,
		Builder: *builder, Commit: *commit, Force: *force,
		DerivedChannel: *derivedChannel, DerivedVersion: *derivedVersion,
		DerivedNote: *derivedNote, SameContent: *sameContent,
	}
	for _, resource := range resources {
		parts := strings.SplitN(resource, ":", 3)
		if len(parts) != 3 {
			return fmt.Errorf("invalid --resource %q, expected name:platform:path", resource)
		}
		input.Resources = append(input.Resources, localResource{parts[0], parts[1], parts[2]})
	}
	// 令牌：显式 env 优先，其次本地凭据库（grail login），都没有则维持原报错路径。
	result, err := publish(ctx, input, peekCredential(credPublish), peekCredential(credRead), transport)
	if err != nil {
		return err
	}
	fmt.Println(result)
	return nil
}

type localResource struct {
	Name     string `json:"name"`
	Platform string `json:"platform"`
	Path     string `json:"path"`
}

type publishInput struct {
	BaseURL        string          `json:"baseURL"`
	Project        string          `json:"project"`
	Channel        string          `json:"channel"`
	Version        string          `json:"version"`
	Resources      []localResource `json:"resources"`
	Builder        string          `json:"builder"`
	Commit         string          `json:"commit"`
	Force          bool            `json:"force"`
	DerivedChannel string          `json:"derivedChannel"`
	DerivedVersion string          `json:"derivedVersion"`
	DerivedNote    string          `json:"derivedNote"`
	SameContent    bool            `json:"sameContent"`
}

func validOrigin(rawURL string) bool {
	endpoint, err := url.Parse(rawURL)
	return err == nil && endpoint.Host != "" && (endpoint.Scheme == "https" || endpoint.Scheme == "http") &&
		endpoint.User == nil && endpoint.RawQuery == "" && endpoint.Fragment == ""
}

func publish(ctx context.Context, input publishInput, token, readToken string, transport http.RoundTripper) (string, error) {
	return publishWith(ctx, input, token, readToken, transport, nil)
}

func publishWith(ctx context.Context, input publishInput, token, readToken string, transport http.RoundTripper, progress func(string)) (string, error) {
	if !validOrigin(input.BaseURL) {
		return "", fmt.Errorf("--base-url must be an HTTP(S) origin URL")
	}
	if token == "" || input.Project == "" || input.Channel == "" || input.Version == "" || len(input.Resources) == 0 {
		return "", fmt.Errorf("set GRAIL_PUBLISH_TOKEN and supply --project, --channel, --version and at least one --resource")
	}
	if (input.DerivedChannel == "") != (input.DerivedVersion == "") || ((input.DerivedNote != "" || input.SameContent) && input.DerivedVersion == "") {
		return "", fmt.Errorf("derived provenance requires both --derived-channel and --derived-version")
	}
	for _, resource := range input.Resources {
		if resource.Name == "" || resource.Platform == "" || resource.Path == "" {
			return "", fmt.Errorf("each resource requires a name, platform, and file path")
		}
	}
	cl := client.New(input.BaseURL).WithBearer(token)
	cl.HTTP.Transport = transport
	// commit 去重：渠道 latest 已由同一 commit 构建时静默跳过（--force 覆盖）。
	// 读取凭据用 GRAIL_READ_TOKEN，缺省回退到发布 token；查询失败显式报错。
	if !input.Force && input.Commit != "" {
		if readToken == "" {
			readToken = token
		}
		rc := client.New(input.BaseURL).WithBearer(readToken)
		rc.HTTP.Transport = transport
		if progress != nil {
			progress(fmt.Sprintf("查询 %s/%s 的 latest", input.Project, input.Channel))
		}
		latest, err := rc.ResolveLatest(ctx, input.Project, input.Channel)
		if err != nil {
			return "", fmt.Errorf("resolve latest for commit dedup: %w", err)
		}
		if latest != nil && latest.Provenance.Commit == input.Commit {
			return fmt.Sprintf("Skipped %s/%s: latest %s already built from commit %s (use --force to publish anyway)",
				input.Project, input.Channel, latest.Version, input.Commit), nil
		}
	}
	req := model.PublishRequest{
		Version: input.Version,
		Provenance: model.Provenance{
			Builder: input.Builder, Commit: input.Commit, BuiltAt: time.Now().UTC().Format(time.RFC3339),
			SameContent: input.SameContent,
		},
	}
	if input.DerivedVersion != "" {
		req.Provenance.DerivedFrom = &model.DerivedFrom{
			Channel: input.DerivedChannel, Version: input.DerivedVersion, Note: input.DerivedNote,
		}
	}
	for _, resource := range input.Resources {
		if progress != nil {
			progress(fmt.Sprintf("上传 %s（%s）", resource.Name, resource.Platform))
		}
		item, err := upload(ctx, cl, resource.Name, resource.Platform, resource.Path)
		if err != nil {
			return "", fmt.Errorf("upload %s: %w", resource.Path, err)
		}
		req.Resources = append(req.Resources, item)
	}
	if progress != nil {
		progress(fmt.Sprintf("请求签发 %s/%s/%s", input.Project, input.Channel, input.Version))
	}
	version, err := publishVersion(ctx, cl, input.Project, input.Channel, req)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Published %s/%s/%s", input.Project, input.Channel, version), nil
}

// publishVersion 请求原站签发版本，并确认返回的是带签名的目标版本。
// 标志位发布与 grail ci 共用这条路径。
func publishVersion(ctx context.Context, cl *client.Client, project, channel string, req model.PublishRequest) (string, error) {
	path := fmt.Sprintf("/v1/projects/%s/channels/%s/versions", url.PathEscape(project), url.PathEscape(channel))
	var published struct {
		Project   string          `json:"project"`
		Channel   string          `json:"channel"`
		Version   string          `json:"version"`
		Signature model.Signature `json:"signature"`
	}
	if err := cl.PostJSON(ctx, path, req, &published); err != nil {
		return "", fmt.Errorf("publish version: %w", err)
	}
	if published.Project != project || published.Channel != channel || published.Version != req.Version ||
		published.Signature.Alg != "ed25519" || published.Signature.KeyID == "" || published.Signature.Value == "" {
		return "", fmt.Errorf("Cupbearer did not confirm the signed release")
	}
	return published.Version, nil
}

func upload(ctx context.Context, cl *client.Client, name, platform, path string) (model.PublishResource, error) {
	file, err := os.Open(path)
	if err != nil {
		return model.PublishResource{}, err
	}
	defer file.Close()
	hash := sha256.New()
	size, err := io.Copy(hash, file)
	if err != nil {
		return model.PublishResource{}, err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return model.PublishResource{}, err
	}
	digest := fmt.Sprintf("sha256:%x", hash.Sum(nil))
	if err := cl.UploadBlob(ctx, digest, file); err != nil {
		return model.PublishResource{}, err
	}
	return model.PublishResource{Name: name, Platform: platform, Digest: digest, Size: size}, nil
}
