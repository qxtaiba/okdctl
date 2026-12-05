package agent

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/qxtaiba/okdctl/internal/download"
	"github.com/qxtaiba/okdctl/internal/executor"
	"github.com/qxtaiba/okdctl/internal/system"
)

const nmstateVersion = "v2.2.55"

// nmstateAssets maps GOOS/GOARCH to the nmstate release asset; nmstate ships
// no checksum file, so nmstateSums pins each asset's sha256 by hand.
var (
	nmstateAssets = map[string]string{
		"linux/amd64":  "nmstatectl-linux-x64.zip",
		"darwin/arm64": "nmstatectl-macos-aarch64.zip",
		"darwin/amd64": "nmstatectl-macos-x64.zip",
	}
	nmstateSums = map[string]string{
		"nmstatectl-linux-x64.zip":     "a0aaa72e9fd1c9df35a875339268cbe8acafdf269cfbca2b7a4897ba4033aa69",
		"nmstatectl-macos-aarch64.zip": "6d74e67670e908762faa623467a1fe52a9b49286eeb58a1c318b428549e2cb7c",
		"nmstatectl-macos-x64.zip":     "b096f26668c2cf27fa6406cec9d77e300f0a36ef31820b7311f7dacfdbd17bbf",
	}
)

// Tools pins openshift-install, oc and nmstatectl for Release into Dir.
type Tools struct {
	Dir, Release, GOOS, GOARCH string
	Ex                         *executor.Executor

	github string // test seam; empty means https://github.com
}

// Path returns the location of a tool binary under Dir.
func (t *Tools) Path(name string) string { return filepath.Join(t.Dir, name) }

// Env returns the PATH entry a child needs so openshift-install finds nmstatectl.
func (t *Tools) Env() []string { return []string{"PATH=" + t.Dir + ":" + os.Getenv("PATH")} }

type releaseTool struct {
	name, asset string
	versionArgs []string
}

var releaseTools = []releaseTool{
	{name: "openshift-install", asset: "openshift-install", versionArgs: []string{"version"}},
	{name: "oc", asset: "openshift-client", versionArgs: []string{"version", "--client"}},
}

// Ensure downloads whichever of the three tools is missing or at the wrong
// version, reporting one progress line per tool.
func (t *Tools) Ensure(ctx context.Context, progress func(string)) error {
	if err := os.MkdirAll(t.Dir, 0o755); err != nil {
		return fmt.Errorf("create %s: %w", t.Dir, err)
	}
	tmp, err := os.MkdirTemp("", "okdctl-tools-")
	if err != nil {
		return fmt.Errorf("create download directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmp) }()

	var sums map[string]string
	for _, tool := range releaseTools {
		if t.atRelease(ctx, tool) {
			progress("tool " + tool.name + ": present " + t.Release)
			continue
		}
		if sums == nil {
			if sums, err = t.releaseSums(ctx, tmp); err != nil {
				return err
			}
		}
		if err := t.fetchReleaseTool(ctx, tmp, sums, tool, progress); err != nil {
			return err
		}
	}
	return t.ensureNmstatectl(ctx, tmp, progress)
}

func (t *Tools) atRelease(ctx context.Context, tool releaseTool) bool {
	res, err := t.Ex.Run(ctx, t.Path(tool.name), tool.versionArgs...)
	return err == nil && res.ExitCode == 0 && strings.Contains(res.Stdout, t.Release)
}

func (t *Tools) fetchReleaseTool(ctx context.Context, tmp string, sums map[string]string, tool releaseTool,
	progress func(string),
) error {
	asset := tool.asset + "-" + t.releaseSuffix() + "-" + t.Release + ".tar.gz"
	sum, ok := sums[asset]
	if !ok {
		return fmt.Errorf("%s: no entry for %s in sha256sum.txt", tool.name, asset)
	}
	progress("tool " + tool.name + ": downloading " + asset)
	untar := func(ctx context.Context, archive, dest string) error {
		return download.ExtractTarGz(ctx, archive, dest)
	}
	return t.install(ctx, tool.name, filepath.Join(tmp, asset), t.releaseURL(asset), sum, untar)
}

// releaseSuffix is the OKD asset's platform token: mac or linux, with -arm64
// appended off amd64.
func (t *Tools) releaseSuffix() string {
	suffix := "linux"
	if t.GOOS == "darwin" {
		suffix = "mac"
	}
	if t.GOARCH == "arm64" {
		suffix += "-arm64"
	}
	return suffix
}

func (t *Tools) releaseURL(asset string) string {
	return t.base() + "/okd-project/okd/releases/download/" + t.Release + "/" + asset
}

func (t *Tools) base() string {
	if t.github != "" {
		return t.github
	}
	return "https://github.com"
}

func (t *Tools) releaseSums(ctx context.Context, tmp string) (map[string]string, error) {
	path := filepath.Join(tmp, "sha256sum.txt")
	if err := download.Fetch(ctx, t.releaseURL("sha256sum.txt"), path); err != nil {
		return nil, fmt.Errorf("fetch sha256sum.txt: %w", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read sha256sum.txt: %w", err)
	}
	sums := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		if fields := strings.Fields(sc.Text()); len(fields) == 2 {
			sums[fields[1]] = fields[0]
		}
	}
	return sums, nil
}

func (t *Tools) ensureNmstatectl(ctx context.Context, tmp string, progress func(string)) error {
	const name = "nmstatectl"
	if path, err := exec.LookPath(name); err == nil {
		progress("tool " + name + ": present " + path)
		return nil
	}
	if res, err := t.Ex.Run(ctx, t.Path(name), "--version"); err == nil && res.ExitCode == 0 {
		progress("tool " + name + ": present " + t.Path(name))
		return nil
	}
	asset, ok := nmstateAssets[t.GOOS+"/"+t.GOARCH]
	if !ok {
		return fmt.Errorf("%s: no pinned build for %s/%s; install it on PATH", name, t.GOOS, t.GOARCH)
	}
	progress("tool " + name + ": downloading " + asset)
	url := t.base() + "/nmstate/nmstate/releases/download/" + nmstateVersion + "/" + asset
	return t.install(ctx, name, filepath.Join(tmp, asset), url, nmstateSums[asset], download.ExtractZip)
}

type extractFunc func(ctx context.Context, archive, dest string) error

func (t *Tools) install(ctx context.Context, name, archive, url, sum string, extract extractFunc) error {
	if err := download.Fetch(ctx, url, archive, download.WithFetchChecksum(sum)); err != nil {
		return fmt.Errorf("fetch %s: %w", filepath.Base(archive), err)
	}
	if err := extract(ctx, archive, t.Dir); err != nil {
		return fmt.Errorf("extract %s: %w", filepath.Base(archive), err)
	}
	if err := system.MakeExecutable(t.Path(name)); err != nil {
		return fmt.Errorf("mark %s executable: %w", name, err)
	}
	return nil
}
