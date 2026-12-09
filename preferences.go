//go:build desktop

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

type desktopPreferences struct {
	BaseURL         string `json:"baseURL"`
	Project         string `json:"project"`
	Channel         string `json:"channel"`
	DefaultPlatform string `json:"defaultPlatform"`
	Builder         string `json:"builder"`
	Verify          *bool  `json:"verify,omitempty"`
}

func preferencesPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("locate Grail configuration directory: %w", err)
	}
	return filepath.Join(dir, "grail", "preferences.json"), nil
}

func (a *DesktopApp) LoadPreferences() (desktopPreferences, error) {
	var prefs desktopPreferences
	path, err := preferencesPath()
	if err != nil {
		return prefs, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return prefs, nil
	}
	if err != nil {
		return prefs, fmt.Errorf("read Grail preferences: %w", err)
	}
	if err := json.Unmarshal(data, &prefs); err != nil {
		return prefs, fmt.Errorf("decode Grail preferences: %w", err)
	}
	return prefs, nil
}

func (a *DesktopApp) SavePreferences(prefs desktopPreferences) error {
	if prefs.BaseURL != "" && !validOrigin(prefs.BaseURL) {
		return fmt.Errorf("Cupbearer 原站须为 HTTP(S) URL，且不能包含凭据、查询参数或片段")
	}
	path, err := preferencesPath()
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, "preferences-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())

	writeErr := json.NewEncoder(file).Encode(prefs)
	closeErr := file.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}
