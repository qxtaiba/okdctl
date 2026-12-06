package engine

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/qxtaiba/okdctl/internal/agent"
	"github.com/qxtaiba/okdctl/internal/errtypes"
	"github.com/qxtaiba/okdctl/internal/model"
	"github.com/qxtaiba/okdctl/internal/proxmox"
	"github.com/qxtaiba/okdctl/internal/proxmox/proxmoxtest"
	"github.com/qxtaiba/okdctl/internal/steps"
	"github.com/qxtaiba/okdctl/internal/workspace"
)

const (
	worker0   = "minimal-worker0"
	emptyList = `{"items":[]}`
	nodeUser  = "system:node:"
	csrFirst  = "csr-first"
	csrSecond = "csr-second"
)

var (
	masterNames  = []string{"minimal-master0", "minimal-master1", "minimal-master2"}
	applyStepIDs = []string{
		"preflight", "ensure-tools", "reconfigure:" + worker0, "grow:" + worker0,
		"render-join", "build-join-iso", "upload-join-iso", "create-vms", "start-vms", "monitor-join", "detach-join-media",
		"power-cycle:" + worker0, "hook:" + worker0,
	}
	shortPoll = pollTimings{
		settleEvery: 5 * time.Millisecond, settleBudget: 60 * time.Millisecond,
		healthEvery: 5 * time.Millisecond, healthBudget: 60 * time.Millisecond,
		csrEvery: 5 * time.Millisecond, joinBudget: 5 * time.Second,
		stopEvery: 5 * time.Millisecond, stopBudget: 5 * time.Second,
		readyEvery: 5 * time.Millisecond, readyBudget: 5 * time.Second,
	}
)

func nodeList(names ...string) string {
	items := make([]string, len(names))
	for i, n := range names {
		items[i] = `{"metadata":{"name":"` + n + `"},"status":{"conditions":[{"type":"Ready","status":"True"}]}}`
	}
	return `{"items":[` + strings.Join(items, ",") + `]}`
}

func nodeCSRPEM(t *testing.T, hostname string) []byte {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: nodeUser + hostname, Organization: []string{"system:nodes"}},
	}, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})
}

func csrList(t *testing.T, name, username, hostname string) string {
	t.Helper()
	item := map[string]any{
		"metadata": map[string]any{"name": name},
		"spec":     map[string]any{"username": username, "request": nodeCSRPEM(t, hostname)},
	}
	b, err := json.Marshal(map[string]any{"items": []any{item}})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func stepIDs(defs []steps.StepDef) []string {
	ids := make([]string, len(defs))
	for i := range defs {
		ids[i] = string(defs[i].ID)
	}
	return ids
}

func itoa(n int) string { return strconv.Itoa(n) }

func mtime(t *testing.T, path string) time.Time {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.ModTime()
}

func (h *harness) synced(t *testing.T) string {
	t.Helper()
	infraID := h.installed(t)
	h.detachISOs()
	h.fixture(t, "nodes", nodeList(masterNames...))
	return infraID
}

func (h *harness) workers(t *testing.T, count int) []model.NodeSpec {
	t.Helper()
	h.cfg.Workers.Count = count
	inv, err := model.Build(h.cfg, h.record(t).InfraID)
	if err != nil {
		t.Fatal(err)
	}
	return inv.Workers()
}

func (h *harness) existing(t *testing.T, n *model.NodeSpec) *proxmoxtest.VM {
	t.Helper()
	spec := vmSpec(n, &h.cfg.Provider.Proxmox, h.record(t).InfraID, "")
	if _, err := h.fake.CreateVM(context.Background(), n.Host, spec); err != nil {
		t.Fatal(err)
	}
	vm := h.fake.VMs[n.VMID]
	vm.Status = "running"
	h.fake.Calls = nil
	return vm
}

// joinFixtures stages the cluster's answers through a join: the first kubelet
// CSR until it is approved, the second until it is, then the node Ready.
func (h *harness) joinFixtures(t *testing.T, name string) {
	t.Helper()
	const bootstrapper = "system:serviceaccount:openshift-machine-config-operator:node-bootstrapper"
	h.fixture(t, "csr.0", csrList(t, csrFirst, bootstrapper, name))
	h.fixture(t, "csr.1", csrList(t, csrSecond, nodeUser+name, name))
	h.fixture(t, "csr", emptyList)
	h.fixture(t, "nodes.2", nodeList(append(slices.Clone(masterNames), name)...))
}

func (h *harness) plan(t *testing.T) *ApplyPlan {
	t.Helper()
	return h.planWith(t, ApplyOptions{})
}

func (h *harness) planWith(t *testing.T, opts ApplyOptions) *ApplyPlan {
	t.Helper()
	p, err := PlanApply(context.Background(), h.deps(), opts)
	if err != nil {
		t.Fatalf("PlanApply: %v", err)
	}
	p.st.poll = shortPoll
	return p
}

func (h *harness) approvals(t *testing.T) []string {
	t.Helper()
	var out []string
	for line := range strings.Lines(h.ocFile(t, "argv")) {
		if _, after, ok := strings.Cut(line, " adm certificate approve "); ok {
			out = append(out, strings.TrimSpace(after))
		}
	}
	return out
}

func TestApply_StepOrder(t *testing.T) {
	h := newHarness(t)
	h.synced(t)
	w := h.workers(t, 3)
	vm := h.existing(t, &w[0])
	vm.Spec.Cores = 1
	vm.Spec.Disks[0].SizeGiB = 50
	h.fixture(t, "nodes", nodeList(append(slices.Clone(masterNames), w[0].Name)...))
	p := h.plan(t)
	if len(p.Refusals) != 0 || !p.Disruptive() {
		t.Fatalf("Refusals = %q, Disruptive = %v", p.Refusals, p.Disruptive())
	}
	if got := stepIDs(p.Steps()); !slices.Equal(got, applyStepIDs) {
		t.Errorf("Steps = %q\nwant %q", got, applyStepIDs)
	}
	if len(h.fake.Calls) != 0 || exists(workspace.JoinDir(h.root)) {
		t.Errorf("Steps wrote: calls %q, join dir %v", h.fake.Calls, exists(workspace.JoinDir(h.root)))
	}
}

func TestApply_JoinCreatesAndCleansUp(t *testing.T) {
	h := newHarness(t)
	infraID := h.synced(t)
	n := &h.workers(t, 1)[0]
	h.joinFixtures(t, n.Name)
	p := h.plan(t)
	if got := kinds(rowNamed(t, p, n.Name)); !slices.Equal(got, []ActionKind{ActCreate, ActJoin}) || p.Disruptive() {
		t.Fatalf("kinds = %v, Disruptive = %v", got, p.Disruptive())
	}
	res, err := Apply(context.Background(), p, false)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	wantRan := []string{"preflight", "ensure-tools", "render-join", "build-join-iso", "upload-join-iso", "create-vms", "start-vms", "monitor-join", "detach-join-media"}
	if !slices.Equal(res.Executed, wantRan) || !slices.Equal(h.rep.started, wantRan) {
		t.Errorf("Executed = %q, started = %q; want %q", res.Executed, h.rep.started, wantRan)
	}
	iso := agent.JoinISOName(infraID, []string{n.Name})
	volID := "local:iso/" + iso
	vm := h.fake.VMs[n.VMID]
	if vm == nil {
		t.Fatalf("vm %d not created", n.VMID)
	}
	if vm.Spec.ISOVolID != volID || vm.Status != "running" || vm.CDROM != "" || vm.Spec.Tag != infraID {
		t.Errorf("vm = %+v; want created with %s, running, no cdrom", vm, volID)
	}
	if slices.ContainsFunc(h.fake.ISOs["pve/local"], func(v proxmox.Volume) bool { return v.VolID == volID }) {
		t.Errorf("join volume still on pve: %v", h.fake.ISOs["pve/local"])
	}
	if exists(workspace.JoinDir(h.root)) {
		t.Error("cluster/join still present")
	}
	wantCalls := []string{"UploadISO pve/local " + iso, "CreateVM " + itoa(n.VMID), "Start " + itoa(n.VMID), "DetachISO " + itoa(n.VMID), "DeleteVolume pve/local " + volID}
	if !slices.Equal(h.fake.Calls, wantCalls) {
		t.Errorf("calls = %q\nwant %q", h.fake.Calls, wantCalls)
	}
	if got := h.approvals(t); !slices.Equal(got, []string{csrFirst, csrSecond}) {
		t.Errorf("approvals = %q; want %q", got, []string{csrFirst, csrSecond})
	}
	argv := h.ocFile(t, "argv")
	wantArgv := []string{
		"adm node-image create --dir " + workspace.JoinDir(h.root) + " --registry-config " + filepath.Join(h.root, "pull-secret.json"),
		"adm node-image monitor --ip-addresses " + n.IP.String(),
	}
	for _, want := range wantArgv {
		if !strings.Contains(argv, want+"\n") {
			t.Errorf("argv lacks %q:\n%s", want, argv)
		}
	}
	if lines := h.rep.progress["monitor-join"]; !slices.Contains(lines, "Node "+n.IP.String()+": Node is Ready") {
		t.Errorf("monitor-join progress = %q; want the monitor's Ready line", lines)
	}
}

func TestApply_JoinResumes(t *testing.T) {
	h := newHarness(t)
	infraID := h.synced(t)
	n := &h.workers(t, 1)[0]
	h.joinFixtures(t, n.Name)
	h.fake.Fail["Start"] = errors.New("hypervisor busy")
	_, err := Apply(context.Background(), h.plan(t), false)
	if err == nil || !strings.Contains(err.Error(), "hypervisor busy") {
		t.Fatalf("Apply = %v; want the start failure", err)
	}
	isoPath := agent.JoinISOPath(h.root, agent.JoinISOName(infraID, []string{n.Name}))
	old := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(isoPath, old, old); err != nil {
		t.Fatal(err)
	}
	before := mtime(t, isoPath)
	creates := len(h.calls("CreateVM "))
	delete(h.fake.Fail, "Start")

	p := h.plan(t)
	if got := kinds(rowNamed(t, p, n.Name)); !slices.Equal(got, []ActionKind{ActJoin}) {
		t.Fatalf("kinds on resume = %v; want join alone", got)
	}
	var during time.Time
	h.rep.onStarted = func(id string) {
		if id == "start-vms" {
			during = mtime(t, isoPath)
		}
	}
	if _, err := Apply(context.Background(), p, false); err != nil {
		t.Fatalf("second Apply: %v", err)
	}
	if got := len(h.calls("CreateVM ")); got != creates {
		t.Errorf("CreateVM calls = %d; want %d", got, creates)
	}
	if !during.Equal(before) {
		t.Errorf("stale iso rebuilt on resume although its vms exist: %v -> %v", before, during)
	}
	if got := h.rep.skipped("already done"); !slices.Equal(got, []string{"build-join-iso", "upload-join-iso", "create-vms"}) {
		t.Errorf("skipped = %q", got)
	}
	if got := h.rep.skipped("no vm to create"); !slices.Equal(got, []string{"preflight"}) {
		t.Errorf("skipped without a create = %q", got)
	}
	if got := h.rep.skipped("vms already exist"); !slices.Equal(got, []string{"render-join"}) {
		t.Errorf("skipped as existing = %q; want render-join", got)
	}
	wantRan := []string{"ensure-tools", "start-vms", "monitor-join", "detach-join-media"}
	if !slices.Equal(h.rep.started, wantRan) {
		t.Errorf("started = %q; want %q", h.rep.started, wantRan)
	}
	if vm := h.fake.VMs[n.VMID]; vm.Status != "running" || vm.CDROM != "" || exists(workspace.JoinDir(h.root)) {
		t.Errorf("vm = %+v, join dir %v", vm, exists(workspace.JoinDir(h.root)))
	}
}

func TestApply_StaleJoinISORebuilt(t *testing.T) {
	h := newHarness(t)
	infraID := h.synced(t)
	n := &h.workers(t, 1)[0]
	h.joinFixtures(t, n.Name)
	iso := agent.JoinISOName(infraID, []string{n.Name})
	path := agent.JoinISOPath(h.root, iso)
	write(t, path, "stale")
	old := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if _, err := Apply(context.Background(), h.plan(t), false); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if res := h.rep.result("build-join-iso"); res == nil || res.Skipped {
		t.Errorf("build-join-iso = %+v; want it rebuilt", res)
	}
	if up := h.calls("UploadISO pve/local " + iso); len(up) != 1 {
		t.Errorf("calls = %q; want one upload of the rebuilt iso", h.fake.Calls)
	}
	if !strings.Contains(h.ocFile(t, "argv"), " adm node-image create ") {
		t.Error("oc adm node-image create did not run")
	}
}

func TestApply_RefusesPlanWithRefusals(t *testing.T) {
	h := newHarness(t)
	h.synced(t)
	n := &h.workers(t, 1)[0]
	vm := h.existing(t, n)
	vm.Spec.Disks[0].SizeGiB = 500
	h.fixture(t, "nodes", nodeList(append(slices.Clone(masterNames), n.Name)...))
	p := h.plan(t)
	if len(p.Refusals) != 1 {
		t.Fatalf("Refusals = %q; want the shrink refusal", p.Refusals)
	}
	if ids := stepIDs(p.Steps()); !slices.Equal(ids, []string{"preflight", "ensure-tools"}) {
		t.Errorf("Steps = %q; want them listed despite the refusal", ids)
	}
	_, err := Apply(context.Background(), p, true)
	var cfgErr *errtypes.ConfigError
	if !errors.As(err, &cfgErr) || !strings.HasPrefix(cfgErr.Msg, "plan has refusals: "+n.Name+": disk scsi0 is 500G") {
		t.Fatalf("Apply = %v; want the refusals error", err)
	}
	if h.rep.started != nil || len(h.fake.Calls) != 0 {
		t.Errorf("started = %q, calls = %q; want nothing run", h.rep.started, h.fake.Calls)
	}
}

func TestApply_NonDisruptiveRunsWithoutYes(t *testing.T) {
	h := newHarness(t)
	infraID := h.synced(t)
	n := &h.workers(t, 1)[0]
	vm := h.existing(t, n)
	vm.OnBoot = false
	vm.Spec.Disks[0].SizeGiB = 50
	h.fixture(t, "nodes", nodeList(append(slices.Clone(masterNames), n.Name)...))
	p := h.plan(t)
	if p.Disruptive() || len(p.Refusals) != 0 {
		t.Fatalf("Disruptive = %v, Refusals = %q", p.Disruptive(), p.Refusals)
	}
	res, err := Apply(context.Background(), p, false)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if want := []string{"ensure-tools", "reconfigure:" + n.Name, "grow:" + n.Name}; !slices.Equal(res.Executed, want) {
		t.Errorf("Executed = %q; want %q", res.Executed, want)
	}
	if got := h.rep.skipped("no vm to create"); !slices.Equal(got, []string{"preflight"}) {
		t.Errorf("skipped = %q; want preflight alone", got)
	}
	if !slices.Equal(vm.Tags, []string{infraID}) || !vm.OnBoot || vm.Spec.Disks[0].SizeGiB != 100 || len(vm.Pending) != 0 {
		t.Errorf("vm = %+v; want the tag kept, onboot, 100G, nothing pending", vm)
	}
	if got := h.rep.progress["reconfigure:"+n.Name]; !slices.Equal(got, []string{"update " + n.Name + ": onboot"}) {
		t.Errorf("reconfigure progress = %q", got)
	}
	if want := []string{"UpdateVM " + itoa(n.VMID), "ResizeDisk " + itoa(n.VMID)}; !slices.Equal(h.fake.Calls, want) {
		t.Errorf("calls = %q; want %q", h.fake.Calls, want)
	}

	if _, err := Apply(context.Background(), p, false); err != nil {
		t.Fatalf("Apply again: %v", err)
	}
	if got := h.rep.skipped("already done"); !slices.Equal(got, []string{"reconfigure:" + n.Name, "grow:" + n.Name}) {
		t.Errorf("skipped on re-run = %q", got)
	}
}

func TestApply_DisruptiveNeedsYes(t *testing.T) {
	h := newHarness(t)
	h.synced(t)
	n := &h.workers(t, 1)[0]
	vm := h.existing(t, n)
	vm.Spec.Cores = 1
	h.fixture(t, "nodes", nodeList(append(slices.Clone(masterNames), n.Name)...))
	p := h.plan(t)
	if !p.Disruptive() {
		t.Fatal("plan not disruptive")
	}
	_, err := Apply(context.Background(), p, false)
	var pending *errtypes.PendingError
	if !errors.As(err, &pending) || !strings.Contains(err.Error(), "re-run with --yes to proceed") {
		t.Fatalf("Apply = %v; want the pending verdict with the --yes hint", err)
	}
	if h.rep.started != nil || len(h.fake.Calls) != 0 {
		t.Errorf("started = %q, calls = %q; want nothing run", h.rep.started, h.fake.Calls)
	}

	if _, err := Apply(context.Background(), p, true); err != nil {
		t.Fatalf("Apply with yes: %v", err)
	}
	if want := []string{"ensure-tools", "reconfigure:" + n.Name, "power-cycle:" + n.Name}; !slices.Equal(h.rep.started, want) {
		t.Errorf("started = %q; want %q", h.rep.started, want)
	}
	if len(vm.Pending) != 0 || vm.Spec.Cores != 2 {
		t.Errorf("vm = %+v; want the cores applied by the power cycle", vm)
	}

	if _, err := Apply(context.Background(), p, true); err != nil {
		t.Fatalf("Apply once more: %v", err)
	}
	if got := h.rep.skipped("already done"); !slices.Equal(got, []string{"reconfigure:" + n.Name, "power-cycle:" + n.Name}) {
		t.Errorf("skipped = %q; want the reconfigure and the cycle", got)
	}
	if got := h.calls("UpdateVM "); len(got) != 1 {
		t.Errorf("calls = %q; want one UpdateVM", h.fake.Calls)
	}
}

func TestApply_ResumeEjectsAfterTheBatchJoins(t *testing.T) {
	h := newHarness(t)
	infraID := h.synced(t)
	w := h.workers(t, 2)
	ready, joining := &w[0], &w[1]
	volID := "local:iso/" + agent.JoinISOName(infraID, []string{ready.Name, joining.Name})
	for _, n := range []*model.NodeSpec{ready, joining} {
		h.existing(t, n).CDROM = volID
	}
	h.fake.ISOs["pve/local"] = append(h.fake.ISOs["pve/local"], proxmox.Volume{VolID: volID, Size: 13})
	h.fixture(t, "nodes", nodeList(append(slices.Clone(masterNames), ready.Name)...))
	h.joinFixtures(t, joining.Name)
	h.fixture(t, "nodes.2", nodeList(append(slices.Clone(masterNames), ready.Name, joining.Name)...))
	p := h.plan(t)
	if got := kinds(rowNamed(t, p, ready.Name)); !slices.Equal(got, []ActionKind{ActEject}) {
		t.Fatalf("%s kinds = %v; want eject", ready.Name, got)
	}
	if got := kinds(rowNamed(t, p, joining.Name)); !slices.Equal(got, []ActionKind{ActJoin}) {
		t.Fatalf("%s kinds = %v; want join", joining.Name, got)
	}
	if _, err := Apply(context.Background(), p, false); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	wantCalls := []string{"DetachISO " + itoa(ready.VMID), "DetachISO " + itoa(joining.VMID), "DeleteVolume pve/local " + volID}
	if !slices.Equal(h.fake.Calls, wantCalls) {
		t.Errorf("calls = %q\nwant %q", h.fake.Calls, wantCalls)
	}
	if strings.Contains(h.ocFile(t, "argv"), " adm node-image create ") {
		t.Error("oc adm node-image create ran although every vm exists")
	}
	if got := h.rep.skipped("vms already exist"); !slices.Equal(got, []string{"render-join"}) {
		t.Errorf("skipped as existing = %q; want render-join", got)
	}
	if got := h.rep.skipped("already done"); !slices.Equal(got, []string{"build-join-iso", "upload-join-iso", "create-vms", "start-vms"}) {
		t.Errorf("skipped = %q", got)
	}
	if wantRan := []string{"ensure-tools", "eject:" + ready.Name, "monitor-join", "detach-join-media"}; !slices.Equal(h.rep.started, wantRan) {
		t.Errorf("started = %q; want %q", h.rep.started, wantRan)
	}
	if got := h.approvals(t); !slices.Equal(got, []string{csrFirst, csrSecond}) {
		t.Errorf("approvals = %q; want %q", got, []string{csrFirst, csrSecond})
	}
	if len(h.fake.ISOs["pve/local"]) != 1 || exists(workspace.JoinDir(h.root)) {
		t.Errorf("join media left behind: pve %v, join dir %v", h.fake.ISOs["pve/local"], exists(workspace.JoinDir(h.root)))
	}
}

func TestApply_EjectsLeftoverJoinISO(t *testing.T) {
	h := newHarness(t)
	infraID := h.synced(t)
	n := &h.workers(t, 1)[0]
	vm := h.existing(t, n)
	iso := agent.JoinISOName(infraID, []string{n.Name})
	volID := "local:iso/" + iso
	vm.CDROM = volID
	h.fake.ISOs["pve/local"] = append(h.fake.ISOs["pve/local"], proxmox.Volume{VolID: volID, Size: 13})
	write(t, agent.JoinISOPath(h.root, iso), "fake join iso")
	h.fixture(t, "nodes", nodeList(append(slices.Clone(masterNames), n.Name)...))
	p := h.plan(t)
	if got := kinds(rowNamed(t, p, n.Name)); !slices.Equal(got, []ActionKind{ActEject}) {
		t.Fatalf("kinds = %v; want eject", got)
	}
	res, err := Apply(context.Background(), p, false)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if want := []string{"ensure-tools", "eject:" + n.Name}; !slices.Equal(res.Executed, want) {
		t.Errorf("Executed = %q; want %q", res.Executed, want)
	}
	if want := []string{"DetachISO " + itoa(n.VMID), "DeleteVolume pve/local " + volID}; vm.CDROM != "" || !slices.Equal(h.fake.Calls, want) {
		t.Errorf("cdrom = %q, calls = %q; want %q", vm.CDROM, h.fake.Calls, want)
	}
	if slices.ContainsFunc(h.fake.ISOs["pve/local"], func(v proxmox.Volume) bool { return v.VolID == volID }) || exists(workspace.JoinDir(h.root)) {
		t.Errorf("join media left behind: pve %v, join dir %v", h.fake.ISOs["pve/local"], exists(workspace.JoinDir(h.root)))
	}

	if _, err := Apply(context.Background(), p, false); err != nil {
		t.Fatalf("Apply again: %v", err)
	}
	if got := h.rep.skipped("already done"); !slices.Equal(got, []string{"eject:" + n.Name}) {
		t.Errorf("skipped on re-run = %q; want the eject", got)
	}
}
