package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/spf13/pflag"

	"github.com/qxtaiba/okdctl/internal/cluster"
	"github.com/qxtaiba/okdctl/internal/config"
	"github.com/qxtaiba/okdctl/internal/credentials"
	"github.com/qxtaiba/okdctl/internal/engine"
	"github.com/qxtaiba/okdctl/internal/errtypes"
	"github.com/qxtaiba/okdctl/internal/model"
	"github.com/qxtaiba/okdctl/internal/proxmox"
	"github.com/qxtaiba/okdctl/internal/proxmox/proxmoxtest"
	"github.com/qxtaiba/okdctl/internal/runlock"
	"github.com/qxtaiba/okdctl/internal/tui"
	"github.com/qxtaiba/okdctl/internal/workspace"
)

const testInfraID = "minimal-9f3a1c"

var applyColumns = []string{"NODE", "SPEC", "PROXMOX", "KUBERNETES", "ACTION"}

type cmdHarness struct {
	errOut   bytes.Buffer
	deps     *engine.Deps
	fake     *proxmoxtest.Fake
	applied  *engine.ApplyPlan
	yes      bool
	opts     engine.ApplyOptions
	destroy  *engine.DestroyPlan
	lockHeld bool
}

func newCmdHarness(t *testing.T) *cmdHarness {
	t.Helper()
	resetLoggingState(t)
	tui.SetColorProfileFor(&bytes.Buffer{})
	t.Chdir(t.TempDir())
	if err := config.NewLoader().Save(config.MinimalConfig(), "okdctl.yaml"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PROXMOX_VE_API_TOKEN", doctorToken)
	h := &cmdHarness{fake: proxmoxtest.New()}
	origPlanApply, origApply, origPlanDestroy, origDestroy, origStatus, origOpen := runPlanApply, runApply, runPlanDestroy, runDestroy, runReadStatus, openDriver
	prevQuiet, prevVerbose, prevNoColor, prevNoMotion := logQuiet, logVerbose, noColor, noMotion
	openDriver = func(*credentials.ProxmoxCredentials) (proxmox.Driver, error) { return h.fake, nil }
	t.Cleanup(func() {
		runPlanApply, runApply, runPlanDestroy, runDestroy, runReadStatus, openDriver = origPlanApply, origApply, origPlanDestroy, origDestroy, origStatus, origOpen
		rootCmd.SetOut(nil)
		rootCmd.SetErr(nil)
		rootCmd.SetArgs(nil)
		cfgFile = "okdctl.yaml"
		applyDryRun, applyYes, applyPrune = false, false, ""
		destroyDryRun, destroyYes, destroyConfirm = false, false, ""
		nodeDryRun, nodeYes, nodeCount, nodeCPU, nodeMemoryMiB, nodeDisks = false, false, 1, 0, 0, nil
		nodeResizeCmd.Flags().VisitAll(func(f *pflag.Flag) { f.Changed = false })
		statusOutput = tui.FormatText
		logQuiet, logVerbose, noColor, noMotion = prevQuiet, prevVerbose, prevNoColor, prevNoMotion
		loggingConfigured, startLogged, startBookendMutates = false, false, false
		runLogSink = nil
		tui.SetColorProfileFor(&bytes.Buffer{})
	})
	runPlanApply = func(ctx context.Context, d *engine.Deps, opts engine.ApplyOptions) (*engine.ApplyPlan, error) {
		h.deps, h.opts = d, opts
		return engine.PlanApply(ctx, d, opts)
	}
	runApply = func(_ context.Context, p *engine.ApplyPlan, yes bool) (*engine.ApplyResult, error) {
		h.applied, h.yes = p, yes
		h.lockHeld = lockBusy(h.deps.Root)
		return &engine.ApplyResult{Executed: []string{"ensure-tools", "power-cycle:minimal-master0"}}, nil
	}
	runPlanDestroy = func(_ context.Context, d *engine.Deps) (*engine.DestroyPlan, error) {
		h.deps = d
		return destroyPlanFixture(), nil
	}
	runDestroy = func(_ context.Context, p *engine.DestroyPlan) error {
		h.destroy = p
		h.lockHeld = lockBusy(h.deps.Root)
		return nil
	}
	runReadStatus = func(_ context.Context, d *engine.Deps) (*engine.Status, error) {
		h.deps = d
		return statusFixture(t, true), nil
	}
	return h
}

func lockBusy(root string) bool {
	l, err := runlock.Acquire(root, "probe")
	if err == nil {
		l.Release()
	}
	return err != nil
}

func (h *cmdHarness) run(t *testing.T, args ...string) (string, error) {
	t.Helper()
	h.errOut.Reset()
	var out bytes.Buffer
	rootCmd.SetOut(&out)
	rootCmd.SetErr(&h.errOut)
	rootCmd.SetArgs(append([]string{"--config", "okdctl.yaml", "--quiet"}, args...))
	err := rootCmd.Execute()
	return out.String(), err
}

func (h *cmdHarness) planStub(plan *engine.ApplyPlan) {
	runPlanApply = func(_ context.Context, d *engine.Deps, opts engine.ApplyOptions) (*engine.ApplyPlan, error) {
		h.deps, h.opts = d, opts
		return plan, nil
	}
}

func inventory(t *testing.T) model.Inventory {
	t.Helper()
	inv, err := model.Build(config.MinimalConfig(), testInfraID)
	if err != nil {
		t.Fatal(err)
	}
	return inv
}

func (h *cmdHarness) recorded(t *testing.T, withVMs bool) model.Inventory {
	t.Helper()
	cfg := config.MinimalConfig()
	inv := inventory(t)
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	rec := &model.Record{InfraID: testInfraID, Cluster: cfg.Cluster.Name, Domain: cfg.Cluster.Domain, Created: time.Now(), Release: cfg.Distribution.Version}
	if err := model.SaveRecord(workspace.RecordPath(cwd), rec); err != nil {
		t.Fatal(err)
	}
	if !withVMs {
		return inv
	}
	px := &cfg.Provider.Proxmox
	for i := range inv.Nodes {
		n := &inv.Nodes[i]
		disks := make([]proxmox.DiskSpec, len(n.Disks))
		for j, d := range n.Disks {
			disks[j] = proxmox.DiskSpec{Slot: "scsi" + strconv.Itoa(j), Storage: d.Storage, SizeGiB: d.SizeGiB, Serial: d.Serial}
		}
		spec := proxmox.VMSpec{
			VMID: n.VMID, Name: n.Name, CPUType: px.CPUType, Cores: n.CPU, MemoryMiB: n.MemoryMiB, Disks: disks,
			EFIStorage: px.Storage, MAC: n.MAC, Bridge: px.Bridge, VLAN: px.VLAN, Tag: testInfraID, Pool: px.Pool,
		}
		if _, err := h.fake.CreateVM(context.Background(), n.Host, spec); err != nil {
			t.Fatal(err)
		}
		h.fake.VMs[n.VMID].Status = "running"
	}
	return inv
}

func cyclePlan(t *testing.T) *engine.ApplyPlan {
	t.Helper()
	inv := inventory(t)
	rows := make([]engine.PlanRow, 0, len(inv.Nodes)+1)
	for i := range inv.Nodes {
		n := &inv.Nodes[i]
		r := engine.PlanRow{
			Name: n.Name, Role: n.Role, VMID: n.VMID, Spec: n,
			VM:   &proxmox.VMSummary{VMRef: proxmox.VMRef{Node: n.Host, VMID: n.VMID}, Name: n.Name, Status: "running"},
			Node: &cluster.Node{Name: n.Name, Ready: true},
		}
		if i == 0 {
			r.Actions = []engine.Action{
				{Kind: engine.ActReconfigure, Detail: "cores 4 -> 8"},
				{Kind: engine.ActPowerCycle, Detail: "etcd gate before and after", Disruptive: true},
			}
		}
		rows = append(rows, r)
	}
	rows = append(rows, engine.PlanRow{
		Name: "minimal-worker3", VMID: 6103,
		VM:      &proxmox.VMSummary{VMRef: proxmox.VMRef{Node: "pve", VMID: 6103}, Name: "minimal-worker3"},
		Node:    &cluster.Node{Name: "minimal-worker3"},
		Actions: []engine.Action{{Kind: engine.ActUnmanaged}},
	})
	return &engine.ApplyPlan{
		Cluster: "minimal", InfraID: testInfraID, ClusterUp: true, Rows: rows,
		Disruptions: []string{"minimal-master0 power-cycle (etcd gate before and after)"},
	}
}

func refusedPlan(t *testing.T) *engine.ApplyPlan {
	t.Helper()
	p := cyclePlan(t)
	p.Rows[1].Actions = []engine.Action{{Kind: engine.ActRefuse, Detail: "net0.mac is 02:aa, spec says 02:bb; identity"}}
	p.Refusals = []string{"minimal-master1: net0.mac is 02:aa, spec says 02:bb; identity"}
	return p
}

func assertContains(t *testing.T, out string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(out, want) {
			t.Errorf("stdout missing %q:\n%s", want, out)
		}
	}
}

func assertExit(t *testing.T, err error, want int) {
	t.Helper()
	if got := exitCodeFor(err); got != want {
		t.Fatalf("err = %T %v (exit %d), want exit %d", err, err, got, want)
	}
}

func TestApply_DryRunPrintsTableAndExits7(t *testing.T) {
	h := newCmdHarness(t)
	inv := h.recorded(t, true)
	h.fake.VMs[inv.Nodes[0].VMID].Spec.Disks[0].SizeGiB -= 20
	out, err := h.run(t, "apply", "--dry-run")
	var pending *errtypes.PendingError
	if !errors.As(err, &pending) {
		t.Fatalf("err = %T %v, want *errtypes.PendingError", err, err)
	}
	assertExit(t, err, 7)
	if h.deps == nil || h.deps.Driver != h.fake || h.applied != nil {
		t.Fatalf("deps = %+v applied = %v, want the fake driver and no run", h.deps, h.applied)
	}
	lines := strings.Split(out, "\n")
	if want := "apply cluster minimal (infra " + testInfraID + "); 3 vms observed, cluster api unreachable"; lines[0] != want {
		t.Errorf("line 0 = %q, want %q", lines[0], want)
	}
	if got := strings.Fields(lines[1]); !reflect.DeepEqual(got, applyColumns) {
		t.Errorf("header = %v, want %v", got, applyColumns)
	}
	assertContains(t, out, "minimal-master0", "grow (filesystem grows at node resize, slice 5)", "\nSTEPS\n  preflight\n  ensure-tools\n  grow:minimal-master0\n")
	if strings.Contains(out, "refused:") || strings.Contains(out, "disruption:") || strings.Contains(out, "nothing to change") {
		t.Errorf("stdout carries a section a grow-only plan has no use for:\n%s", out)
	}
}

func TestApply_DryRunEmptyExits0(t *testing.T) {
	h := newCmdHarness(t)
	h.recorded(t, true)
	out, err := h.run(t, "apply", "--dry-run")
	if err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	assertContains(t, out, "3 vms observed", "\nnothing to change\n", "\nSTEPS\n  preflight\n  ensure-tools\n")
	if h.applied != nil {
		t.Fatal("dry run reached the apply seam")
	}
}

func TestApply_RefusalExits2(t *testing.T) {
	t.Run("dry run prints the refusals after the table", func(t *testing.T) {
		h := newCmdHarness(t)
		h.recorded(t, false)
		out, err := h.run(t, "apply", "--dry-run")
		var ce *errtypes.ConfigError
		if !errors.As(err, &ce) {
			t.Fatalf("err = %T %v, want *errtypes.ConfigError", err, err)
		}
		assertExit(t, err, 2)
		assertContains(t, out, "0 vms observed", "refuse: cluster api unreachable; join needs it",
			"\nrefused: minimal-master0: cluster api unreachable; join needs it\n", "\nSTEPS\n")
	})

	t.Run("plain apply stops before the engine", func(t *testing.T) {
		h := newCmdHarness(t)
		h.planStub(refusedPlan(t))
		out, err := h.run(t, "apply", "--yes")
		assertExit(t, err, 2)
		if h.applied != nil {
			t.Fatal("refused plan reached the apply seam")
		}
		assertContains(t, out, "refused: minimal-master1: net0.mac is 02:aa, spec says 02:bb; identity")
		if strings.Contains(out, "STEPS") {
			t.Errorf("plain apply printed the step list:\n%s", out)
		}
	})
}

func TestApply_DisruptiveNeedsYes(t *testing.T) {
	h := newCmdHarness(t)
	h.planStub(cyclePlan(t))
	out, err := h.run(t, "apply")
	var pending *errtypes.PendingError
	if !errors.As(err, &pending) {
		t.Fatalf("err = %T %v, want *errtypes.PendingError", err, err)
	}
	assertExit(t, err, 7)
	if d, _ := errtypes.Describe(err); d.Hint != "re-run with --yes to proceed" {
		t.Errorf("hint = %q, want the --yes hint", d.Hint)
	}
	if h.applied != nil {
		t.Fatal("disruptive plan reached the apply seam without --yes")
	}
	assertContains(t, out, "4 vms observed, 3 nodes ready", "reconfigure, power-cycle",
		"\ndisruption: minimal-master0 power-cycle (etcd gate before and after)\n")
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "—") {
			assertContains(t, line, "vm 6103 minimal-worker3", "NotReady", "unmanaged (--prune to remove)")
			if fields := strings.Fields(line); fields[1] != "—" {
				t.Errorf("unmanaged spec column = %q, want —", fields[1])
			}
			return
		}
	}
	t.Errorf("no unmanaged row in:\n%s", out)
}

func TestApply_YesRuns(t *testing.T) {
	h := newCmdHarness(t)
	h.planStub(cyclePlan(t))
	out, err := h.run(t, "apply", "--yes")
	if err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	if h.applied == nil || !h.yes || !h.lockHeld {
		t.Fatalf("applied = %v yes = %v lockHeld = %v, want the plan applied with yes under the lock", h.applied, h.yes, h.lockHeld)
	}
	if !strings.HasSuffix(out, "\napplied 2 steps\n") {
		t.Errorf("stdout = %q, want it to end with the applied count", out)
	}
	assertContains(t, out, "disruption: minimal-master0 power-cycle")
	if _, err := os.Stat(workspace.LogPath(h.deps.Root)); err != nil {
		t.Fatalf("okdctl.log not written under the workspace: %v", err)
	}
}

func TestApply_EmptyPlanRunsNothing(t *testing.T) {
	h := newCmdHarness(t)
	h.planStub(&engine.ApplyPlan{Cluster: "minimal", InfraID: testInfraID, ClusterUp: true})
	out, err := h.run(t, "apply", "--yes")
	if err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	if h.applied != nil {
		t.Fatal("empty plan reached the apply seam")
	}
	if !strings.HasSuffix(out, "\nnothing to change\n") || strings.Contains(out, "applied") || strings.Contains(out, "STEPS") {
		t.Fatalf("stdout = %q, want it to end with the nothing line and run nothing", out)
	}
	if lockBusy(h.deps.Root) {
		t.Fatal("lock still held after an empty apply")
	}
}

func TestApply_PruneFlagForms(t *testing.T) {
	cases := map[string]struct {
		args []string
		want string
	}{
		"absent":    {nil, ""},
		"bare":      {[]string{"--prune"}, "*"},
		"named":     {[]string{"--prune=minimal-worker3"}, "minimal-worker3"},
		"bare last": {[]string{"--yes", "--prune"}, "*"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := newCmdHarness(t)
			h.planStub(&engine.ApplyPlan{Cluster: "minimal", InfraID: testInfraID})
			if _, err := h.run(t, append([]string{"apply"}, tc.args...)...); err != nil {
				t.Fatalf("err = %v, want nil", err)
			}
			if h.opts.Prune != tc.want {
				t.Fatalf("Prune = %q, want %q", h.opts.Prune, tc.want)
			}
		})
	}
}

func TestApplyEngineErrorPassesThroughTyped(t *testing.T) {
	h := newCmdHarness(t)
	runPlanApply = func(context.Context, *engine.Deps, engine.ApplyOptions) (*engine.ApplyPlan, error) {
		return nil, &errtypes.NetworkError{Msg: "list vms: dial tcp: connection refused"}
	}
	out, err := h.run(t, "apply")
	if exitCodeFor(err) != 3 || out != "" {
		t.Fatalf("err = %v (exit %d) stdout = %q, want exit 3 and nothing printed", err, exitCodeFor(err), out)
	}
}
