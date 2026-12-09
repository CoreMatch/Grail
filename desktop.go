//go:build desktop

package main

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/wailsapp/wails/v2"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"
	"github.com/wailsapp/wails/v2/pkg/runtime"
)

//go:embed desktop
var desktopAssets embed.FS

type DesktopApp struct {
	ctx context.Context
	mu  sync.Mutex
}

type selectedArtifact struct {
	Path string `json:"path"`
	Name string `json:"name"`
	Size int64  `json:"size"`
}

type publishResult struct {
	Message string        `json:"message"`
	Skipped bool          `json:"skipped"`
	Verify  *verifyReport `json:"verify,omitempty"`
}

func (a *DesktopApp) SelectArtifacts() ([]selectedArtifact, error) {
	paths, err := runtime.OpenMultipleFilesDialog(a.ctx, runtime.OpenDialogOptions{Title: "选择要发布的产物"})
	if err != nil {
		return nil, err
	}
	artifacts := make([]selectedArtifact, 0, len(paths))
	for _, path := range paths {
		artifact, err := describeArtifact(path)
		if err != nil {
			return nil, err
		}
		artifacts = append(artifacts, artifact)
	}
	return artifacts, nil
}

// AddArtifact 按路径登记一个产物，供手动输入路径时使用。
func (a *DesktopApp) AddArtifact(path string) (selectedArtifact, error) {
	return describeArtifact(path)
}

func describeArtifact(path string) (selectedArtifact, error) {
	info, err := os.Stat(path)
	if err != nil {
		return selectedArtifact{}, err
	}
	if info.IsDir() {
		return selectedArtifact{}, fmt.Errorf("%s 是目录，请选择单个文件", path)
	}
	return selectedArtifact{Path: path, Name: filepath.Base(path), Size: info.Size()}, nil
}

func (a *DesktopApp) InspectLatest(baseURL, project, channel, readToken string) (*latestInfo, error) {
	if project == "" || channel == "" {
		return nil, fmt.Errorf("先填写项目和渠道")
	}
	if readToken == "" {
		readToken = os.Getenv("GRAIL_READ_TOKEN")
	}
	if readToken == "" {
		readToken = os.Getenv("GRAIL_PUBLISH_TOKEN")
	}
	return inspectLatest(a.ctx, baseURL, project, channel, readToken, nil)
}

// DetectCommit 读取目录所属仓库的 HEAD 提交，用于填写构建来源。
func (a *DesktopApp) DetectCommit(dir string) (string, error) {
	if dir == "" {
		return "", fmt.Errorf("先选择产物，或手动填写 Commit")
	}
	return gitCommit(a.ctx, dir)
}

func (a *DesktopApp) EquivalentCommand(input publishInput) string {
	return equivalentCommand(input)
}

func (a *DesktopApp) Publish(input publishInput, publishToken, readToken string, verify bool) (publishResult, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if publishToken == "" {
		publishToken = os.Getenv("GRAIL_PUBLISH_TOKEN")
	}
	if readToken == "" {
		readToken = os.Getenv("GRAIL_READ_TOKEN")
	}
	progress := func(stage string) { runtime.EventsEmit(a.ctx, "grail:progress", stage) }
	message, err := publishWith(a.ctx, input, publishToken, readToken, nil, progress)
	if err != nil {
		return publishResult{}, err
	}
	result := publishResult{Message: message, Skipped: strings.HasPrefix(message, "Skipped ")}
	if !verify || result.Skipped {
		return result, nil
	}
	token := readToken
	if token == "" {
		token = publishToken
	}
	report := verifyRelease(a.ctx, input.BaseURL, input.Project, input.Channel, input.Version, token, nil, progress)
	result.Verify = &report
	return result, nil
}

func main() {
	assets, err := fs.Sub(desktopAssets, "desktop")
	if err != nil {
		log.Fatal(err)
	}
	app := &DesktopApp{}
	if err := wails.Run(&options.App{
		Title: "Grail",
		Width: 900, Height: 860,
		MinWidth: 540, MinHeight: 480,
		BackgroundColour: options.NewRGB(244, 246, 242),
		AssetServer:      &assetserver.Options{Assets: assets},
		OnStartup:        func(ctx context.Context) { app.ctx = ctx },
		Bind:             []interface{}{app},
	}); err != nil {
		log.Fatal(err)
	}
}
