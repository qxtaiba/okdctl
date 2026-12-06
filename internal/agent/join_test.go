package agent

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/qxtaiba/okdctl/internal/config"
	"github.com/qxtaiba/okdctl/internal/executor"
	"github.com/qxtaiba/okdctl/internal/workspace"
)

const (
	joinISOContent = "not really a join iso"
	joinName       = "okd-lab-9f3a1c-join-0badcafe.iso"
	joinPullSecret = "/secrets/pull-secret.json"
)

func TestJoinISOName_StableAcrossOrder(t *testing.T) {
	const prefix = "okd-lab-9f3a1c-join-"
	a := JoinISOName(testInfraID, []string{"lab-worker1", "lab-worker0"})
	b := JoinISOName(testInfraID, []string{"lab-worker0", "lab-worker1"})
	if a != b {
		t.Errorf("JoinISOName differs across order: %q vs %q", a, b)
	}
	if !strings.HasPrefix(a, prefix) || !strings.HasSuffix(a, ".iso") {
		t.Errorf("JoinISOName = %q; want %s<8 hex>.iso", a, prefix)
	}
	if got, want := len(a), len(prefix)+8+len(".iso"); got != want {
		t.Errorf("len = %d; want %d", got, want)
	}
	if c := JoinISOName(testInfraID, []string{"lab-worker2"}); c == a {
		t.Errorf("JoinISOName for a different batch = %q; want it to differ", c)
	}
}

func TestRenderJoin_Golden(t *testing.T) {
	cases := map[string]func(*config.Config){
		"two-workers": func(c *config.Config) { c.Workers.Count = 2 },
		"vlan": func(c *config.Config) {
			c.Workers.Count = 2
			c.Provider.Proxmox.VLAN = 42
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := labConfig(mutate)
			inv := mustBuild(t, cfg)
			in := &RenderInput{Cfg: cfg, Inv: inv, PullSecret: []byte(testPullSecret), SSHKey: []byte(testSSHKey)}
			got, err := RenderJoin(in, inv.Workers())
			if err != nil {
				t.Fatalf("RenderJoin: %v", err)
			}
			golden(t, filepath.Join("testdata", "join", name, "nodes-config.yaml"), got)
		})
	}
}

func joinShim(t *testing.T, root, kubeconfig string, exit int) *Tools {
	t.Helper()
	dir := t.TempDir()
	join := workspace.JoinDir(root)
	body := `#!/bin/sh
[ "$*" = "--kubeconfig ` + kubeconfig + ` adm node-image create --dir ` + join + ` --registry-config ` + joinPullSecret + `" ] || { echo "argv: $*" >&2; exit 99; }
[ -f "$7/nodes-config.yaml" ] || { echo "no nodes-config.yaml in $7" >&2; exit 97; }
printf '%s' '` + joinISOContent + `' > "$7/node.x86_64.iso" && chmod 644 "$7/node.x86_64.iso"
echo "INFO Node image created at $7/node.x86_64.iso" >&2
exit ` + strconv.Itoa(exit) + `
`
	if err := os.WriteFile(filepath.Join(dir, "oc"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return &Tools{Dir: dir, Ex: executor.New()}
}

func TestBuildJoinISO_RenamesAndLocksDown(t *testing.T) {
	root := newClusterRoot(t)
	kubeconfig := workspace.KubeconfigPath(root)
	tools := joinShim(t, root, kubeconfig, 0)
	cfgBytes := []byte("cpuArchitecture: x86_64\n")

	var lines []string
	info, err := BuildJoinISO(context.Background(), root, tools, kubeconfig, joinPullSecret, cfgBytes, joinName, collect(&lines))
	if err != nil {
		t.Fatalf("BuildJoinISO: %v", err)
	}
	want := ISOInfo{Path: JoinISOPath(root, joinName), Size: int64(len(joinISOContent)), SHA256: sha256Hex([]byte(joinISOContent))}
	if info != want {
		t.Errorf("info = %+v; want %+v", info, want)
	}
	if got := mode(t, info.Path); got != 0o600 {
		t.Errorf("iso mode = %o; want 600", got)
	}
	if got := mode(t, workspace.JoinDir(root)); got != 0o700 {
		t.Errorf("join dir mode = %o; want 700", got)
	}
	if got := mode(t, workspace.JoinConfigPath(root)); got != 0o600 {
		t.Errorf("nodes-config.yaml mode = %o; want 600", got)
	}
	if written, err := os.ReadFile(workspace.JoinConfigPath(root)); err != nil || !bytes.Equal(written, cfgBytes) {
		t.Errorf("nodes-config.yaml = %q, %v; want %q", written, err, cfgBytes)
	}
	if _, err := os.Stat(filepath.Join(workspace.JoinDir(root), "node.x86_64.iso")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("node.x86_64.iso still present after rename: %v", err)
	}
	wantLine := "INFO Node image created at " + filepath.Join(workspace.JoinDir(root), "node.x86_64.iso")
	if !slices.Contains(lines, wantLine) {
		t.Errorf("progress = %q; want it to contain %q", lines, wantLine)
	}
}

func TestBuildJoinISO_RemovesPartialOnFailure(t *testing.T) {
	root := newClusterRoot(t)
	kubeconfig := workspace.KubeconfigPath(root)
	tools := joinShim(t, root, kubeconfig, 1)

	info, err := BuildJoinISO(context.Background(), root, tools, kubeconfig, joinPullSecret, []byte("x: y\n"), joinName, func(string) {})
	if err == nil || !strings.HasPrefix(err.Error(), "build join iso: ") {
		t.Fatalf("err = %v; want build join iso: ...", err)
	}
	var exitErr *executor.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode != 1 || exitErr.Command != "oc" {
		t.Errorf("err = %#v; want *executor.ExitError{Command: oc, ExitCode: 1}", err)
	}
	if info != (ISOInfo{}) {
		t.Errorf("info = %+v; want zero", info)
	}
	for _, leftover := range []string{filepath.Join(workspace.JoinDir(root), "node.x86_64.iso"), JoinISOPath(root, joinName)} {
		if _, err := os.Stat(leftover); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s present after a failed build: %v", leftover, err)
		}
	}
}

func TestJoinISOPath(t *testing.T) {
	if got, want := JoinISOPath("/proj", joinName), "/proj/cluster/join/"+joinName; got != want {
		t.Errorf("JoinISOPath = %q; want %q", got, want)
	}
}
