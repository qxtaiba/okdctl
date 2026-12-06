package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/qxtaiba/okdctl/internal/agent"
	"github.com/qxtaiba/okdctl/internal/cluster"
	"github.com/qxtaiba/okdctl/internal/config"
	"github.com/qxtaiba/okdctl/internal/errtypes"
	"github.com/qxtaiba/okdctl/internal/model"
	"github.com/qxtaiba/okdctl/internal/proxmox"
	"github.com/qxtaiba/okdctl/internal/proxmox/proxmoxtest"
	"github.com/qxtaiba/okdctl/internal/workspace"
)

const (
	planInfraID  = "minimal-0a1b2c"
	notReadyNote = "node not ready (okdctl node replace, slice 5)"
	threeNodes   = `{"items":[` +
		`{"metadata":{"name":"minimal-master0"},"status":{"conditions":[{"type":"Ready","status":"True"}]}},` +
		`{"metadata":{"name":"minimal-master1"},"status":{"conditions":[{"type":"Ready","status":"True"}]}},` +
		`{"metadata":{"name":"minimal-master2"},"status":{"conditions":[{"type":"Ready","status":"True"}]}}]}`
)

// planFixture is a 3+1 inventory whose VMs, configs and Nodes match the spec
// until a test edits them.
type planFixture struct {
	inv model.Inventory
	px  *config.ProxmoxConfig
	obs Observation
}

func newPlanFixture(t *testing.T) *planFixture {
	t.Helper()
	cfg := config.MinimalConfig()
	cfg.Workers.Count = 1
	cfg.Workers.Disks = append(cfg.Workers.Disks, config.DiskSpec{SizeGiB: 200})
	inv, err := model.Build(cfg, planInfraID)
	if err != nil {
		t.Fatal(err)
	}
	f := &planFixture{inv: inv, px: &cfg.Provider.Proxmox, obs: Observation{
		Configs: map[int]proxmox.VMConfig{}, Pending: map[int][]proxmox.Pending{}, ClusterUp: true,
	}}
	fake := proxmoxtest.New()
	ctx := context.Background()
	for i := range inv.Nodes {
		n := &inv.Nodes[i]
		if _, err := fake.CreateVM(ctx, n.Host, vmSpec(n, f.px, planInfraID, "")); err != nil {
			t.Fatal(err)
		}
		fake.VMs[n.VMID].Status = "running"
		c, err := fake.VMConfig(ctx, proxmox.VMRef{Node: n.Host, VMID: n.VMID})
		if err != nil {
			t.Fatal(err)
		}
		f.obs.Configs[n.VMID] = c
		f.obs.Nodes = append(f.obs.Nodes, cluster.Node{Name: n.Name, Ready: true, Roles: []string{string(n.Role)}})
	}
	if f.obs.VMs, err = fake.ListVMs(ctx); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *planFixture) spec(t *testing.T, name string) *model.NodeSpec {
	t.Helper()
	i := slices.IndexFunc(f.inv.Nodes, func(n model.NodeSpec) bool { return n.Name == name })
	if i < 0 {
		t.Fatalf("no node %s", name)
	}
	return &f.inv.Nodes[i]
}

func (f *planFixture) edit(t *testing.T, name string, fn func(*proxmox.VMConfig)) {
	t.Helper()
	vmid := f.spec(t, name).VMID
	c := f.obs.Configs[vmid]
	fn(&c)
	f.obs.Configs[vmid] = c
}

func (f *planFixture) workerDisk(t *testing.T, slot string, sizeGiB int) {
	t.Helper()
	f.edit(t, "minimal-worker0", func(c *proxmox.VMConfig) {
		d := c.Disks[slot]
		d.SizeGiB = sizeGiB
		c.Disks[slot] = d
	})
}

// vmGone removes the VM and its Node, as before a create.
func (f *planFixture) vmGone(t *testing.T, name string) {
	t.Helper()
	vmid := f.spec(t, name).VMID
	f.obs.VMs = slices.DeleteFunc(f.obs.VMs, func(vm proxmox.VMSummary) bool { return vm.VMID == vmid })
	delete(f.obs.Configs, vmid)
	f.nodeGone(name)
}

func (f *planFixture) nodeGone(name string) {
	f.obs.Nodes = slices.DeleteFunc(f.obs.Nodes, func(n cluster.Node) bool { return n.Name == name })
}

func (f *planFixture) workerNode(t *testing.T, fn func(*cluster.Node)) {
	t.Helper()
	i := slices.IndexFunc(f.obs.Nodes, func(n cluster.Node) bool { return n.Name == "minimal-worker0" })
	if i < 0 {
		t.Fatal("no worker Node")
	}
	fn(&f.obs.Nodes[i])
}

func (f *planFixture) unmanaged(vmid int, name string) {
	f.obs.VMs = append(f.obs.VMs, proxmox.VMSummary{
		VMRef: proxmox.VMRef{Node: "pve", VMID: vmid}, Type: "qemu", Name: name, Status: "running", Tags: []string{planInfraID},
	})
	f.obs.Configs[vmid] = proxmox.VMConfig{Name: name, Cores: 2, MemoryMiB: 4096, Tags: []string{planInfraID}}
}

func (f *planFixture) plan(opts ApplyOptions) *ApplyPlan {
	rows, disruptions, refusals := planRows(&f.inv, f.px, &f.obs, opts)
	return &ApplyPlan{Cluster: "minimal", InfraID: planInfraID, ClusterUp: f.obs.ClusterUp, Rows: rows, Disruptions: disruptions, Refusals: refusals}
}

func (h *harness) detachISOs() {
	for _, vm := range h.fake.VMs {
		vm.CDROM = ""
	}
}

func rowNamed(t *testing.T, p *ApplyPlan, name string) *PlanRow {
	t.Helper()
	i := slices.IndexFunc(p.Rows, func(r PlanRow) bool { return r.Name == name })
	if i < 0 {
		t.Fatalf("no row %s in %+v", name, p.Rows)
	}
	return &p.Rows[i]
}

func rowVMID(t *testing.T, p *ApplyPlan, vmid int) *PlanRow {
	t.Helper()
	i := slices.IndexFunc(p.Rows, func(r PlanRow) bool { return r.VMID == vmid })
	if i < 0 {
		t.Fatalf("no row with vmid %d in %+v", vmid, p.Rows)
	}
	return &p.Rows[i]
}

func kinds(r *PlanRow) []ActionKind {
	out := make([]ActionKind, len(r.Actions))
	for i := range r.Actions {
		out[i] = r.Actions[i].Kind
	}
	return out
}

func action(t *testing.T, r *PlanRow, kind ActionKind) *Action {
	t.Helper()
	i := slices.IndexFunc(r.Actions, func(a Action) bool { return a.Kind == kind })
	if i < 0 {
		t.Fatalf("row %s has no %s: %+v", r.Name, kind, r.Actions)
	}
	return &r.Actions[i]
}

func TestPlan_Rows(t *testing.T) {
	const worker, master = "minimal-worker0", "minimal-master0"
	cases := []struct {
		name       string
		setup      func(*testing.T, *planFixture)
		opts       ApplyOptions
		row        string
		vmid       int
		kinds      []ActionKind
		detail     map[ActionKind]string
		text       string
		disruption string
		refusal    string
		refusals   int
	}{
		{
			name: "in sync", setup: func(*testing.T, *planFixture) {},
			row: worker, text: "none",
		},
		{
			name:  "spec without vm creates and joins",
			setup: func(t *testing.T, f *planFixture) { f.vmGone(t, worker) },
			row:   worker, kinds: []ActionKind{ActCreate, ActJoin}, text: "create, join",
		},
		{
			name: "spec without vm but a lingering node refused",
			setup: func(t *testing.T, f *planFixture) {
				vmid := f.spec(t, worker).VMID
				f.obs.VMs = slices.DeleteFunc(f.obs.VMs, func(vm proxmox.VMSummary) bool { return vm.VMID == vmid })
				delete(f.obs.Configs, vmid)
			},
			row: worker, kinds: []ActionKind{ActRefuse},
			refusal: "minimal-worker0: node minimal-worker0 exists without its vm; delete the node or run okdctl node replace (slice 5)",
		},
		{
			name: "cores diff reconfigures and power-cycles",
			setup: func(t *testing.T, f *planFixture) {
				f.edit(t, worker, func(c *proxmox.VMConfig) { c.Cores = 1 })
			},
			row: worker, kinds: []ActionKind{ActReconfigure, ActPowerCycle},
			detail:     map[ActionKind]string{ActReconfigure: "cores 1 -> 2", ActPowerCycle: "drain first"},
			text:       "reconfigure, power-cycle",
			disruption: "minimal-worker0 power-cycle (drain first)",
		},
		{
			name: "master memory diff carries the etcd gate",
			setup: func(t *testing.T, f *planFixture) {
				f.edit(t, master, func(c *proxmox.VMConfig) { c.MemoryMiB = 8192 })
			},
			row: master, kinds: []ActionKind{ActReconfigure, ActPowerCycle},
			detail:     map[ActionKind]string{ActReconfigure: "memory 8Gi -> 16Gi", ActPowerCycle: "etcd gate before and after"},
			disruption: "minimal-master0 power-cycle (etcd gate before and after)",
		},
		{
			name: "tags and onboot reconfigure alone",
			setup: func(t *testing.T, f *planFixture) {
				f.edit(t, worker, func(c *proxmox.VMConfig) { c.Tags = []string{"other"}; c.OnBoot = false })
			},
			row: worker, kinds: []ActionKind{ActReconfigure},
			detail: map[ActionKind]string{ActReconfigure: "onboot 0 -> 1, tags other -> minimal-0a1b2c;other"},
			text:   "reconfigure",
		},
		{
			name:  "data disk larger in spec grows",
			setup: func(t *testing.T, f *planFixture) { f.workerDisk(t, "scsi1", 120) },
			row:   worker, kinds: []ActionKind{ActGrow},
			detail: map[ActionKind]string{ActGrow: "disk scsi1 120G -> 200G"}, text: "grow",
		},
		{
			name:  "root disk larger in spec grows on proxmox only",
			setup: func(t *testing.T, f *planFixture) { f.workerDisk(t, "scsi0", 50) },
			row:   worker, kinds: []ActionKind{ActGrow},
			detail: map[ActionKind]string{ActGrow: "disk scsi0 50G -> 100G"},
			text:   "grow (filesystem grows at node resize, slice 5)",
		},
		{
			name:  "disk smaller in spec refused",
			setup: func(t *testing.T, f *planFixture) { f.workerDisk(t, "scsi1", 500) },
			row:   worker, kinds: []ActionKind{ActRefuse},
			detail:  map[ActionKind]string{ActRefuse: "disk scsi1 is 500G, spec says 200G; a disk cannot shrink"},
			text:    "refuse: disk scsi1 is 500G, spec says 200G; a disk cannot shrink",
			refusal: "minimal-worker0: disk scsi1 is 500G, spec says 200G; a disk cannot shrink",
		},
		{
			name: "mac differs refused",
			setup: func(t *testing.T, f *planFixture) {
				f.edit(t, worker, func(c *proxmox.VMConfig) { c.MAC = "02:00:00:00:00:01" })
			},
			row: worker, kinds: []ActionKind{ActRefuse}, refusal: "minimal-worker0: net0.mac is 02:00:00:00:00:01, spec says ",
		},
		{
			name: "vlan differs refused",
			setup: func(t *testing.T, f *planFixture) {
				f.edit(t, worker, func(c *proxmox.VMConfig) { c.VLAN = 7 })
			},
			row: worker, kinds: []ActionKind{ActRefuse}, refusal: "minimal-worker0: net0.vlan is 7, spec says 0; identity",
		},
		{
			name: "machine differs refused as a recreate",
			setup: func(t *testing.T, f *planFixture) {
				f.edit(t, worker, func(c *proxmox.VMConfig) { c.Machine = "pc" })
			},
			row: worker, kinds: []ActionKind{ActRefuse}, refusal: "minimal-worker0: machine is pc, spec says q35; needs a recreate",
		},
		{
			name: "join iso left in the cd-rom ejects",
			setup: func(t *testing.T, f *planFixture) {
				f.edit(t, worker, func(c *proxmox.VMConfig) { c.CDROM = "local:iso/okd-minimal-0a1b2c-join-0a1b2c3d.iso" })
			},
			row: worker, kinds: []ActionKind{ActEject},
			detail: map[ActionKind]string{ActEject: "local:iso/okd-minimal-0a1b2c-join-0a1b2c3d.iso"}, text: "eject",
		},
		{
			name: "join iso in the cd-rom without a ready node resumes the join",
			setup: func(t *testing.T, f *planFixture) {
				f.edit(t, worker, func(c *proxmox.VMConfig) { c.CDROM = "local:iso/okd-minimal-0a1b2c-join-0a1b2c3d.iso" })
				f.nodeGone(worker)
			},
			row: worker, kinds: []ActionKind{ActJoin}, text: "join",
		},
		{
			name: "join iso in the cd-rom with the api down refused",
			setup: func(t *testing.T, f *planFixture) {
				f.edit(t, worker, func(c *proxmox.VMConfig) { c.CDROM = "local:iso/okd-minimal-0a1b2c-join-0a1b2c3d.iso" })
				f.obs.ClusterUp, f.obs.Nodes = false, nil
			},
			row: worker, kinds: []ActionKind{ActRefuse}, refusal: "minimal-worker0: cluster api unreachable; join needs it",
		},
		{
			name: "agent iso still attached refused",
			setup: func(t *testing.T, f *planFixture) {
				f.edit(t, worker, func(c *proxmox.VMConfig) {
					c.CDROM = "local:iso/okd-minimal-0a1b2c-agent.iso"
					c.BootOrder = []string{"scsi0", "ide2"}
				})
			},
			row: worker, kinds: []ActionKind{ActRefuse},
			refusal: "minimal-worker0: install media local:iso/okd-minimal-0a1b2c-agent.iso still attached; run okdctl up to finish",
		},
		{
			name: "another cluster's join iso refused",
			setup: func(t *testing.T, f *planFixture) {
				f.edit(t, worker, func(c *proxmox.VMConfig) { c.CDROM = "local:iso/okd-other-9f3a1c-join-0a1b2c3d.iso" })
			},
			row: worker, kinds: []ActionKind{ActRefuse}, refusal: "minimal-worker0: install media local:iso/okd-other-9f3a1c-join-0a1b2c3d.iso still attached",
		},
		{
			name:  "tagged vm without spec is unmanaged",
			setup: func(_ *testing.T, f *planFixture) { f.unmanaged(6150, "minimal-worker5") },
			row:   "minimal-worker5", kinds: []ActionKind{ActUnmanaged}, text: "unmanaged (--prune to remove)",
		},
		{
			name:  "clone named like a spec'd node stays unmanaged without prune",
			setup: func(_ *testing.T, f *planFixture) { f.unmanaged(6150, worker) },
			vmid:  6150, kinds: []ActionKind{ActUnmanaged},
		},
		{
			name:  "clone named like a spec'd node refused under prune",
			setup: func(_ *testing.T, f *planFixture) { f.unmanaged(6150, worker) },
			opts:  ApplyOptions{Prune: pruneAll}, vmid: 6150, kinds: []ActionKind{ActRefuse},
			text:    "refuse: vm 6150 shares the name minimal-worker0 with the spec; prune it by hand",
			refusal: "minimal-worker0: vm 6150 shares the name minimal-worker0 with the spec; prune it by hand",
		},
		{
			name: "two unmanaged vms sharing a name refused under prune by name",
			setup: func(_ *testing.T, f *planFixture) {
				f.unmanaged(6150, "minimal-worker5")
				f.unmanaged(6151, "minimal-worker5")
			},
			opts: ApplyOptions{Prune: "minimal-worker5"}, vmid: 6150, kinds: []ActionKind{ActRefuse},
			refusal:  "minimal-worker5: vm 6150 shares the name minimal-worker5 with vm 6151; prune it by hand",
			refusals: 2,
		},
		{
			name: "node not ready reports",
			setup: func(t *testing.T, f *planFixture) {
				f.workerNode(t, func(n *cluster.Node) { n.Ready = false })
			},
			row: worker, kinds: []ActionKind{ActReport}, detail: map[ActionKind]string{ActReport: notReadyNote},
		},
		{
			name:  "node missing reports",
			setup: func(_ *testing.T, f *planFixture) { f.nodeGone(worker) },
			row:   worker, kinds: []ActionKind{ActReport}, detail: map[ActionKind]string{ActReport: notReadyNote},
		},
		{
			name: "cordoned ready node uncordons without disruption",
			setup: func(t *testing.T, f *planFixture) {
				f.workerNode(t, func(n *cluster.Node) { n.Unschedulable = true })
			},
			row: worker, kinds: []ActionKind{ActPowerCycle}, detail: map[ActionKind]string{ActPowerCycle: "uncordon only"},
			text: "power-cycle (uncordon only)",
		},
		{
			name: "cordoned node not ready waits for ready then uncordons",
			setup: func(t *testing.T, f *planFixture) {
				f.workerNode(t, func(n *cluster.Node) { n.Ready, n.Unschedulable = false, true })
			},
			row: worker, kinds: []ActionKind{ActPowerCycle}, detail: map[ActionKind]string{ActPowerCycle: "wait for ready, then uncordon"},
			text: "power-cycle (wait for ready, then uncordon)",
		},
		{
			name: "cordoned node with a cores diff cycles once",
			setup: func(t *testing.T, f *planFixture) {
				f.workerNode(t, func(n *cluster.Node) { n.Unschedulable = true })
				f.edit(t, worker, func(c *proxmox.VMConfig) { c.Cores = 1 })
			},
			row: worker, kinds: []ActionKind{ActReconfigure, ActPowerCycle},
			detail:     map[ActionKind]string{ActPowerCycle: "drain first"},
			disruption: "minimal-worker0 power-cycle (drain first)",
		},
		{
			name: "node not ready beside another action does not report",
			setup: func(t *testing.T, f *planFixture) {
				f.workerNode(t, func(n *cluster.Node) { n.Ready = false })
				f.workerDisk(t, "scsi1", 120)
			},
			row: worker, kinds: []ActionKind{ActGrow},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newPlanFixture(t)
			tc.setup(t, f)
			p := f.plan(tc.opts)
			var r *PlanRow
			if tc.vmid != 0 {
				r = rowVMID(t, p, tc.vmid)
			} else {
				r = rowNamed(t, p, tc.row)
			}
			if got := kinds(r); !slices.Equal(got, tc.kinds) {
				t.Errorf("kinds = %v; want %v", got, tc.kinds)
			}
			for kind, want := range tc.detail {
				if got := action(t, r, kind).Detail; got != want {
					t.Errorf("%s detail = %q; want %q", kind, got, want)
				}
			}
			if tc.text != "" && r.ActionText() != tc.text {
				t.Errorf("ActionText = %q; want %q", r.ActionText(), tc.text)
			}
			if tc.disruption == "" && (len(p.Disruptions) != 0 || p.Disruptive()) {
				t.Errorf("Disruptions = %q, Disruptive = %v; want none", p.Disruptions, p.Disruptive())
			}
			if tc.disruption != "" && !slices.Equal(p.Disruptions, []string{tc.disruption}) {
				t.Errorf("Disruptions = %q; want %q", p.Disruptions, tc.disruption)
			}
			if tc.refusal == "" && len(p.Refusals) != 0 {
				t.Errorf("Refusals = %q; want none", p.Refusals)
			}
			if tc.refusal != "" && (len(p.Refusals) != max(tc.refusals, 1) || !strings.HasPrefix(p.Refusals[0], tc.refusal)) {
				t.Errorf("Refusals = %q; want %d starting %q", p.Refusals, max(tc.refusals, 1), tc.refusal)
			}
			if tc.refusal != "" && !strings.HasPrefix(r.ActionText(), "refuse: ") {
				t.Errorf("ActionText = %q; want a refusal", r.ActionText())
			}
		})
	}
}

func TestPlan_RowsListInventoryThenUnmanagedByVMID(t *testing.T) {
	f := newPlanFixture(t)
	f.unmanaged(6151, "minimal-worker6")
	f.unmanaged(6150, "minimal-worker5")
	p := f.plan(ApplyOptions{})
	want := []string{"minimal-master0", "minimal-master1", "minimal-master2", "minimal-worker0", "minimal-worker5", "minimal-worker6"}
	var got []string
	for i := range p.Rows {
		got = append(got, p.Rows[i].Name)
	}
	if !slices.Equal(got, want) {
		t.Errorf("rows = %q; want %q", got, want)
	}
	if r := rowNamed(t, p, "minimal-worker5"); r.Spec != nil || r.VM == nil || r.Config == nil || r.VMID != 6150 || r.Role != "" {
		t.Errorf("unmanaged row = %+v; want vm and config without spec", r)
	}
}

func TestPlan_PruneNamedOnly(t *testing.T) {
	f := newPlanFixture(t)
	f.unmanaged(6150, "minimal-worker5")
	f.unmanaged(6151, "minimal-worker6")
	p := f.plan(ApplyOptions{Prune: "minimal-worker6"})
	if got := kinds(rowNamed(t, p, "minimal-worker6")); !slices.Equal(got, []ActionKind{ActPrune}) {
		t.Errorf("worker6 kinds = %v; want prune", got)
	}
	if got := kinds(rowNamed(t, p, "minimal-worker5")); !slices.Equal(got, []ActionKind{ActUnmanaged}) {
		t.Errorf("worker5 kinds = %v; want unmanaged", got)
	}
	if !slices.Equal(p.Disruptions, []string{"minimal-worker6 prune (drain first)"}) || !p.Disruptive() || len(p.Refusals) != 0 {
		t.Errorf("Disruptions = %q, Refusals = %q", p.Disruptions, p.Refusals)
	}

	p = f.plan(ApplyOptions{Prune: "*"})
	for _, name := range []string{"minimal-worker5", "minimal-worker6"} {
		if got := kinds(rowNamed(t, p, name)); !slices.Equal(got, []ActionKind{ActPrune}) {
			t.Errorf("%s kinds = %v; want prune", name, got)
		}
	}
}

func TestPlan_PruneUnknownRefused(t *testing.T) {
	f := newPlanFixture(t)
	f.unmanaged(6150, "minimal-worker5")
	for _, name := range []string{"ghost", "minimal-master0"} {
		p := f.plan(ApplyOptions{Prune: name})
		want := []string{"--prune=" + name + ": no unmanaged vm by that name"}
		if !slices.Equal(p.Refusals, want) {
			t.Errorf("Refusals = %q; want %q", p.Refusals, want)
		}
		if got := kinds(rowNamed(t, p, "minimal-worker5")); !slices.Equal(got, []ActionKind{ActUnmanaged}) {
			t.Errorf("worker5 kinds = %v; want unmanaged", got)
		}
	}
}

func TestPlan_UnmanagedNeedsPrune(t *testing.T) {
	f := newPlanFixture(t)
	f.unmanaged(6150, "minimal-worker5")
	p := f.plan(ApplyOptions{})
	for i := range p.Rows {
		if slices.Contains(kinds(&p.Rows[i]), ActPrune) {
			t.Errorf("row %s prunes without --prune", p.Rows[i].Name)
		}
	}
	if !p.Empty() || p.Disruptive() || len(p.Disruptions) != 0 {
		t.Errorf("Empty = %v, Disruptive = %v, Disruptions = %q", p.Empty(), p.Disruptive(), p.Disruptions)
	}
}

func TestPlan_ClusterDownRefusesJoinAndPowerCycle(t *testing.T) {
	h := newHarness(t)
	h.installed(t)
	if err := os.Remove(workspace.KubeconfigPath(h.root)); err != nil {
		t.Fatal(err)
	}
	inv, err := model.Build(h.cfg, h.record(t).InfraID)
	if err != nil {
		t.Fatal(err)
	}
	h.detachISOs()
	gone, resized, grown := inv.Nodes[0], inv.Nodes[1], inv.Nodes[2]
	delete(h.fake.VMs, gone.VMID)
	h.fake.VMs[resized.VMID].Spec.Cores = 2
	h.fake.VMs[grown.VMID].Spec.Disks[0].SizeGiB = 50

	p, err := PlanApply(context.Background(), h.deps(), ApplyOptions{})
	if err != nil {
		t.Fatalf("PlanApply: %v", err)
	}
	if p.ClusterUp {
		t.Error("ClusterUp without a kubeconfig")
	}
	r := rowNamed(t, p, gone.Name)
	if got := kinds(r); !slices.Equal(got, []ActionKind{ActRefuse}) || r.ActionText() != "refuse: cluster api unreachable; join needs it" {
		t.Errorf("%s = %v %q", gone.Name, got, r.ActionText())
	}
	r = rowNamed(t, p, resized.Name)
	if got := kinds(r); !slices.Equal(got, []ActionKind{ActReconfigure, ActRefuse}) {
		t.Errorf("%s kinds = %v; want reconfigure then the refusal", resized.Name, got)
	}
	if got := action(t, r, ActRefuse).Detail; got != "cluster api unreachable; power-cycle needs it" {
		t.Errorf("%s refusal = %q", resized.Name, got)
	}
	if got := kinds(rowNamed(t, p, grown.Name)); !slices.Equal(got, []ActionKind{ActGrow}) {
		t.Errorf("%s kinds = %v; want grow", grown.Name, got)
	}
	if len(p.Refusals) != 2 || len(p.Disruptions) != 0 {
		t.Errorf("Refusals = %q, Disruptions = %q", p.Refusals, p.Disruptions)
	}
}

func TestPlan_PendingWithoutDiffStillPowerCycles(t *testing.T) {
	const worker = "minimal-worker0"
	t.Run("queued change without a diff", func(t *testing.T) {
		f := newPlanFixture(t)
		vmid := f.spec(t, worker).VMID
		f.obs.Pending[vmid] = []proxmox.Pending{{Key: "memory", Value: "8192", Pending: "16384"}}
		r := rowNamed(t, f.plan(ApplyOptions{}), worker)
		if got := kinds(r); !slices.Equal(got, []ActionKind{ActPowerCycle}) || !r.Actions[0].Disruptive {
			t.Errorf("kinds = %v; want a disruptive power-cycle alone", got)
		}
	})
	t.Run("queued at the wanted value skips the reconfigure", func(t *testing.T) {
		f := newPlanFixture(t)
		vmid := f.spec(t, worker).VMID
		f.edit(t, worker, func(c *proxmox.VMConfig) { c.Cores = 1 })
		f.obs.Pending[vmid] = []proxmox.Pending{{Key: "cores", Value: "1", Pending: "2"}}
		if got := kinds(rowNamed(t, f.plan(ApplyOptions{}), worker)); !slices.Equal(got, []ActionKind{ActPowerCycle}) {
			t.Errorf("kinds = %v; want power-cycle alone", got)
		}
	})
	t.Run("queued at another value reconfigures again", func(t *testing.T) {
		f := newPlanFixture(t)
		vmid := f.spec(t, worker).VMID
		f.edit(t, worker, func(c *proxmox.VMConfig) { c.Cores = 1 })
		f.obs.Pending[vmid] = []proxmox.Pending{{Key: "cores", Value: "1", Pending: "4"}}
		if got := kinds(rowNamed(t, f.plan(ApplyOptions{}), worker)); !slices.Equal(got, []ActionKind{ActReconfigure, ActPowerCycle}) {
			t.Errorf("kinds = %v; want reconfigure, power-cycle", got)
		}
	})
}

func TestPlan_NoRecordRefused(t *testing.T) {
	h := newHarness(t)
	_, err := PlanApply(context.Background(), h.deps(), ApplyOptions{})
	var cfgErr *errtypes.ConfigError
	if !errors.As(err, &cfgErr) || !strings.Contains(cfgErr.Msg, "no cluster record") {
		t.Fatalf("PlanApply = %v; want the no-record refusal", err)
	}
	if len(h.fake.Calls) != 0 {
		t.Errorf("calls = %q; want none", h.fake.Calls)
	}
}

func TestPlan_OtherClusterRefused(t *testing.T) {
	h := newHarness(t)
	h.installed(t)
	h.cfg.Cluster.Name = "other"
	_, err := PlanApply(context.Background(), h.deps(), ApplyOptions{})
	var cfgErr *errtypes.ConfigError
	if !errors.As(err, &cfgErr) || cfgErr.Msg != "cluster/record.json belongs to cluster minimal, not other" {
		t.Fatalf("PlanApply = %v; want the other-cluster refusal", err)
	}
}

func TestPlanApply_InstalledWithMediaRefuses(t *testing.T) {
	h := newHarness(t)
	h.installed(t)
	h.fixture(t, "nodes", threeNodes)
	p, err := PlanApply(context.Background(), h.deps(), ApplyOptions{})
	if err != nil {
		t.Fatalf("PlanApply: %v", err)
	}
	if len(p.Refusals) != 3 {
		t.Errorf("Refusals = %q; want one per vm", p.Refusals)
	}
	for i := range p.Rows {
		got := p.Rows[i].ActionText()
		if !strings.HasPrefix(got, "refuse: install media local:iso/okd-") || !strings.HasSuffix(got, " still attached; run okdctl up to finish") {
			t.Errorf("row %s = %q; want the attached-media refusal alone", p.Rows[i].Name, got)
		}
	}
}

func TestPlanApply_InSyncIsEmpty(t *testing.T) {
	h := newHarness(t)
	infraID := h.installed(t)
	h.detachISOs()
	h.fixture(t, "nodes", threeNodes)
	p, err := PlanApply(context.Background(), h.deps(), ApplyOptions{})
	if err != nil {
		t.Fatalf("PlanApply: %v", err)
	}
	if p.Cluster != "minimal" || p.InfraID != infraID || !p.ClusterUp || len(p.Rows) != 3 {
		t.Errorf("plan = %+v", p)
	}
	if !p.Empty() || p.Disruptive() || len(p.Refusals) != 0 {
		t.Errorf("Empty = %v, Disruptive = %v, Refusals = %q", p.Empty(), p.Disruptive(), p.Refusals)
	}
	for i := range p.Rows {
		r := &p.Rows[i]
		if r.ActionText() != "none" || r.KubernetesText() != "Ready" || r.SpecText() != r.ProxmoxText() {
			t.Errorf("row %s = %q %q %q %q", r.Name, r.SpecText(), r.ProxmoxText(), r.KubernetesText(), r.ActionText())
		}
	}
	if p.st == nil || p.st.record == nil || len(p.st.inv.Nodes) != 3 || p.st.d == nil {
		t.Errorf("state = %+v; want record, inventory and deps", p.st)
	}
}

func TestPlanApply_RestoresMissingOC(t *testing.T) {
	h := newHarness(t)
	h.synced(t)
	oc := filepath.Join(workspace.BinDir(h.root), "oc")
	d := h.deps()
	restored := 0
	d.EnsureTools = func(_ context.Context, tools *agent.Tools, progress func(string)) error {
		restored++
		shim(t, tools.Path("oc"), strings.ReplaceAll(ocShim, "RELEASE", h.cfg.Distribution.Version))
		progress("tool oc: downloading openshift-client")
		return nil
	}

	if err := os.Remove(oc); err != nil {
		t.Fatal(err)
	}
	p, err := PlanApply(context.Background(), d, ApplyOptions{})
	if err != nil {
		t.Fatalf("PlanApply: %v", err)
	}
	if !p.ClusterUp || !p.Empty() || restored != 1 || !exists(oc) {
		t.Errorf("ClusterUp = %v, Empty = %v, restored = %d, oc present = %v; want the tools pinned before the api probe", p.ClusterUp, p.Empty(), restored, exists(oc))
	}
	if got := h.rep.progress["ensure-tools"]; !slices.Contains(got, "tool oc: downloading openshift-client") {
		t.Errorf("ensure-tools progress = %q; want Ensure's line", got)
	}

	if err := os.Remove(oc); err != nil {
		t.Fatal(err)
	}
	s, err := ReadStatus(context.Background(), d)
	if err != nil {
		t.Fatalf("ReadStatus: %v", err)
	}
	if !s.APIReachable || restored != 2 || !exists(oc) {
		t.Errorf("APIReachable = %v, restored = %d, oc present = %v; want status to pin the tools too", s.APIReachable, restored, exists(oc))
	}

	if err := os.Remove(workspace.KubeconfigPath(h.root)); err != nil {
		t.Fatal(err)
	}
	if _, err := PlanApply(context.Background(), d, ApplyOptions{}); err != nil {
		t.Fatalf("PlanApply without a kubeconfig: %v", err)
	}
	if restored != 2 {
		t.Errorf("restored = %d; want no Ensure without a kubeconfig", restored)
	}
}

func TestPlanRow_Text(t *testing.T) {
	spec := &model.NodeSpec{
		Role: model.RoleWorker, Name: "lab-worker0", VMID: 6100, Host: "pve", CPU: 4, MemoryMiB: 16384,
		Disks: []model.Disk{{SizeGiB: 120}, {SizeGiB: 500}},
	}
	cfg := &proxmox.VMConfig{
		Cores: 4, MemoryMiB: 1500,
		Disks: map[string]proxmox.DiskConfig{"scsi10": {SizeGiB: 10}, "scsi0": {SizeGiB: 120}, "scsi2": {SizeGiB: 500}},
	}
	vm := &proxmox.VMSummary{VMRef: proxmox.VMRef{Node: "pve2", VMID: 6100}, Name: "lab-worker0"}
	cases := []struct {
		name                   string
		row                    PlanRow
		spec, px, k8s, actions string
	}{
		{name: "empty", row: PlanRow{}, spec: "—", px: "—", k8s: "—", actions: "none"},
		{
			name: "full",
			row: PlanRow{
				Spec: spec, Config: cfg, VM: vm, Node: &cluster.Node{Ready: true},
				Actions: []Action{{Kind: ActReconfigure}, {Kind: ActPowerCycle, Disruptive: true}},
			},
			spec: "4c 16Gi 120G+500G pve", px: "4c 1500Mi 120G+500G+10G pve2", k8s: "Ready", actions: "reconfigure, power-cycle",
		},
		{
			name: "not ready",
			row:  PlanRow{Node: &cluster.Node{}, Actions: []Action{{Kind: ActReport, Detail: notReadyNote}}},
			spec: "—", px: "—", k8s: "NotReady", actions: "report",
		},
		{
			name: "cordoned",
			row:  PlanRow{Node: &cluster.Node{Ready: true, Unschedulable: true}, Actions: []Action{{Kind: ActCreate}, {Kind: ActJoin}}},
			spec: "—", px: "—", k8s: "Ready,cordoned", actions: "create, join",
		},
		{
			name: "refused",
			row:  PlanRow{Actions: []Action{{Kind: ActRefuse, Detail: "net0.mac is a, spec says b; identity"}}},
			spec: "—", px: "—", k8s: "—", actions: "refuse: net0.mac is a, spec says b; identity",
		},
		{
			name: "unmanaged",
			row:  PlanRow{VM: vm, Actions: []Action{{Kind: ActUnmanaged}}},
			spec: "—", px: "—", k8s: "—", actions: "unmanaged (--prune to remove)",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := []string{tc.row.SpecText(), tc.row.ProxmoxText(), tc.row.KubernetesText(), tc.row.ActionText()}
			want := []string{tc.spec, tc.px, tc.k8s, tc.actions}
			if !slices.Equal(got, want) {
				t.Errorf("texts = %q; want %q", got, want)
			}
		})
	}
}

func TestObserve_ReadsConfigsAndNodes(t *testing.T) {
	h := newHarness(t)
	infraID := h.installed(t)
	inv, err := model.Build(h.cfg, infraID)
	if err != nil {
		t.Fatal(err)
	}
	h.fake.VMs[inv.Nodes[1].VMID].Pending = []proxmox.Pending{{Key: "cores", Value: "4", Pending: "8"}}
	obs, err := Observe(context.Background(), h.deps())
	if err != nil {
		t.Fatalf("Observe: %v", err)
	}
	if len(obs.VMs) != 3 || len(obs.Configs) != 3 || len(obs.Pending) != 3 {
		t.Fatalf("VMs %d, Configs %d, Pending %d; want 3 each", len(obs.VMs), len(obs.Configs), len(obs.Pending))
	}
	for i := range inv.Nodes {
		n := &inv.Nodes[i]
		if c := obs.Configs[n.VMID]; c.Name != n.Name || c.Cores != n.CPU || c.CDROM == "" {
			t.Errorf("config %d = %+v; want %s with its iso attached", n.VMID, c, n.Name)
		}
	}
	if got := obs.Pending[inv.Nodes[1].VMID]; len(got) != 1 || got[0].Key != "cores" {
		t.Errorf("pending = %+v; want the queued cores", got)
	}
	if !obs.ClusterUp || len(obs.Nodes) != 1 || obs.Nodes[0].Name != "minimal-master0" || !obs.Nodes[0].Ready {
		t.Errorf("ClusterUp = %v, Nodes = %+v", obs.ClusterUp, obs.Nodes)
	}
	if obs.MediaDetached {
		t.Error("MediaDetached with the iso still everywhere")
	}

	if err := os.Remove(workspace.KubeconfigPath(h.root)); err != nil {
		t.Fatal(err)
	}
	obs, err = Observe(context.Background(), h.deps())
	if err != nil {
		t.Fatalf("Observe: %v", err)
	}
	if obs.ClusterUp || obs.Nodes != nil || len(obs.Configs) != 3 {
		t.Errorf("without kubeconfig: ClusterUp = %v, Nodes = %+v, Configs %d", obs.ClusterUp, obs.Nodes, len(obs.Configs))
	}
}
