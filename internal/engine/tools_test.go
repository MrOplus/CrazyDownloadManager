package engine

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func sha(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func zipOf(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(body))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// fakeGitHub serves release assets the way github.com does: /latest/download
// redirects to the asset and /releases/latest redirects to the tag.
func fakeGitHub(t *testing.T, assets map[string][]byte, tag string) *httptest.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		switch {
		case strings.HasSuffix(p, "/releases/latest"):
			if tag == "" {
				http.Redirect(w, r, strings.TrimSuffix(p, "/latest"), http.StatusFound)
			} else {
				http.Redirect(w, r, strings.TrimSuffix(p, "latest")+"tag/"+tag, http.StatusFound)
			}
		case strings.Contains(p, "/releases/latest/download/"), strings.Contains(p, "/releases/download/"):
			http.Redirect(w, r, "/assets/"+path.Base(p), http.StatusFound)
		case strings.HasPrefix(p, "/assets/"):
			b, ok := assets[path.Base(p)]
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Write(b)
		default: // release and tag pages
			w.WriteHeader(http.StatusOK)
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestInstallYtDlpChecksOK(t *testing.T) {
	bin := []byte("#!/bin/sh\necho 2026.11.23\n")
	srv := fakeGitHub(t, map[string][]byte{
		"yt-dlp_macos": bin,
		"SHA2-256SUMS": []byte(fmt.Sprintf("%s  yt-dlp\n%s  yt-dlp_macos\n", sha([]byte("other")), sha(bin))),
	}, "")
	dir := t.TempDir()
	var stages []string
	in := &ToolInstaller{Client: srv.Client(), Dir: dir, Sources: ToolSources{GitHub: srv.URL},
		Progress: func(p ToolProgress) { stages = append(stages, p.Stage) }, goos: "darwin", goarch: "arm64"}
	p, err := in.Install(context.Background(), "yt-dlp")
	if err != nil {
		t.Fatal(err)
	}
	if p != filepath.Join(dir, "yt-dlp") {
		t.Fatalf("installed at %s", p)
	}
	got, _ := os.ReadFile(p)
	if !bytes.Equal(got, bin) {
		t.Fatal("content differs")
	}
	if fi, _ := os.Stat(p); runtime.GOOS != "windows" && fi.Mode()&0o111 == 0 {
		t.Fatal("not executable")
	}
	if stages[len(stages)-1] != "done" {
		t.Fatalf("stages %v", stages)
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 1 {
		t.Fatalf("leftover files: %v", ents)
	}
}

func TestInstallRejectsBadChecksum(t *testing.T) {
	srv := fakeGitHub(t, map[string][]byte{
		"yt-dlp.exe":   []byte("tampered"),
		"SHA2-256SUMS": []byte(sha([]byte("genuine")) + "  yt-dlp.exe\n"),
	}, "")
	dir := t.TempDir()
	in := &ToolInstaller{Client: srv.Client(), Dir: dir, Sources: ToolSources{GitHub: srv.URL}, goos: "windows", goarch: "amd64"}
	if _, err := in.Install(context.Background(), "yt-dlp"); err == nil || !strings.Contains(err.Error(), "corrupt") {
		t.Fatalf("want checksum error, got %v", err)
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Fatalf("something was installed: %v", ents)
	}
}

func TestInstallFFmpegFromZip(t *testing.T) {
	z := zipOf(t, map[string]string{
		"ffmpeg-master/bin/ffmpeg.exe":  "FF",
		"ffmpeg-master/bin/ffprobe.exe": "FP",
		"ffmpeg-master/bin/ffplay.exe":  "PL",
		"../../evil/ffmpeg.exe.txt":     "x",
	})
	srv := fakeGitHub(t, map[string][]byte{
		"ffmpeg-master-latest-win64-gpl.zip": z,
		"checksums.sha256":                   []byte(sha(z) + "  ffmpeg-master-latest-win64-gpl.zip\n"),
	}, "")
	dir := t.TempDir()
	in := &ToolInstaller{Client: srv.Client(), Dir: dir, Sources: ToolSources{GitHub: srv.URL}, goos: "windows", goarch: "amd64"}
	if _, err := in.Install(context.Background(), "ffmpeg"); err != nil {
		t.Fatal(err)
	}
	ents, _ := os.ReadDir(dir)
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	if strings.Join(names, ",") != "ffmpeg.exe,ffprobe.exe" {
		t.Fatalf("installed %v", names)
	}
}

func TestInstallDenoWithPowerShellChecksum(t *testing.T) {
	z := zipOf(t, map[string]string{"deno.exe": "DENO"})
	ps := "\r\nAlgorithm : SHA256\r\nHash      : " + strings.ToUpper(sha(z)) + "\r\nPath      : D:\\a\\deno\\deno-x86_64-pc-windows-msvc.zip\r\n"
	srv := fakeGitHub(t, map[string][]byte{
		"deno-x86_64-pc-windows-msvc.zip":           z,
		"deno-x86_64-pc-windows-msvc.zip.sha256sum": []byte(ps),
	}, "")
	in := &ToolInstaller{Client: srv.Client(), Dir: t.TempDir(), Sources: ToolSources{GitHub: srv.URL}, goos: "windows", goarch: "amd64"}
	if _, err := in.Install(context.Background(), "deno"); err != nil {
		t.Fatal(err)
	}
}

func TestParseChecksum(t *testing.T) {
	h1, h2 := sha([]byte("1")), sha([]byte("2"))
	cases := []struct {
		body, file, want string
	}{
		{h1 + "  a.zip\n" + h2 + "  b.zip\n", "b.zip", h2},
		{h1 + " *a.zip\n", "a.zip", h1},
		{h1 + "  ffmpeg.zip\n", "ffmpeg.zip", h1},
		{h1 + "  other.zip\n", "a.zip", ""}, // single hash for a different file
		{h1 + "  a.zip\n" + h2 + "  b.zip\n", "c.zip", ""},
	}
	for _, c := range cases {
		got, _ := parseChecksum(c.body, c.file)
		if got != c.want {
			t.Errorf("parseChecksum(%q, %q) = %q, want %q", c.body, c.file, got, c.want)
		}
	}
}

func TestLatestRelease(t *testing.T) {
	srv := fakeGitHub(t, nil, "v1.2.3")
	tag, err := LatestRelease(context.Background(), srv.Client(), srv.URL, "o/r")
	if err != nil || tag != "v1.2.3" {
		t.Fatalf("got %q, %v", tag, err)
	}
	none := fakeGitHub(t, nil, "")
	tag, err = LatestRelease(context.Background(), none.Client(), none.URL, "o/r")
	if err != nil || tag != "" {
		t.Fatalf("no release: got %q, %v", tag, err)
	}
}

func TestNewerVersion(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"0.1.0", "v0.1.1", true},
		{"0.1.0", "v0.10.0", true},
		{"0.9.0", "0.10.0", true},
		{"0.2.0", "v0.1.9", false},
		{"0.1.0", "v0.1.0", false},
		{"0.1.0", "", false},
		{"0.1.0", "nightly", false},
		{"1.0.0", "v1.0.1-beta", true},
	}
	for _, c := range cases {
		if got := NewerVersion(c.a, c.b); got != c.want {
			t.Errorf("NewerVersion(%q, %q) = %v", c.a, c.b, got)
		}
	}
}

func TestFindToolPrefersManagedCopy(t *testing.T) {
	dir := t.TempDir()
	name := "cdm-fake-tool"
	p := filepath.Join(dir, exeName(name))
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	SetToolDir(dir)
	t.Cleanup(func() { SetToolDir("") })
	if got := FindTool("", name); got != p {
		t.Fatalf("FindTool = %q, want %q", got, p)
	}
	// An explicitly configured path still wins.
	other := filepath.Join(t.TempDir(), exeName(name))
	os.WriteFile(other, []byte("#!/bin/sh\n"), 0o755)
	if got := FindTool(other, name); got != other {
		t.Fatalf("configured path ignored: %q", got)
	}
}
