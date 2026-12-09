//go:build desktop

package main

import (
	"context"
	"embed"
	"io/fs"
	"log"
	"os"
	"path/filepath"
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
}

func (a *DesktopApp) SelectArtifacts() ([]selectedArtifact, error) {
	paths, err := runtime.OpenMultipleFilesDialog(a.ctx, runtime.OpenDialogOptions{Title: "选择要发布的产物"})
	if err != nil {
		return nil, err
	}
	artifacts := make([]selectedArtifact, 0, len(paths))
	for _, path := range paths {
		artifacts = append(artifacts, selectedArtifact{Path: path, Name: filepath.Base(path)})
	}
	return artifacts, nil
}

func (a *DesktopApp) Publish(input publishInput, publishToken, readToken string) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if publishToken == "" {
		publishToken = os.Getenv("GRAIL_PUBLISH_TOKEN")
	}
	if readToken == "" {
		readToken = os.Getenv("GRAIL_READ_TOKEN")
	}
	return publish(a.ctx, input, publishToken, readToken, nil)
}

func main() {
	assets, err := fs.Sub(desktopAssets, "desktop")
	if err != nil {
		log.Fatal(err)
	}
	app := &DesktopApp{}
	if err := wails.Run(&options.App{
		Title: "Grail",
		Width: 900, Height: 790,
		MinWidth: 540, MinHeight: 480,
		BackgroundColour: options.NewRGB(244, 246, 242),
		AssetServer:      &assetserver.Options{Assets: assets},
		OnStartup:        func(ctx context.Context) { app.ctx = ctx },
		Bind:             []interface{}{app},
	}); err != nil {
		log.Fatal(err)
	}
}
