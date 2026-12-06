package engine

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/qxtaiba/okdctl/internal/agent"
	"github.com/qxtaiba/okdctl/internal/config"
	"github.com/qxtaiba/okdctl/internal/errtypes"
	"github.com/qxtaiba/okdctl/internal/model"
	"github.com/qxtaiba/okdctl/internal/proxmox"
	"github.com/qxtaiba/okdctl/internal/proxmox/proxmoxtest"
	"github.com/qxtaiba/okdctl/internal/steps"
	"github.com/qxtaiba/okdctl/internal/workspace"
)

const (
	testPullSecret = `{"auths":{"example.com":{"auth":"Zm9vOmJhcg=="}}}`
	testSSHKey     = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIHOwTnV4aMCOpfu75ZVipPPDHWOU9MUdXloUa6MGF/Dc okdctl-test"
	settledCO      = `{"metadata":{"name":"baremetal"},"status":{"conditions":[` +
		`{"type":"Available","status":"True"},{"type":"Progressing","status":"False"},{"type":"Degraded","status":"False"}]}}`
	settledCOs = `{"items":[` + settledCO + `]}`
	readyNodes = `{"items":[{"metadata":{"name":"minimal-master0"},"status":{"conditions":[{"type":"Ready","status":"True"}]}}]}`
	cvAvail    = `{"metadata":{"name":"version"},"status":{"conditions":[{"type":"Available","status":"True"}]}}`
)

var upStepIDs = []string{
	"preflight", "write-record", "ensure-tools", "render-inputs", "build-iso", "upload-iso", "create-vms",
	"start-vms", "supervise-bootstrap", "supervise-install", "post-install", "handoff", "detach-media", "hand-over",
}

const partialInstallerShim = `#!/bin/sh
case "$1 $2" in
  "agent create") printf 'half an' > "$5/agent.x86_64.iso"; echo "level=error msg=killed" >&2; exit 1 ;;
  *) echo "openshift-install RELEASE"; exit 0 ;;
esac
`

const installerShim = `#!/bin/sh
case "$1" in
  version) echo "openshift-install RELEASE"; exit 0 ;;
  agent)
    case "$2" in
      create)
        dir="$5"
        printf 'fake iso' > "$dir/agent.x86_64.iso"
        printf '{"*gencrypto.AuthConfig":{"WatcherAuthToken":"fake-watcher-token"}}' > "$dir/.openshift_install_state.json"
        echo 192.168.1.150 > "$dir/rendezvousIP"
        mkdir -p "$dir/auth" && echo kubeconfig > "$dir/auth/kubeconfig" && echo password > "$dir/auth/kubeadmin-password"
        echo "level=info msg=Generated ISO at $dir/agent.x86_64.iso" >&2
        exit 0 ;;
      wait-for) exit 0 ;;
    esac ;;
esac
echo "unexpected argv: $*" >&2
exit 99
`

// ocShim answers oc get <kind> from <root>/oc-fixtures/<kind>.<n>.json, n
// the CSR approvals so far, else <kind>.json, builds a join ISO into --dir,
// reports every monitored address Ready, marks a debug node/<n> shutdown in
// poweroff-<n> and records every argv and stdin.
const ocShim = `#!/bin/sh
[ "$1" = version ] && { echo "Client Version: RELEASE"; exit 0; }
OC_DIR="$(cd "$(dirname "$0")/.." && pwd)/oc-fixtures"
approvals=$(grep -c 'adm certificate approve' "$OC_DIR/argv" 2>/dev/null)
printf '%s\n' "$*" >> "$OC_DIR/argv"
cat >> "$OC_DIR/stdin"
[ "$3" = debug ] && { : > "$OC_DIR/poweroff-${4#node/}"; exit 0; }
case "$3 $4 $5" in
  "adm node-image create") printf 'fake join iso' > "$7/node.x86_64.iso"; exit 0 ;;
  "adm node-image monitor") for ip in $(printf '%s' "$7" | tr , ' '); do echo "Node $ip: Node is Ready"; done; exit 0 ;;
esac
if [ "$3" = get ]; then
  for f in "$OC_DIR/$4.${approvals:-0}.json" "$OC_DIR/$4.json"; do
    [ -f "$f" ] && { cat "$f"; break; }
  done
fi
exit 0
`

type recorder struct {
	mu         sync.Mutex
	started    []string
	finished   []steps.StepResult
	progress   map[string][]string
	onStarted  func(id string)
	onProgress func(id, line string)
}

func (r *recorder) StepStarted(id steps.StepID, _ string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.started = append(r.started, string(id))
	if r.onStarted != nil {
		r.onStarted(string(id))
	}
}

func (r *recorder) StepProgress(id steps.StepID, line string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.progress[string(id)] = append(r.progress[string(id)], line)
	if r.onProgress != nil {
		r.onProgress(string(id), line)
	}
}

func (r *recorder) StepFinished(res *steps.StepResult) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.finished = append(r.finished, *res)
}

func (r *recorder) skipped(reason string) []string {
	var ids []string
	for i := range r.finished {
		if res := &r.finished[i]; res.Skipped && res.SkipReason == reason {
			ids = append(ids, string(res.StepID))
		}
	}
	return ids
}

func (r *recorder) result(id string) *steps.StepResult {
	for i := range r.finished {
		if string(r.finished[i].StepID) == id {
			return &r.finished[i]
		}
	}
	return nil
}

// fakeProbe answers api and api-int with api and every other name with apps.
type fakeProbe struct{ api, apps netip.Addr }

func (fakeProbe) Alive(context.Context, netip.Addr) (proxmox.Liveness, error) {
	return proxmox.NoReply, nil
}

func (p fakeProbe) Resolve(_ context.Context, _ netip.Addr, name string) ([]netip.Addr, error) {
	if strings.HasPrefix(name, "api.") || strings.HasPrefix(name, "api-int.") {
		return []netip.Addr{p.api}, nil
	}
	return []netip.Addr{p.apps}, nil
}

func (fakeProbe) NTPOffset(context.Context, string) (time.Duration, error) { return 0, nil }

type harness struct {
	root, ocDir string
	cfg         *config.Config
	fake        *proxmoxtest.Fake
	probe       fakeProbe
	rep         *recorder
	mu          sync.Mutex
	phases      []agent.Phase
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	root := t.TempDir()
	cfg := config.MinimalConfig()
	cfg.Files.PullSecret = "./pull-secret.json"
	cfg.Files.SSHPublicKey = "./id.pub"
	if err := config.NewLoader().Save(cfg, filepath.Join(root, workspace.ConfigFile)); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(root, "pull-secret.json"), testPullSecret)
	write(t, filepath.Join(root, "id.pub"), testSSHKey+"\n")
	h := &harness{root: root, ocDir: filepath.Join(root, "oc-fixtures"), cfg: cfg, fake: proxmoxtest.New()}
	h.probe = fakeProbe{api: netip.MustParseAddr(cfg.Networking.APIVIP), apps: netip.MustParseAddr(cfg.Networking.IngressVIP)}
	bin := workspace.BinDir(root)
	release := cfg.Distribution.Version
	h.installer(t, installerShim)
	shim(t, filepath.Join(bin, "oc"), strings.ReplaceAll(ocShim, "RELEASE", release))
	shim(t, filepath.Join(bin, "nmstatectl"), "#!/bin/sh\necho nmstatectl 2.2.55\n")
	h.fixture(t, "clusteroperator", settledCO)
	h.fixture(t, "clusteroperators", settledCOs)
	h.fixture(t, "nodes", readyNodes)
	return h
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (h *harness) installer(t *testing.T, body string) {
	t.Helper()
	shim(t, filepath.Join(workspace.BinDir(h.root), "openshift-install"), strings.ReplaceAll(body, "RELEASE", h.cfg.Distribution.Version))
}

func shim(t *testing.T, path, body string) {
	t.Helper()
	write(t, path, body)
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

func (h *harness) fixture(t *testing.T, kind, body string) {
	t.Helper()
	write(t, filepath.Join(h.ocDir, kind+".json"), body)
}

func (h *harness) ocFile(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(h.ocDir, name))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return string(b)
}

func (h *harness) deps() *Deps {
	h.rep = &recorder{progress: map[string][]string{}}
	return &Deps{
		Root: h.root, Cfg: h.cfg, Driver: &guestDriver{Fake: h.fake, markers: h.ocDir}, Probe: h.probe, Reporter: h.rep,
		Supervise: func(_ context.Context, d *agent.SuperviseDeps, phase agent.Phase) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			if d.Inv == nil || d.Rendezvous == nil || d.Reset == nil {
				return errors.New("supervise deps incomplete")
			}
			h.phases = append(h.phases, phase)
			if phase == agent.PhaseInstall {
				return os.Chmod(workspace.KubeconfigPath(d.Root), 0o640)
			}
			return nil
		},
	}
}

func (h *harness) record(t *testing.T) *model.Record {
	t.Helper()
	rec, err := model.LoadRecord(workspace.RecordPath(h.root))
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

// installed lays down the state a run killed right after install-complete
// leaves: record, local ISO, auth, the volume on pve, three running VMs with
// the ISO in their CD-ROM and a cluster that answers.
func (h *harness) installed(t *testing.T) string {
	t.Helper()
	infraID := model.NewInfraID("minimal")
	inv, err := model.Build(h.cfg, infraID)
	if err != nil {
		t.Fatal(err)
	}
	in, err := agent.LoadInputs(h.cfg, &inv, h.root)
	if err != nil {
		t.Fatal(err)
	}
	rec := &model.Record{
		InfraID: infraID, Cluster: "minimal", Domain: "k8s.local", Created: time.Now(),
		Release: h.cfg.Distribution.Version, InputsHash: in.Hash(),
	}
	if err := model.SaveRecord(workspace.RecordPath(h.root), rec); err != nil {
		t.Fatal(err)
	}
	const iso = "fake iso"
	write(t, workspace.ISOPath(h.root), iso)
	write(t, workspace.KubeconfigPath(h.root), "kubeconfig")
	write(t, workspace.KubeadminPasswordPath(h.root), "password")
	volID := "local:iso/" + agent.ISOName(infraID)
	h.fake.ISOs["pve/local"] = []proxmox.Volume{{VolID: volID, Size: int64(len(iso))}}
	for i := range inv.Nodes {
		n := &inv.Nodes[i]
		if _, err := h.fake.CreateVM(context.Background(), n.Host, vmSpec(n, &h.cfg.Provider.Proxmox, infraID, volID)); err != nil {
			t.Fatal(err)
		}
		h.fake.VMs[n.VMID].Status = "running"
	}
	h.fake.Calls = nil
	h.fixture(t, "clusterversion", cvAvail)
	h.fixture(t, "configmap", `{"data":{"status":"complete"}}`)
	return infraID
}

func (h *harness) calls(prefix string) []int {
	var at []int
	for i, c := range h.fake.Calls {
		if strings.HasPrefix(c, prefix) {
			at = append(at, i)
		}
	}
	return at
}

// deletedBetweenUploads reports exactly two uploads of the infra-ID's ISO
// with a delete of its volume between them.
func (h *harness) deletedBetweenUploads(infraID string) bool {
	iso := agent.ISOName(infraID)
	uploads, deletes := h.calls("UploadISO pve/local "+iso), h.calls("DeleteVolume pve/local local:iso/"+iso)
	return len(uploads) == 2 && len(deletes) >= 1 && uploads[0] < deletes[0] && deletes[0] < uploads[1]
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func mode(t *testing.T, path string) os.FileMode {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode().Perm()
}

func TestUp_RunsEveryStepInOrder(t *testing.T) {
	h := newHarness(t)
	res, err := Up(context.Background(), h.deps())
	if err != nil {
		t.Fatalf("Up: %v", err)
	}
	if !slices.Equal(h.rep.started, upStepIDs) {
		t.Errorf("started = %q\nwant %q", h.rep.started, upStepIDs)
	}
	if got := h.phases; !slices.Equal(got, []agent.Phase{agent.PhaseBootstrap, agent.PhaseInstall}) {
		t.Errorf("supervised phases = %v", got)
	}
	rec := h.record(t)
	if want := []string{"minimal-master0", "minimal-master1", "minimal-master2"}; !slices.Equal(rec.Nodes, want) {
		t.Errorf("record nodes = %q; want %q", rec.Nodes, want)
	}
	if len(h.fake.VMs) != 3 {
		t.Fatalf("VMs = %d; want 3", len(h.fake.VMs))
	}
	for _, vm := range h.fake.VMs {
		if vm.Status != "running" || vm.CDROM != "" || vm.Spec.Tag != rec.InfraID {
			t.Errorf("vm %d = %+v; want running, no cdrom, tag %s", vm.Ref.VMID, vm, rec.InfraID)
		}
	}
	iso := agent.ISOName(rec.InfraID)
	up := slices.Index(h.fake.Calls, "UploadISO pve/local "+iso)
	del := slices.Index(h.fake.Calls, "DeleteVolume pve/local local:iso/"+iso)
	if up < 0 || del < up {
		t.Errorf("calls = %q; want one upload then one delete of %s", h.fake.Calls, iso)
	}
	if len(h.fake.ISOs["pve/local"]) != 0 || exists(workspace.ISOPath(h.root)) {
		t.Errorf("iso still present: remote %v, local %v", h.fake.ISOs["pve/local"], exists(workspace.ISOPath(h.root)))
	}
	if !exists(res.KubeconfigPath) || !exists(res.PasswordPath) {
		t.Errorf("result paths %q %q do not exist", res.KubeconfigPath, res.PasswordPath)
	}
	if got := mode(t, res.KubeconfigPath); got != 0o600 {
		t.Errorf("kubeconfig mode = %o after install-complete; want 600", got)
	}
	if got := mode(t, workspace.AuthDir(h.root)); got != 0o700 {
		t.Errorf("auth dir mode = %o; want 700", got)
	}
	wantDNS := []string{
		"api.minimal.k8s.local A 192.168.1.158",
		"api-int.minimal.k8s.local A 192.168.1.158",
		"*.apps.minimal.k8s.local A 192.168.1.159",
	}
	if !slices.Equal(res.DNSRecords, wantDNS) {
		t.Errorf("DNSRecords = %q; want %q", res.DNSRecords, wantDNS)
	}
	argv := h.ocFile(t, "argv")
	for _, want := range []string{"delete provisioning provisioning-configuration", "patch operatorhub cluster", "apply --server-side"} {
		if !strings.Contains(argv, want) {
			t.Errorf("oc argv lacks %q:\n%s", want, argv)
		}
	}
}

func TestUp_ResumesAfterInterruption(t *testing.T) {
	h := newHarness(t)
	h.fake.Fail["Start"] = errors.New("hypervisor busy")
	_, err := Up(context.Background(), h.deps())
	if err == nil || !strings.Contains(err.Error(), "hypervisor busy") {
		t.Fatalf("Up = %v; want the start failure", err)
	}
	if h.rep.result("start-vms") == nil || h.rep.result("start-vms").Success {
		t.Errorf("start-vms = %+v; want a failure", h.rep.result("start-vms"))
	}
	first := h.record(t)
	delete(h.fake.Fail, "Start")

	if _, err := Up(context.Background(), h.deps()); err != nil {
		t.Fatalf("second Up: %v", err)
	}
	wantSkipped := []string{"write-record", "render-inputs", "build-iso", "upload-iso", "create-vms"}
	if got := h.rep.skipped("already done"); !slices.Equal(got, wantSkipped) {
		t.Errorf("skipped = %q; want %q", got, wantSkipped)
	}
	wantRan := []string{"preflight", "ensure-tools", "start-vms", "supervise-bootstrap", "supervise-install", "post-install", "handoff", "detach-media", "hand-over"}
	if !slices.Equal(h.rep.started, wantRan) {
		t.Errorf("started = %q; want %q", h.rep.started, wantRan)
	}
	if second := h.record(t); second.InfraID != first.InfraID {
		t.Errorf("infra-id changed on resume: %s -> %s", first.InfraID, second.InfraID)
	}
}

func TestUp_RebuildsAPartialISO(t *testing.T) {
	h := newHarness(t)
	h.installer(t, partialInstallerShim)
	_, err := Up(context.Background(), h.deps())
	if err == nil || !strings.Contains(err.Error(), "build iso") {
		t.Fatalf("Up = %v; want the build failure", err)
	}
	if exists(workspace.ISOPath(h.root)) {
		t.Fatal("partial iso left behind")
	}

	h.installer(t, installerShim)
	if _, err := Up(context.Background(), h.deps()); err != nil {
		t.Fatalf("second Up: %v", err)
	}
	if !slices.Contains(h.rep.started, "build-iso") || !slices.Contains(h.rep.started, "render-inputs") {
		t.Errorf("started = %q; want render-inputs and build-iso run again", h.rep.started)
	}
}

func TestUp_FrozenInputs(t *testing.T) {
	h := newHarness(t)
	h.fake.Fail["CreateVM"] = errors.New("quota")
	if _, err := Up(context.Background(), h.deps()); err == nil {
		t.Fatal("first Up succeeded; want the create failure")
	}
	before := h.record(t)
	delete(h.fake.Fail, "CreateVM")

	write(t, filepath.Join(h.root, "pull-secret.json"), `{"auths":{"other.example":{"auth":"eDp5"}}}`)
	if _, err := Up(context.Background(), h.deps()); err != nil {
		t.Fatalf("second Up: %v", err)
	}
	if after := h.record(t); after.InputsHash == before.InputsHash || after.InfraID != before.InfraID {
		t.Errorf("record = %+v; want a new hash under the same infra-id %+v", after, before)
	}
	if res := h.rep.result("build-iso"); res == nil || res.Skipped {
		t.Errorf("build-iso = %+v; want it rebuilt", res)
	}
	if !h.deletedBetweenUploads(before.InfraID) {
		t.Errorf("calls = %q; want the stale volume deleted between the two uploads", h.fake.Calls)
	}
	if len(h.fake.VMs) != 3 {
		t.Fatalf("VMs = %d; want 3", len(h.fake.VMs))
	}

	write(t, filepath.Join(h.root, "pull-secret.json"), `{"auths":{"third.example":{"auth":"eDp5"}}}`)
	_, err := Up(context.Background(), h.deps())
	var cfgErr *errtypes.ConfigError
	if !errors.As(err, &cfgErr) || !strings.Contains(err.Error(), "revert the change or run okdctl destroy") {
		t.Fatalf("third Up = %v; want the frozen-inputs refusal", err)
	}
}

func TestUp_UploadReplacesAWrongSizedVolume(t *testing.T) {
	h := newHarness(t)
	h.fake.Fail["CreateVM"] = errors.New("quota")
	if _, err := Up(context.Background(), h.deps()); err == nil {
		t.Fatal("first Up succeeded; want the create failure")
	}
	h.fake.ISOs["pve/local"][0].Size = 1
	delete(h.fake.Fail, "CreateVM")

	if _, err := Up(context.Background(), h.deps()); err != nil {
		t.Fatalf("second Up: %v", err)
	}
	if res := h.rep.result("upload-iso"); res == nil || res.Skipped {
		t.Errorf("upload-iso = %+v; want it re-run", res)
	}
	if !h.deletedBetweenUploads(h.record(t).InfraID) {
		t.Errorf("calls = %q; want the wrong-sized volume deleted before the second upload", h.fake.Calls)
	}
}

func TestUp_ResumesAfterInstallComplete(t *testing.T) {
	h := newHarness(t)
	infraID := h.installed(t)
	if err := os.Chmod(workspace.KubeconfigPath(h.root), 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := Up(context.Background(), h.deps()); err != nil {
		t.Fatalf("Up: %v", err)
	}
	wantRan := []string{"preflight", "ensure-tools", "post-install", "handoff", "detach-media", "hand-over"}
	if !slices.Equal(h.rep.started, wantRan) {
		t.Errorf("started = %q; want %q", h.rep.started, wantRan)
	}
	if got := mode(t, workspace.KubeconfigPath(h.root)); got != 0o600 {
		t.Errorf("kubeconfig mode = %o on the resume path; want 600", got)
	}
	for _, vm := range h.fake.VMs {
		if vm.CDROM != "" {
			t.Errorf("vm %d still carries %s", vm.Ref.VMID, vm.CDROM)
		}
	}
	if len(h.fake.ISOs["pve/local"]) != 0 || exists(workspace.ISOPath(h.root)) {
		t.Error("iso still present after detach-media")
	}

	_, err := Up(context.Background(), h.deps())
	var cfgErr *errtypes.ConfigError
	if !errors.As(err, &cfgErr) || cfgErr.Msg != "cluster minimal ("+infraID+") is already installed; use okdctl apply" {
		t.Fatalf("Up after detach = %v; want the installed refusal", err)
	}
}

func TestUp_PreflightNamesOneFailingCheck(t *testing.T) {
	h := newHarness(t)
	h.probe.apps = h.probe.api
	_, err := Up(context.Background(), h.deps())
	var cfgErr *errtypes.ConfigError
	if !errors.As(err, &cfgErr) || cfgErr.Msg != "preflight: 1 failing check" {
		t.Fatalf("Up = %v; want preflight: 1 failing check", err)
	}
}

func TestUp_PreflightFailureWritesNothing(t *testing.T) {
	h := newHarness(t)
	h.probe.api = h.probe.apps
	_, err := Up(context.Background(), h.deps())
	var cfgErr *errtypes.ConfigError
	if !errors.As(err, &cfgErr) || cfgErr.Msg != "preflight: 2 failing checks" {
		t.Fatalf("Up = %v; want preflight: 2 failing checks", err)
	}
	if exists(workspace.ClusterDir(h.root)) {
		t.Error("cluster/ was created")
	}
	if len(h.fake.Calls) != 0 {
		t.Errorf("proxmox calls = %q; want none", h.fake.Calls)
	}
	lines := h.rep.progress["preflight"]
	if !slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, "check dns fail: ") }) {
		t.Errorf("progress = %q; want the dns findings", lines)
	}
}

func TestUp_RefusesInstalledCluster(t *testing.T) {
	t.Run("installed", func(t *testing.T) {
		h := newHarness(t)
		infraID := model.NewInfraID("minimal")
		rec := &model.Record{InfraID: infraID, Cluster: "minimal", Domain: "k8s.local", Created: time.Now(), Release: h.cfg.Distribution.Version, InputsHash: "x"}
		if err := model.SaveRecord(workspace.RecordPath(h.root), rec); err != nil {
			t.Fatal(err)
		}
		write(t, workspace.KubeconfigPath(h.root), "kubeconfig")
		h.fixture(t, "clusterversion", cvAvail)
		_, err := Up(context.Background(), h.deps())
		var cfgErr *errtypes.ConfigError
		if !errors.As(err, &cfgErr) || cfgErr.Msg != "cluster minimal ("+infraID+") is already installed; use okdctl apply" {
			t.Fatalf("Up = %v; want the installed refusal", err)
		}
		if h.rep.started != nil {
			t.Errorf("steps ran: %q", h.rep.started)
		}
	})

	t.Run("another cluster", func(t *testing.T) {
		h := newHarness(t)
		rec := &model.Record{InfraID: "other-0a1b2c", Cluster: "other", Domain: "k8s.local", Created: time.Now()}
		if err := model.SaveRecord(workspace.RecordPath(h.root), rec); err != nil {
			t.Fatal(err)
		}
		_, err := Up(context.Background(), h.deps())
		var cfgErr *errtypes.ConfigError
		if !errors.As(err, &cfgErr) || cfgErr.Msg != "cluster/record.json belongs to cluster other, not minimal" {
			t.Fatalf("Up = %v; want the other-cluster refusal", err)
		}
	})
}

func TestUp_SkipsHandoffWhenDisabled(t *testing.T) {
	h := newHarness(t)
	h.cfg.Handoff.Enabled = false
	if _, err := Up(context.Background(), h.deps()); err != nil {
		t.Fatalf("Up: %v", err)
	}
	if got := h.rep.skipped("handoff.enabled is false"); !slices.Equal(got, []string{"handoff"}) {
		t.Errorf("skipped = %q; want handoff alone", got)
	}
	if slices.Contains(h.rep.started, "handoff") {
		t.Error("handoff started")
	}
}

func TestUpPlan_ListsStepsAndFindings(t *testing.T) {
	h := newHarness(t)
	plan, err := UpPlan(context.Background(), h.deps())
	if err != nil {
		t.Fatalf("UpPlan: %v", err)
	}
	if !slices.Equal(plan.Steps, upStepIDs) {
		t.Errorf("Steps = %q; want %q", plan.Steps, upStepIDs)
	}
	if plan.Inventory.InfraID != model.PreviewInfraID || len(plan.Inventory.Nodes) != 3 {
		t.Errorf("Inventory = %+v; want the 3-master preview", plan.Inventory)
	}
	if len(plan.Findings) != 0 {
		t.Errorf("Findings = %+v; want none", plan.Findings)
	}
	if exists(workspace.ClusterDir(h.root)) || len(h.fake.Calls) != 0 {
		t.Errorf("plan wrote: cluster/ %v, calls %q", exists(workspace.ClusterDir(h.root)), h.fake.Calls)
	}

	h.probe.api = h.probe.apps
	plan, err = UpPlan(context.Background(), h.deps())
	if err != nil {
		t.Fatalf("UpPlan: %v", err)
	}
	if len(plan.Findings) != 2 || plan.Findings[0].Check != "dns" || plan.Findings[0].Severity != proxmox.SeverityFail {
		t.Errorf("Findings = %+v; want two dns failures", plan.Findings)
	}
}
