package engine

import (
	"archive/zip"
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

// The app can download ffmpeg, yt-dlp and deno (the JavaScript runtime
// yt-dlp needs for YouTube) into its own tools folder. FindTool checks that
// folder right after a path set in Options, and only that copy is ever
// updated by the app; Homebrew/WinGet installs are left alone.

var (
	toolDirMu sync.RWMutex
	toolDir   string
)

// SetToolDir sets the folder for app-managed tools (config dir/tools).
func SetToolDir(dir string) {
	toolDirMu.Lock()
	toolDir = dir
	toolDirMu.Unlock()
}

// ToolDir returns the folder for app-managed tools.
func ToolDir() string {
	toolDirMu.RLock()
	defer toolDirMu.RUnlock()
	return toolDir
}

// ManagedTool returns the path of the app-managed copy of name, or "".
func ManagedTool(name string) string {
	dir := ToolDir()
	if dir == "" {
		return ""
	}
	p := filepath.Join(dir, exeName(name))
	if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
		return p
	}
	return ""
}

func exeName(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

// ToolSources holds the base URLs downloads come from; tests point them at
// an httptest server.
type ToolSources struct {
	GitHub string // https://github.com
	Riedl  string // https://ffmpeg.martin-riedl.de (macOS ffmpeg builds)
}

var DefaultToolSources = ToolSources{GitHub: "https://github.com", Riedl: "https://ffmpeg.martin-riedl.de"}

// toolPart is one download: a file (or a zip of files) plus where to find
// its SHA-256.
type toolPart struct {
	url     string
	sums    string   // checksum file URL; "" = final download URL + sumsExt
	sumsExt string   // e.g. ".sha256"
	sumName string   // file name to look up in the checksum file
	members []string // zip: binaries to extract; nil = the download is the binary
	install string   // non-zip: name to install the download as
}

// InstallableTools lists the tools the app can download on this OS.
var InstallableTools = []string{"ffmpeg", "yt-dlp", "deno"}

func toolParts(src ToolSources, name, goos, goarch string) ([]toolPart, error) {
	gh := strings.TrimRight(src.GitHub, "/")
	switch name {
	case "yt-dlp":
		asset := map[string]string{"windows": "yt-dlp.exe", "darwin": "yt-dlp_macos"}[goos]
		if goos == "windows" && goarch == "arm64" {
			asset = "yt-dlp_arm64.exe"
		}
		if asset == "" {
			break
		}
		base := gh + "/yt-dlp/yt-dlp/releases/latest/download/"
		return []toolPart{{url: base + asset, sums: base + "SHA2-256SUMS", sumName: asset, install: name}}, nil
	case "ffmpeg":
		switch goos {
		case "windows":
			// yt-dlp's own static builds, patched for what yt-dlp needs.
			base := gh + "/yt-dlp/FFmpeg-Builds/releases/download/latest/"
			asset := "ffmpeg-master-latest-win64-gpl.zip"
			if goarch == "arm64" {
				asset = "ffmpeg-master-latest-winarm64-gpl.zip"
			}
			return []toolPart{{url: base + asset, sums: base + "checksums.sha256", sumName: asset,
				members: []string{"ffmpeg.exe", "ffprobe.exe"}}}, nil
		case "darwin":
			arch := map[string]string{"arm64": "arm64", "amd64": "amd64"}[goarch]
			if arch == "" {
				break
			}
			r := strings.TrimRight(src.Riedl, "/") + "/redirect/latest/macos/" + arch + "/release/"
			return []toolPart{
				{url: r + "ffmpeg.zip", sumsExt: ".sha256", sumName: "ffmpeg.zip", members: []string{"ffmpeg"}},
				{url: r + "ffprobe.zip", sumsExt: ".sha256", sumName: "ffprobe.zip", members: []string{"ffprobe"}},
			}, nil
		}
	case "deno":
		triple := map[string]string{
			"windows/amd64": "x86_64-pc-windows-msvc", "windows/arm64": "x86_64-pc-windows-msvc",
			"darwin/arm64": "aarch64-apple-darwin", "darwin/amd64": "x86_64-apple-darwin",
		}[goos+"/"+goarch]
		if triple == "" {
			break
		}
		asset := "deno-" + triple + ".zip"
		u := gh + "/denoland/deno/releases/latest/download/" + asset
		return []toolPart{{url: u, sums: u + ".sha256sum", sumName: asset, members: []string{exeNameFor("deno", goos)}}}, nil
	}
	return nil, fmt.Errorf("downloading %s isn't supported on %s/%s; install it yourself and set its path in Options", name, goos, goarch)
}

func exeNameFor(name, goos string) string {
	if goos == "windows" {
		return name + ".exe"
	}
	return name
}

// ToolProgress reports an install in progress.
type ToolProgress struct {
	Tool  string `json:"tool"`
	Stage string `json:"stage"` // downloading | verifying | installing | done | error
	Done  int64  `json:"done"`
	Total int64  `json:"total"`
	Error string `json:"error,omitempty"`
}

// ToolInstaller downloads tools into Dir.
type ToolInstaller struct {
	Client   *http.Client
	Dir      string
	Sources  ToolSources
	Progress func(ToolProgress)
	goos     string // for tests; default runtime.GOOS
	goarch   string
}

var installMu sync.Mutex // one install at a time; they share the folder

// Install downloads name, checks its SHA-256 against the publisher's
// checksum file, and only then puts it in Dir. It returns the installed path.
func (t *ToolInstaller) Install(ctx context.Context, name string) (string, error) {
	installMu.Lock()
	defer installMu.Unlock()
	goos, goarch := t.goos, t.goarch
	if goos == "" {
		goos, goarch = runtime.GOOS, runtime.GOARCH
	}
	parts, err := toolParts(t.Sources, name, goos, goarch)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(t.Dir, 0o755); err != nil {
		return "", fmt.Errorf("create %s: %w", t.Dir, err)
	}
	cleanupOld(t.Dir)
	var first string
	for _, p := range parts {
		installed, err := t.installPart(ctx, name, p, goos)
		if err != nil {
			t.report(ToolProgress{Tool: name, Stage: "error", Error: err.Error()})
			return "", err
		}
		if first == "" {
			first = installed
		}
	}
	t.report(ToolProgress{Tool: name, Stage: "done"})
	return first, nil
}

func (t *ToolInstaller) report(p ToolProgress) {
	if t.Progress != nil {
		t.Progress(p)
	}
}

func (t *ToolInstaller) installPart(ctx context.Context, name string, p toolPart, goos string) (string, error) {
	tmp, finalURL, sum, err := t.download(ctx, name, p.url)
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp)

	t.report(ToolProgress{Tool: name, Stage: "verifying"})
	sumsURL := p.sums
	if sumsURL == "" {
		sumsURL = finalURL + p.sumsExt
	}
	want, err := t.fetchChecksum(ctx, sumsURL, p.sumName)
	if err != nil {
		return "", fmt.Errorf("get the checksum for %s: %w", name, err)
	}
	if !strings.EqualFold(want, sum) {
		return "", fmt.Errorf("%s download is corrupt or was tampered with (SHA-256 %s, expected %s); nothing was installed", name, sum, want)
	}

	t.report(ToolProgress{Tool: name, Stage: "installing"})
	if p.members == nil {
		dst := filepath.Join(t.Dir, exeNameFor(p.install, goos))
		return dst, replaceFile(tmp, dst)
	}
	return t.extract(tmp, p.members)
}

// download saves url to a temp file in Dir and returns its path, the URL
// after redirects and the file's SHA-256.
func (t *ToolInstaller) download(ctx context.Context, name, url string) (string, string, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", "", "", err
	}
	resp, err := t.Client.Do(req)
	if err != nil {
		return "", "", "", fmt.Errorf("download %s: %w", name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", "", fmt.Errorf("download %s: %s from %s", name, resp.Status, resp.Request.URL.Host)
	}
	f, err := os.CreateTemp(t.Dir, ".download-*")
	if err != nil {
		return "", "", "", err
	}
	h := sha256.New()
	pr := &progressReader{r: resp.Body, total: resp.ContentLength, fn: func(done, total int64) {
		t.report(ToolProgress{Tool: name, Stage: "downloading", Done: done, Total: total})
	}}
	_, err = io.Copy(io.MultiWriter(f, h), pr)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(f.Name())
		return "", "", "", fmt.Errorf("download %s: %w", name, err)
	}
	return f.Name(), resp.Request.URL.String(), hex.EncodeToString(h.Sum(nil)), nil
}

type progressReader struct {
	r           io.Reader
	done, total int64
	last        time.Time
	fn          func(done, total int64)
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	p.done += int64(n)
	if now := time.Now(); now.Sub(p.last) > 200*time.Millisecond || err == io.EOF {
		p.last = now
		p.fn(p.done, p.total)
	}
	return n, err
}

var hexSum = regexp.MustCompile(`(?i)\b[0-9a-f]{64}\b`)

func (t *ToolInstaller) fetchChecksum(ctx context.Context, url, file string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := t.Client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s from %s", resp.Status, resp.Request.URL.Host)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	return parseChecksum(string(body), file)
}

// parseChecksum finds the SHA-256 for file in a checksum list. It accepts
// "hash  name" / "hash *name" lines and, for single-file checksums such as
// PowerShell's Get-FileHash output, a file holding exactly one hash.
func parseChecksum(body, file string) (string, error) {
	var all []string
	namesOther := false
	sc := bufio.NewScanner(strings.NewReader(body))
	for sc.Scan() {
		h := hexSum.FindString(sc.Text())
		if h == "" {
			continue
		}
		all = append(all, strings.ToLower(h))
		if fs := strings.Fields(sc.Text()); len(fs) >= 2 && strings.EqualFold(fs[0], h) {
			if strings.TrimPrefix(fs[1], "*") == file {
				return strings.ToLower(h), nil
			}
			namesOther = true
		}
	}
	if len(all) == 1 && !namesOther {
		return all[0], nil
	}
	return "", fmt.Errorf("no checksum for %s", file)
}

// extract copies the named binaries out of a zip into Dir. Entries are
// matched by base name only and written under Dir with that base name, so a
// crafted archive can't write anywhere else.
func (t *ToolInstaller) extract(zipPath string, members []string) (string, error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return "", fmt.Errorf("open archive: %w", err)
	}
	defer zr.Close()
	var first string
	for _, m := range members {
		var entry *zip.File
		for _, f := range zr.File {
			if !f.FileInfo().IsDir() && path.Base(strings.ReplaceAll(f.Name, `\`, "/")) == m {
				entry = f
				break
			}
		}
		if entry == nil {
			return "", fmt.Errorf("%s not found in the archive", m)
		}
		tmp, err := writeEntry(t.Dir, entry)
		if err != nil {
			return "", err
		}
		dst := filepath.Join(t.Dir, m)
		if err := replaceFile(tmp, dst); err != nil {
			os.Remove(tmp)
			return "", err
		}
		if first == "" {
			first = dst
		}
	}
	return first, nil
}

func writeEntry(dir string, f *zip.File) (string, error) {
	rc, err := f.Open()
	if err != nil {
		return "", err
	}
	defer rc.Close()
	out, err := os.CreateTemp(dir, ".extract-*")
	if err != nil {
		return "", err
	}
	_, err = io.Copy(out, io.LimitReader(rc, 1<<30))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(out.Name())
		return "", fmt.Errorf("extract %s: %w", f.Name, err)
	}
	return out.Name(), nil
}

// replaceFile makes src executable and moves it to dst. A running .exe on
// Windows can't be overwritten but can be renamed, so the old copy is moved
// aside first and deleted on a later install.
func replaceFile(src, dst string) error {
	if err := os.Chmod(src, 0o755); err != nil {
		return err
	}
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	old := dst + ".old"
	_ = os.Remove(old)
	if err := os.Rename(dst, old); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("replace %s: %w (close anything using it and try again)", filepath.Base(dst), err)
	}
	if err := os.Rename(src, dst); err != nil {
		_ = os.Rename(old, dst)
		return fmt.Errorf("install %s: %w", filepath.Base(dst), err)
	}
	return nil
}

// cleanupOld removes leftovers: copies moved aside by replaceFile and
// partial downloads from an interrupted install.
func cleanupOld(dir string) {
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		n := e.Name()
		if strings.HasSuffix(n, ".old") || strings.HasPrefix(n, ".download-") || strings.HasPrefix(n, ".extract-") {
			_ = os.Remove(filepath.Join(dir, n))
		}
	}
}

// LatestRelease returns the tag of a GitHub repo's latest release ("" if it
// has none yet), from where /releases/latest redirects.
func LatestRelease(ctx context.Context, client *http.Client, github, repo string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, strings.TrimRight(github, "/")+"/"+repo+"/releases/latest", nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s", resp.Status)
	}
	_, tag, ok := strings.Cut(resp.Request.URL.Path, "/releases/tag/")
	if !ok {
		return "", nil // no release published yet: GitHub redirects to /releases
	}
	return strings.Trim(tag, "/"), nil
}

// ToolVersion runs "<tool> --version" and returns the first line.
func ToolVersion(ctx context.Context, path string) string {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--version")
	hideWindow(cmd)
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	line, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	return strings.TrimSpace(line)
}

// UpdateManagedYtDlp re-downloads the app-managed yt-dlp when a newer
// release exists. It never touches a yt-dlp installed some other way.
// It returns the new version, or "" if nothing changed.
func (t *ToolInstaller) UpdateManagedYtDlp(ctx context.Context) (string, error) {
	cur := ManagedTool("yt-dlp")
	if cur == "" {
		return "", nil
	}
	latest, err := LatestRelease(ctx, t.Client, t.Sources.GitHub, "yt-dlp/yt-dlp")
	if err != nil || latest == "" {
		return "", err
	}
	if ToolVersion(ctx, cur) == latest {
		return "", nil
	}
	if _, err := t.Install(ctx, "yt-dlp"); err != nil {
		return "", err
	}
	return latest, nil
}

// NewerVersion reports whether semantic version b ("v1.2.3" or "1.2.3") is
// newer than a. Pre-release suffixes are ignored.
func NewerVersion(a, b string) bool {
	pa, pb := semver(a), semver(b)
	if pa == nil || pb == nil {
		return false
	}
	for i := 0; i < 3; i++ {
		if pb[i] != pa[i] {
			return pb[i] > pa[i]
		}
	}
	return false
}

func semver(v string) []int {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	v, _, _ = strings.Cut(v, "-")
	v, _, _ = strings.Cut(v, "+")
	fs := strings.Split(v, ".")
	if len(fs) != 3 {
		return nil
	}
	out := make([]int, 3)
	for i, f := range fs {
		n := 0
		if f == "" {
			return nil
		}
		for _, c := range f {
			if c < '0' || c > '9' {
				return nil
			}
			n = n*10 + int(c-'0')
		}
		out[i] = n
	}
	return out
}
