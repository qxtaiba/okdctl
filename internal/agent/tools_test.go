package agent

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/qxtaiba/okdctl/internal/executor"
)

const (
	toolsRelease = "4.22.0-okd-scos.10"
	okdPath      = "/okd-project/okd/releases/download/" + toolsRelease + "/"
	nmstatePath  = "/nmstate/nmstate/releases/download/" + nmstateVersion + "/"
)

func script(output string) []byte {
	return []byte("#!/bin/sh\necho '" + output + "'\n")
}

func tarGz(t *testing.T, name string, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(data))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func zipFile(t *testing.T, name string, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func serveFiles(t *testing.T, files map[string][]byte) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		body, ok := files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

type toolFixture struct {
	files    map[string][]byte
	install  string
	client   string
	nmstate  string
	sumsLine func(asset string, data []byte) string
}

func newToolFixture(t *testing.T) *toolFixture {
	t.Helper()
	f := &toolFixture{
		install: "openshift-install-mac-arm64-" + toolsRelease + ".tar.gz",
		client:  "openshift-client-mac-arm64-" + toolsRelease + ".tar.gz",
		nmstate: "nmstatectl-macos-aarch64.zip",
		sumsLine: func(asset string, data []byte) string {
			return sha256Hex(data) + "  " + asset + "\n"
		},
	}
	installTar := tarGz(t, "openshift-install", script("openshift-install "+toolsRelease))
	clientTar := tarGz(t, "oc", script("Client Version: "+toolsRelease))
	nmstateZip := zipFile(t, "nmstatectl", script("nmstatectl 2.2.55"))
	f.files = map[string][]byte{
		okdPath + f.install:     installTar,
		okdPath + f.client:      clientTar,
		nmstatePath + f.nmstate: nmstateZip,
	}
	saved := nmstateSums
	nmstateSums = map[string]string{f.nmstate: sha256Hex(nmstateZip)}
	t.Cleanup(func() { nmstateSums = saved })
	return f
}

func (f *toolFixture) withSums(install, client string) *toolFixture {
	f.files[okdPath+"sha256sum.txt"] = []byte(install + client)
	return f
}

func (f *toolFixture) goodSums() *toolFixture {
	return f.withSums(
		f.sumsLine(f.install, f.files[okdPath+f.install]),
		f.sumsLine(f.client, f.files[okdPath+f.client]),
	)
}

func newTools(t *testing.T, srvURL, goos string) *Tools {
	t.Helper()
	t.Setenv("PATH", t.TempDir())
	return &Tools{
		Dir:     filepath.Join(t.TempDir(), "bin"),
		Release: toolsRelease,
		GOOS:    goos,
		GOARCH:  "arm64",
		Ex:      executor.New(),
		github:  srvURL,
	}
}

func collect(lines *[]string) func(string) {
	return func(s string) { *lines = append(*lines, s) }
}

func runTool(t *testing.T, ex *executor.Executor, path string, args ...string) string {
	t.Helper()
	res, err := ex.Run(context.Background(), path, args...)
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("%s %v: exit %d, err %v, stderr %q", path, args, res.ExitCode, err, res.Stderr)
	}
	return strings.TrimSpace(res.Stdout)
}

func writeScript(t *testing.T, path, output string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, script(output), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestTools_EnsureFetchesOnceThenFindsEverythingPresent(t *testing.T) {
	f := newToolFixture(t).goodSums()
	srv, hits := serveFiles(t, f.files)
	tools := newTools(t, srv.URL, "darwin")

	var lines []string
	if err := tools.Ensure(context.Background(), collect(&lines)); err != nil {
		t.Fatalf("first Ensure: %v", err)
	}
	want := []string{
		"tool openshift-install: downloading " + f.install,
		"tool oc: downloading " + f.client,
		"tool nmstatectl: downloading " + f.nmstate,
	}
	if !slices.Equal(lines, want) {
		t.Errorf("progress = %q; want %q", lines, want)
	}
	if got := hits.Load(); got != 4 {
		t.Errorf("server hits = %d; want 4 (sha256sum.txt plus three assets)", got)
	}
	if got := runTool(t, tools.Ex, tools.Path("openshift-install"), "version"); !strings.Contains(got, toolsRelease) {
		t.Errorf("openshift-install version = %q", got)
	}
	if got := runTool(t, tools.Ex, tools.Path("oc"), "version", "--client"); !strings.Contains(got, toolsRelease) {
		t.Errorf("oc version = %q", got)
	}
	if got := runTool(t, tools.Ex, tools.Path("nmstatectl"), "--version"); got != "nmstatectl 2.2.55" {
		t.Errorf("nmstatectl --version = %q", got)
	}

	lines = nil
	if err := tools.Ensure(context.Background(), collect(&lines)); err != nil {
		t.Fatalf("second Ensure: %v", err)
	}
	want = []string{
		"tool openshift-install: present " + toolsRelease,
		"tool oc: present " + toolsRelease,
		"tool nmstatectl: present " + tools.Path("nmstatectl"),
	}
	if !slices.Equal(lines, want) {
		t.Errorf("progress = %q; want %q", lines, want)
	}
	if got := hits.Load(); got != 4 {
		t.Errorf("second Ensure hit the server: hits = %d; want 4", got)
	}
}

func TestTools_EnsureChecksumMismatchLeavesNoBinary(t *testing.T) {
	f := newToolFixture(t)
	f.withSums(
		f.sumsLine(f.install, []byte("not the archive")),
		f.sumsLine(f.client, f.files[okdPath+f.client]),
	)
	srv, _ := serveFiles(t, f.files)
	tools := newTools(t, srv.URL, "darwin")

	err := tools.Ensure(context.Background(), func(string) {})
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("err = %v; want checksum mismatch", err)
	}
	if _, statErr := os.Stat(tools.Path("openshift-install")); !os.IsNotExist(statErr) {
		t.Errorf("openshift-install must not exist after a mismatch; stat err = %v", statErr)
	}
}

func TestTools_EnsureNmstatectl(t *testing.T) {
	t.Run("unsupported platform without nmstatectl on PATH", func(t *testing.T) {
		tools := newTools(t, "http://127.0.0.1:0", "linux")
		writeScript(t, tools.Path("openshift-install"), "openshift-install "+toolsRelease)
		writeScript(t, tools.Path("oc"), "Client Version: "+toolsRelease)

		err := tools.Ensure(context.Background(), func(string) {})
		const want = "nmstatectl: no pinned build for linux/arm64; install it on PATH"
		if err == nil || err.Error() != want {
			t.Fatalf("err = %v; want %q", err, want)
		}
	})

	t.Run("PATH wins over the pinned build", func(t *testing.T) {
		tools := newTools(t, "http://127.0.0.1:0", "linux")
		writeScript(t, tools.Path("openshift-install"), "openshift-install "+toolsRelease)
		writeScript(t, tools.Path("oc"), "Client Version: "+toolsRelease)
		pathDir := t.TempDir()
		t.Setenv("PATH", pathDir)
		writeScript(t, filepath.Join(pathDir, "nmstatectl"), "nmstatectl 2.2.55")

		var lines []string
		if err := tools.Ensure(context.Background(), collect(&lines)); err != nil {
			t.Fatalf("Ensure: %v", err)
		}
		if want := "tool nmstatectl: present " + filepath.Join(pathDir, "nmstatectl"); lines[2] != want {
			t.Errorf("progress[2] = %q; want %q", lines[2], want)
		}
	})
}

func TestTools_Env(t *testing.T) {
	t.Setenv("PATH", "/usr/bin:/bin")
	tools := &Tools{Dir: "/ws/bin"}
	want := []string{"PATH=/ws/bin:/usr/bin:/bin"}
	if got := tools.Env(); !slices.Equal(got, want) {
		t.Errorf("Env() = %q; want %q", got, want)
	}
	if got := tools.Path("oc"); got != "/ws/bin/oc" {
		t.Errorf("Path(oc) = %q", got)
	}
}
