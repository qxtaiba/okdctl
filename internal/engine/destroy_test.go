package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/qxtaiba/okdctl/internal/model"
	"github.com/qxtaiba/okdctl/internal/proxmox"
	"github.com/qxtaiba/okdctl/internal/proxmox/proxmoxtest"
	"github.com/qxtaiba/okdctl/internal/workspace"
)

const (
	callListVMs   = "ListVMs"
	callDeleteVM  = "DeleteVM "
	foreignVolume = "local:iso/debian.iso"
)

var destroyStepIDs = []string{"stop-vms", "delete-vms", "delete-isos", "delete-workspace"}

// listingDriver records every ListVMs beside the fake's mutating calls and,
// once a VM has been deleted, answers the listing with an error.
type listingDriver struct {
	*proxmoxtest.Fake
	failAfterDeletes bool
}

func (l *listingDriver) ListVMs(ctx context.Context) ([]proxmox.VMSummary, error) {
	if l.failAfterDeletes && l.calls(callDeleteVM) > 0 {
		return nil, errors.New("api gone")
	}
	vms, err := l.Fake.ListVMs(ctx)
	l.Calls = append(l.Calls, callListVMs)
	return vms, err
}

func (l *listingDriver) calls(prefix string) int {
	n := 0
	for _, c := range l.Calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func (h *harness) destroyDeps(failAfterDeletes bool) (*Deps, *listingDriver) {
	d := h.deps()
	ld := &listingDriver{Fake: h.fake, failAfterDeletes: failAfterDeletes}
	d.Driver = ld
	return d, ld
}

func (h *harness) tagged(t *testing.T, infraID string) {
	t.Helper()
	inv, err := model.Build(h.cfg, infraID)
	if err != nil {
		t.Fatal(err)
	}
	for i := range inv.Nodes {
		n := &inv.Nodes[i]
		if _, err := h.fake.CreateVM(context.Background(), n.Host, vmSpec(n, &h.cfg.Provider.Proxmox, infraID, "")); err != nil {
			t.Fatal(err)
		}
	}
	h.fake.Calls = nil
}

func (h *harness) stray(t *testing.T, vmid int, name string, tags ...string) {
	t.Helper()
	spec := proxmox.VMSpec{VMID: vmid, Name: name, Tag: tags[0], Cores: 2, MemoryMiB: 2048}
	if _, err := h.fake.CreateVM(context.Background(), "pve", spec); err != nil {
		t.Fatal(err)
	}
	h.fake.VMs[vmid].Tags = tags
	h.fake.Calls = nil
}

func (h *harness) planDestroy(t *testing.T, d *Deps) *DestroyPlan {
	t.Helper()
	p, err := PlanDestroy(context.Background(), d)
	if err != nil {
		t.Fatalf("PlanDestroy: %v", err)
	}
	return p
}

func (h *harness) volumes() []string {
	var ids []string
	for _, v := range h.fake.ISOs["pve/local"] {
		ids = append(ids, v.VolID)
	}
	return ids
}

func TestDestroy_RemovesEverythingRecordLast(t *testing.T) {
	h := newHarness(t)
	infraID := h.installed(t)
	joinVolume := "local:iso/okd-" + infraID + "-join-deadbeef.iso"
	h.fake.ISOs["pve/local"] = append(h.fake.ISOs["pve/local"], proxmox.Volume{VolID: joinVolume}, proxmox.Volume{VolID: foreignVolume})
	write(t, filepath.Join(workspace.JoinDir(h.root), "nodes-config.yaml"), "nodes")

	d, ld := h.destroyDeps(true)
	plan := h.planDestroy(t, d)
	if plan.Cluster != "minimal" || plan.InfraID != infraID || len(plan.VMs) != 3 || plan.Empty() {
		t.Fatalf("plan = %+v; want 3 vms of %s", plan, infraID)
	}
	wantVolumes := []string{"local:iso/okd-" + infraID + "-agent.iso on pve", joinVolume + " on pve"}
	if !slices.Equal(plan.Volumes, wantVolumes) {
		t.Errorf("plan volumes = %q; want %q", plan.Volumes, wantVolumes)
	}
	if want := []string{workspace.ClusterDir(h.root)}; !slices.Equal(plan.Paths, want) {
		t.Errorf("plan paths = %q; want %q", plan.Paths, want)
	}

	err := Destroy(context.Background(), plan)
	if err == nil || !strings.Contains(err.Error(), "api gone") {
		t.Fatalf("Destroy = %v; want the listing failure", err)
	}
	if !slices.Equal(h.rep.started, destroyStepIDs) {
		t.Errorf("started = %q; want %q", h.rep.started, destroyStepIDs)
	}
	if len(h.fake.VMs) != 0 || ld.calls("Stop ") != 3 || ld.calls(callDeleteVM) != 3 {
		t.Errorf("vms = %d, calls = %q; want every vm stopped then deleted", len(h.fake.VMs), ld.Calls)
	}
	if got := h.volumes(); !slices.Equal(got, []string{foreignVolume}) {
		t.Errorf("volumes = %q; want only %s", got, foreignVolume)
	}
	if exists(workspace.KubeconfigPath(h.root)) || exists(workspace.ISOPath(h.root)) || exists(workspace.JoinDir(h.root)) {
		t.Error("cluster/ entries survived the failed listing")
	}
	if !exists(workspace.RecordPath(h.root)) {
		t.Fatal("record removed although the listing failed")
	}

	d, ld = h.destroyDeps(false)
	plan = h.planDestroy(t, d)
	if len(plan.VMs) != 0 || len(plan.Volumes) != 0 || plan.Empty() {
		t.Fatalf("resume plan = %+v; want cluster/ alone", plan)
	}
	if err := Destroy(context.Background(), plan); err != nil {
		t.Fatalf("second Destroy: %v", err)
	}
	if got := h.rep.skipped("already done"); !slices.Equal(got, destroyStepIDs[:3]) {
		t.Errorf("skipped = %q; want %q", got, destroyStepIDs[:3])
	}
	if exists(workspace.ClusterDir(h.root)) {
		t.Error("cluster/ survived")
	}
	if ld.calls(callDeleteVM) != 3 || ld.Calls[len(ld.Calls)-1] != callListVMs {
		t.Errorf("calls = %q; want the record check listing after every delete", ld.Calls)
	}
}

func TestDestroy_FailClosed(t *testing.T) {
	h := newHarness(t)
	h.installed(t)
	h.fake.Fail["ListVMs"] = errors.New("api down")
	_, err := PlanDestroy(context.Background(), h.deps())
	if err == nil || !strings.Contains(err.Error(), "list vms: api down") {
		t.Fatalf("PlanDestroy = %v; want the listing failure", err)
	}
	if len(h.fake.Calls) != 0 || len(h.fake.VMs) != 3 || !exists(workspace.RecordPath(h.root)) {
		t.Errorf("calls = %q, vms = %d; want nothing touched", h.fake.Calls, len(h.fake.VMs))
	}
}

func TestDestroy_NoRecordUsesTheOneTag(t *testing.T) {
	h := newHarness(t)
	const infraID = "minimal-abc123"
	h.tagged(t, infraID)
	h.stray(t, otherVMID, "other", "lab-abc123", "minimal-worker0")

	plan := h.planDestroy(t, h.deps())
	if plan.InfraID != infraID || len(plan.VMs) != 3 || len(plan.Paths) != 0 {
		t.Fatalf("plan = %+v; want the three vms of %s", plan, infraID)
	}
	if err := Destroy(context.Background(), plan); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	if len(h.fake.VMs) != 1 || h.fake.VMs[otherVMID] == nil {
		t.Errorf("vms = %v; want the other vm alone", h.fake.VMs)
	}
}

func TestDestroy_NoRecordSeveralTagsRefused(t *testing.T) {
	h := newHarness(t)
	h.tagged(t, "minimal-aaaaaa")
	h.stray(t, otherVMID, "other", "minimal-bbbbbb")

	_, err := PlanDestroy(context.Background(), h.deps())
	if !errors.Is(err, ErrAmbiguousTag) {
		t.Fatalf("PlanDestroy = %v; want ErrAmbiguousTag", err)
	}
	if !strings.Contains(err.Error(), "minimal-aaaaaa, minimal-bbbbbb") {
		t.Errorf("error = %q; want both tags named", err)
	}
	if len(h.fake.Calls) != 0 || len(h.fake.VMs) != 4 {
		t.Errorf("calls = %q, vms = %d; want nothing touched", h.fake.Calls, len(h.fake.VMs))
	}
}

func TestDestroy_NothingToDestroy(t *testing.T) {
	h := newHarness(t)
	h.stray(t, otherVMID, "other", "lab-abc123")

	plan := h.planDestroy(t, h.deps())
	if !plan.Empty() || plan.InfraID != "" {
		t.Fatalf("plan = %+v; want empty", plan)
	}
	if err := Destroy(context.Background(), plan); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	if len(h.fake.Calls) != 0 || len(h.fake.VMs) != 1 {
		t.Errorf("calls = %q, vms = %d; want nothing touched", h.fake.Calls, len(h.fake.VMs))
	}
}

func TestDestroy_LeavesHandoffAndBin(t *testing.T) {
	h := newHarness(t)
	h.installed(t)
	keep := []string{
		filepath.Join(workspace.HandoffManifestsDir(h.root), "cm.yaml"),
		filepath.Join(workspace.HandoffSecretsDir(h.root), "s.yaml"),
		filepath.Join(workspace.BackupsDir(h.root), "2026", "etcd.db"),
		workspace.LogPath(h.root),
		workspace.EnvPath(h.root),
	}
	for _, p := range keep {
		write(t, p, "keep")
	}

	if err := Destroy(context.Background(), h.planDestroy(t, h.deps())); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	keep = append(keep, filepath.Join(workspace.BinDir(h.root), "oc"), filepath.Join(h.root, workspace.ConfigFile))
	for _, p := range keep {
		if !exists(p) {
			t.Errorf("%s removed", p)
		}
	}
	if exists(workspace.ClusterDir(h.root)) {
		t.Error("cluster/ survived")
	}
	entries, err := os.ReadDir(h.root)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	want := []string{"backups", "bin", "handoff", "id.pub", "oc-fixtures", "okdctl.env", "okdctl.log", "okdctl.yaml", "pull-secret.json"}
	if !slices.Equal(names, want) {
		t.Errorf("root entries = %q; want %q", names, want)
	}
}
