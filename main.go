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
	"os/signal"
	"strings"
	"syscall"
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

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], nil); err != nil {
		fmt.Fprintln(os.Stderr, "grail:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, transport http.RoundTripper) error {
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
	token := os.Getenv("GRAIL_PUBLISH_TOKEN")
	endpoint, err := url.Parse(*base)
	if err != nil || endpoint.Host == "" || (endpoint.Scheme != "https" && endpoint.Scheme != "http") ||
		endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" {
		return fmt.Errorf("--base-url must be an HTTP(S) origin URL")
	}
	if token == "" || *project == "" || *channel == "" || *version == "" || len(resources) == 0 || flags.NArg() != 0 {
		return fmt.Errorf("set GRAIL_PUBLISH_TOKEN and supply --project, --channel, --version and at least one --resource")
	}
	if (*derivedChannel == "") != (*derivedVersion == "") || ((*derivedNote != "" || *sameContent) && *derivedVersion == "") {
		return fmt.Errorf("derived provenance requires both --derived-channel and --derived-version")
	}
	cl := client.New(*base).WithBearer(token)
	cl.HTTP.Transport = transport
	// commit 去重：渠道 latest 已由同一 commit 构建时静默跳过（--force 覆盖）。
	// 读取凭据用 GRAIL_READ_TOKEN，缺省回退到发布 token；查询失败显式报错。
	if !*force && *commit != "" {
		readToken := os.Getenv("GRAIL_READ_TOKEN")
		if readToken == "" {
			readToken = token
		}
		rc := client.New(*base).WithBearer(readToken)
		rc.HTTP.Transport = transport
		latest, err := rc.ResolveLatest(ctx, *project, *channel)
		if err != nil {
			return fmt.Errorf("resolve latest for commit dedup: %w", err)
		}
		if latest != nil && latest.Provenance.Commit == *commit {
			fmt.Printf("Skipped %s/%s: latest %s already built from commit %s (use --force to publish anyway)\n",
				*project, *channel, latest.Version, *commit)
			return nil
		}
	}
	req := model.PublishRequest{
		Version: *version,
		Provenance: model.Provenance{
			Builder: *builder, Commit: *commit, BuiltAt: time.Now().UTC().Format(time.RFC3339),
			SameContent: *sameContent,
		},
	}
	if *derivedVersion != "" {
		req.Provenance.DerivedFrom = &model.DerivedFrom{
			Channel: *derivedChannel, Version: *derivedVersion, Note: *derivedNote,
		}
	}
	for _, resource := range resources {
		parts := strings.SplitN(resource, ":", 3)
		if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
			return fmt.Errorf("invalid --resource %q, expected name:platform:path", resource)
		}
		item, err := upload(ctx, cl, parts[0], parts[1], parts[2])
		if err != nil {
			return fmt.Errorf("upload %s: %w", parts[2], err)
		}
		req.Resources = append(req.Resources, item)
	}
	path := fmt.Sprintf("/v1/projects/%s/channels/%s/versions", url.PathEscape(*project), url.PathEscape(*channel))
	var published struct {
		Project   string          `json:"project"`
		Channel   string          `json:"channel"`
		Version   string          `json:"version"`
		Signature model.Signature `json:"signature"`
	}
	if err := cl.PostJSON(ctx, path, req, &published); err != nil {
		return fmt.Errorf("publish version: %w", err)
	}
	if published.Project != *project || published.Channel != *channel || published.Version != *version ||
		published.Signature.Alg != "ed25519" || published.Signature.KeyID == "" || published.Signature.Value == "" {
		return fmt.Errorf("Cupbearer did not confirm the signed release")
	}
	fmt.Printf("Published %s/%s/%s\n", *project, *channel, published.Version)
	return nil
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
