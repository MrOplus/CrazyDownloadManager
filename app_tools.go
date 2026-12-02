package main

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"crazydownloadmanager/internal/config"
	"crazydownloadmanager/internal/engine"
)

// Repo is where releases are published; the update check looks here.
const Repo = "MrOplus/CrazyDownloadManager"

func (a *App) toolInstaller() *engine.ToolInstaller {
	return &engine.ToolInstaller{
		Client:   engine.NewHTTPClient(a.settings.Get()),
		Dir:      engine.ToolDir(),
		Sources:  engine.DefaultToolSources,
		Progress: func(p engine.ToolProgress) { a.emit("tools:progress", p) },
	}
}

// InstallTool downloads ffmpeg, yt-dlp or deno into the app's tools folder
// (checksum-verified) and returns where it was installed. Progress arrives
// as "tools:progress" events.
func (a *App) InstallTool(name string) (string, error) {
	return a.toolInstaller().Install(a.ctx, name)
}

// UpdateInfo describes the newest published release.
type UpdateInfo struct {
	Current   string `json:"current"`
	Latest    string `json:"latest"`
	Available bool   `json:"available"`
	URL       string `json:"url"`
}

// CheckForUpdate asks GitHub for the latest release.
func (a *App) CheckForUpdate() (UpdateInfo, error) {
	ctx, cancel := context.WithTimeout(a.ctx, 30*time.Second)
	defer cancel()
	tag, err := engine.LatestRelease(ctx, engine.NewHTTPClient(a.settings.Get()), engine.DefaultToolSources.GitHub, Repo)
	u := UpdateInfo{Current: Version, Latest: tag, URL: "https://github.com/" + Repo + "/releases/latest"}
	if err != nil {
		return u, err
	}
	u.Available = engine.NewerVersion(Version, tag)
	return u, nil
}

// backgroundChecks runs shortly after startup: the app update check, then
// an hourly look at whether the app-managed yt-dlp is due its daily update
// (the app can stay open in the tray for days).
func (a *App) backgroundChecks(ctx context.Context) {
	select {
	case <-ctx.Done():
		return
	case <-time.After(15 * time.Second):
	}
	if a.settings.Get().CheckUpdates {
		if u, err := a.CheckForUpdate(); err == nil && u.Available {
			a.emit("update:available", u)
		}
	}
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		a.maybeUpdateYtDlp(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (a *App) maybeUpdateYtDlp(ctx context.Context) {
	if !a.settings.Get().AutoUpdateYtDlp || engine.ManagedTool("yt-dlp") == "" {
		return
	}
	stamp := filepath.Join(engine.ToolDir(), ".yt-dlp-checked")
	if fi, err := os.Stat(stamp); err == nil && time.Since(fi.ModTime()) < 24*time.Hour {
		return
	}
	in := a.toolInstaller()
	in.Progress = nil // quiet: this runs in the background
	if v, err := in.UpdateManagedYtDlp(ctx); err == nil {
		_ = os.WriteFile(stamp, nil, 0o644)
		if v != "" {
			a.emit("tools:updated", map[string]string{"tool": "yt-dlp", "version": v})
		}
	}
}

func toolsDir() string { return filepath.Join(config.Dir(), "tools") }
