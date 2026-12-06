package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/qxtaiba/okdctl/internal/executor"
	"github.com/qxtaiba/okdctl/internal/workspace"
)

const isoContent = "not really an iso"

func buildShim(t *testing.T, root string) *Tools {
	t.Helper()
	dir := t.TempDir()
	body := `#!/bin/sh
[ "$*" = "agent create image --dir ` + workspace.ClusterDir(root) + ` --log-level info" ] || { echo "argv: $*" >&2; exit 99; }
case "$PATH" in ` + dir + `:*) ;; *) echo "PATH: $PATH" >&2; exit 98 ;; esac
printf '%s' '` + isoContent + `' > "$5/agent.x86_64.iso" && chmod 644 "$5/agent.x86_64.iso"
printf '{}' > "$5/.openshift_install_state.json" && chmod 640 "$5/.openshift_install_state.json"
mkdir -m 755 "$5/auth" && printf 'kc' > "$5/auth/kubeconfig" && chmod 644 "$5/auth/kubeconfig"
printf '10.0.0.1' > "$5/rendezvousIP" && chmod 644 "$5/rendezvousIP"
echo "level=info msg=Generated ISO at $5/agent.x86_64.iso" >&2
`
	if err := os.WriteFile(filepath.Join(dir, "openshift-install"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return &Tools{Dir: dir, Ex: executor.New()}
}

func newClusterRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(workspace.ClusterDir(root), 0o700); err != nil {
		t.Fatal(err)
	}
	return root
}

func mode(t *testing.T, path string) os.FileMode {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode().Perm()
}

func TestBuildISO_BuildsAndLocksDownTheOutputs(t *testing.T) {
	root := newClusterRoot(t)
	tools := buildShim(t, root)

	var lines []string
	info, err := BuildISO(context.Background(), root, tools, collect(&lines))
	if err != nil {
		t.Fatalf("BuildISO: %v", err)
	}
	want := ISOInfo{Path: workspace.ISOPath(root), Size: int64(len(isoContent)), SHA256: sha256Hex([]byte(isoContent))}
	if info != want {
		t.Errorf("info = %+v; want %+v", info, want)
	}
	cluster := workspace.ClusterDir(root)
	locked := []string{
		workspace.ISOPath(root), workspace.StateFilePath(root),
		workspace.KubeconfigPath(root), filepath.Join(cluster, "rendezvousIP"),
	}
	for _, path := range locked {
		if got := mode(t, path); got != 0o600 {
			t.Errorf("%s mode = %o; want 600", path, got)
		}
	}
	if got := mode(t, filepath.Join(cluster, "auth")); got != 0o700 {
		t.Errorf("auth dir mode = %o; want 700", got)
	}
	wantLine := "level=info msg=Generated ISO at " + workspace.ISOPath(root)
	if !slices.Contains(lines, wantLine) {
		t.Errorf("progress = %q; want it to contain %q", lines, wantLine)
	}
}

func TestBuildISO_InstallerFailureCarriesItsStderr(t *testing.T) {
	root := newClusterRoot(t)
	tools := &Tools{Dir: t.TempDir(), Ex: executor.New()}
	body := "#!/bin/sh\necho 'error: pull secret invalid' >&2\nexit 1\n"
	if err := os.WriteFile(tools.Path("openshift-install"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	info, err := BuildISO(context.Background(), root, tools, func(string) {})
	if err == nil || !strings.HasPrefix(err.Error(), "build iso: ") || !strings.Contains(err.Error(), "pull secret invalid") {
		t.Fatalf("err = %v; want build iso: ... pull secret invalid", err)
	}
	var exitErr *executor.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode != 1 || exitErr.Command != "openshift-install" {
		t.Errorf("err = %#v; want *executor.ExitError{Command: openshift-install, ExitCode: 1}", err)
	}
	if info != (ISOInfo{}) {
		t.Errorf("info = %+v; want zero", info)
	}
}

func TestLockDown_AbsentClusterDir(t *testing.T) {
	if err := LockDown(t.TempDir()); err != nil {
		t.Fatalf("LockDown: %v", err)
	}
}

func TestISOName(t *testing.T) {
	if got := ISOName("okd-abc12"); got != "okd-okd-abc12-agent.iso" {
		t.Errorf("ISOName = %q", got)
	}
}

func TestStatISO(t *testing.T) {
	root := newClusterRoot(t)
	if _, err := StatISO(context.Background(), workspace.ISOPath(root)); err == nil {
		t.Fatal("StatISO on a missing iso: want error")
	}
	if err := os.WriteFile(workspace.ISOPath(root), []byte(isoContent), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := StatISO(context.Background(), workspace.ISOPath(root))
	if err != nil {
		t.Fatalf("StatISO: %v", err)
	}
	want := ISOInfo{Path: workspace.ISOPath(root), Size: int64(len(isoContent)), SHA256: sha256Hex([]byte(isoContent))}
	if info != want {
		t.Errorf("info = %+v; want %+v", info, want)
	}
}
