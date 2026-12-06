package engine

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/qxtaiba/okdctl/internal/errtypes"
	"github.com/qxtaiba/okdctl/internal/model"
	"github.com/qxtaiba/okdctl/internal/proxmox"
	"github.com/qxtaiba/okdctl/internal/proxmox/proxmoxtest"
)

const (
	strayName   = "stray"
	strayVMID   = 198
	otherVMID   = 199
	hookEmpty   = "hook command empty"
	etcdHealthy = `{"metadata":{"name":"cluster"},"status":{"conditions":[` +
		`{"type":"EtcdMembersAvailable","status":"True","message":"3 members are available"},` +
		`{"type":"EtcdMembersDegraded","status":"False"},{"type":"EtcdMembersProgressing","status":"False"}]}}`
	etcdDegraded = `{"metadata":{"name":"cluster"},"status":{"conditions":[` +
		`{"type":"EtcdMembersAvailable","status":"True","message":"2 of 3 members are available, minimal-master2 is unhealthy"},` +
		`{"type":"EtcdMembersDegraded","status":"True","message":"1 members are unhealthy"},` +
		`{"type":"EtcdMembersProgressing","status":"False"}]}}`
)

// guestDriver powers a running VM off, queued changes applied, once the oc
// shim has run that node's shutdown command; the command acts once.
type guestDriver struct {
	*proxmoxtest.Fake
	markers string
}

func (g *guestDriver) Status(ctx context.Context, ref proxmox.VMRef) (proxmox.VMStatus, error) {
	if vm := g.VMs[ref.VMID]; vm != nil && vm.Status == vmRunning {
		marker := filepath.Join(g.markers, "poweroff-"+vm.Spec.Name)
		if exists(marker) {
			if err := os.Remove(marker); err != nil {
				return proxmox.VMStatus{}, err
			}
			for _, p := range vm.Pending {
				n, _ := strconv.Atoi(p.Pending)
				switch p.Key {
				case keyCores:
					vm.Spec.Cores = n
				case keyMemory:
					vm.Spec.MemoryMiB = n
				}
			}
			vm.Pending, vm.Status = nil, "stopped"
		}
	}
	return g.Fake.Status(ctx, ref)
}

func (h *harness) masters(t *testing.T) []model.NodeSpec {
	t.Helper()
	inv, err := model.Build(h.cfg, h.record(t).InfraID)
	if err != nil {
		t.Fatal(err)
	}
	return inv.Masters()
}

func (h *harness) unmanaged(t *testing.T, vmid int, name string) {
	t.Helper()
	n := model.NodeSpec{Role: model.RoleWorker, Name: name, VMID: vmid, Host: "pve", CPU: 2, MemoryMiB: 2048, MAC: "bc:24:11:00:00:" + itoa(vmid%100)}
	h.existing(t, &n)
}

func (h *harness) hookLog(t *testing.T) string {
	t.Helper()
	path := filepath.Join(h.root, "hook.log")
	h.cfg.Lifecycle.BeforeNextNode.Command = "printf '%s\\n' \"$OKDCTL_NODE\" >> '" + path + "'"
	return path
}

func (h *harness) argvLines(t *testing.T) []string {
	t.Helper()
	return strings.Split(strings.TrimSpace(h.ocFile(t, "argv")), "\n")
}

func indexContaining(lines []string, sub string) int {
	return slices.IndexFunc(lines, func(l string) bool { return strings.Contains(l, sub) })
}

func assertArgvOrder(t *testing.T, lines []string, wants ...string) {
	t.Helper()
	last := -1
	for _, want := range wants {
		i := indexContaining(lines, want)
		if i < 0 || i <= last {
			t.Errorf("argv lacks %q after line %d:\n%s", want, last, strings.Join(lines, "\n"))
			return
		}
		last = i
	}
}

func TestApply_PruneDrainsThenDeletes(t *testing.T) {
	h := newHarness(t)
	h.synced(t)
	h.unmanaged(t, strayVMID, strayName)
	h.unmanaged(t, otherVMID, "other")
	h.fixture(t, "nodes", nodeList(append(slices.Clone(masterNames), strayName)...))
	p := h.planWith(t, ApplyOptions{Prune: strayName})
	if got := kinds(rowNamed(t, p, strayName)); !slices.Equal(got, []ActionKind{ActPrune}) {
		t.Fatalf("kinds = %v; want prune", got)
	}
	res, err := Apply(context.Background(), p, true)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if want := []string{"ensure-tools", "prune:" + strayName}; !slices.Equal(res.Executed, want) {
		t.Errorf("Executed = %q; want %q", res.Executed, want)
	}
	assertArgvOrder(t, h.argvLines(t),
		" adm cordon "+strayName,
		" adm drain "+strayName+" --ignore-daemonsets --delete-emptydir-data --timeout=10m0s",
		" delete node "+strayName+" --ignore-not-found")
	if want := []string{"Stop " + itoa(strayVMID), "DeleteVM " + itoa(strayVMID)}; !slices.Equal(h.fake.Calls, want) {
		t.Errorf("calls = %q; want %q", h.fake.Calls, want)
	}
	if h.fake.VMs[strayVMID] != nil || h.fake.VMs[otherVMID] == nil {
		t.Errorf("vms = %v; want %d gone and %d kept", slices.Sorted(maps.Keys(h.fake.VMs)), strayVMID, otherVMID)
	}
	if res := h.rep.result("hook:" + strayName); res != nil {
		t.Errorf("hook step = %+v; want none for the first disruptive node", res)
	}

	if _, err := Apply(context.Background(), p, true); err != nil {
		t.Fatalf("Apply again: %v", err)
	}
	if got := h.rep.skipped("already done"); !slices.Equal(got, []string{"prune:" + strayName}) {
		t.Errorf("skipped on re-run = %q; want the prune", got)
	}
}

func TestApply_NameCollisionRefused(t *testing.T) {
	h := newHarness(t)
	h.synced(t)
	n := &h.workers(t, 1)[0]
	h.existing(t, n)
	h.unmanaged(t, strayVMID, n.Name)
	h.fixture(t, "nodes", nodeList(append(slices.Clone(masterNames), n.Name)...))
	p := h.planWith(t, ApplyOptions{Prune: pruneAll})
	clone := rowVMID(t, p, strayVMID)
	want := []string{n.Name + ": vm " + itoa(strayVMID) + " shares the name " + n.Name + " with the spec; prune it by hand"}
	if !slices.Equal(p.Refusals, want) || !slices.Equal(kinds(clone), []ActionKind{ActRefuse}) || clone.Node != nil {
		t.Fatalf("Refusals = %q, clone kinds = %v, clone node = %+v; want %q, refuse, no node", p.Refusals, kinds(clone), clone.Node, want)
	}
	if got := kinds(rowNamed(t, p, n.Name)); len(got) != 0 {
		t.Errorf("%s kinds = %v; want none", n.Name, got)
	}
	_, err := Apply(context.Background(), p, true)
	var cfgErr *errtypes.ConfigError
	if !errors.As(err, &cfgErr) {
		t.Fatalf("Apply = %v; want the refusals error", err)
	}
	assertArgvLacks(t, h.argvLines(t), " adm cordon ", " adm drain ", " delete node ")
	if len(h.calls("DeleteVM ")) != 0 || h.fake.VMs[strayVMID] == nil || h.fake.VMs[n.VMID] == nil {
		t.Errorf("calls = %q, vms = %v; want no delete and both vms kept", h.fake.Calls, slices.Sorted(maps.Keys(h.fake.VMs)))
	}
}

func cordonedNodeList(cordoned string, ready ...string) string {
	item := `{"metadata":{"name":"` + cordoned + `"},`
	return strings.Replace(nodeList(append(ready, cordoned)...), item, item+`"spec":{"unschedulable":true},`, 1)
}

// bootingNodeList lists the ready nodes plus one cordoned node still NotReady.
func bootingNodeList(booting string, ready ...string) string {
	item := `{"metadata":{"name":"` + booting + `"},"spec":{"unschedulable":true},"status":{"conditions":[{"type":"Ready","status":"False"}]}}`
	return strings.TrimSuffix(nodeList(ready...), "]}") + "," + item + "]}"
}

func assertArgvLacks(t *testing.T, lines []string, subs ...string) {
	t.Helper()
	for _, sub := range subs {
		if indexContaining(lines, sub) >= 0 {
			t.Errorf("argv has %q:\n%s", sub, strings.Join(lines, "\n"))
		}
	}
}

func TestApply_PowerCycleWorker(t *testing.T) {
	t.Run("full cycle", func(t *testing.T) {
		h := newHarness(t)
		h.synced(t)
		n := &h.workers(t, 1)[0]
		vm := h.existing(t, n)
		vm.Spec.Cores = 1
		h.fixture(t, "nodes", nodeList(append(slices.Clone(masterNames), n.Name)...))
		p := h.plan(t)
		if got := action(t, rowNamed(t, p, n.Name), ActPowerCycle).Detail; got != drainFirst {
			t.Fatalf("power-cycle detail = %q; want %q", got, drainFirst)
		}
		res, err := Apply(context.Background(), p, true)
		if err != nil {
			t.Fatalf("Apply: %v", err)
		}
		if want := []string{"ensure-tools", "reconfigure:" + n.Name, "power-cycle:" + n.Name}; !slices.Equal(res.Executed, want) {
			t.Errorf("Executed = %q; want %q", res.Executed, want)
		}
		assertArgvOrder(t, h.argvLines(t),
			" adm cordon "+n.Name,
			" adm drain "+n.Name+" --ignore-daemonsets --delete-emptydir-data --timeout=10m0s",
			" debug node/"+n.Name+" -q -- chroot /host shutdown -h now",
			" adm uncordon "+n.Name)
		if want := []string{"UpdateVM " + itoa(n.VMID), "Start " + itoa(n.VMID)}; !slices.Equal(h.fake.Calls, want) {
			t.Errorf("calls = %q; want %q", h.fake.Calls, want)
		}
		if vm.Spec.Cores != 2 || len(vm.Pending) != 0 || vm.Status != vmRunning {
			t.Errorf("vm = %+v; want 2 cores applied, nothing pending, running", vm)
		}
		if res := h.rep.result("hook:" + n.Name); res != nil {
			t.Errorf("hook step = %+v; want none for the first disruptive node", res)
		}
	})

	t.Run("resumes a stopped vm at start", func(t *testing.T) {
		h := newHarness(t)
		h.synced(t)
		n := &h.workers(t, 1)[0]
		vm := h.existing(t, n)
		vm.Spec.Cores, vm.Status = 1, "stopped"
		vm.Pending = []proxmox.Pending{{Key: keyCores, Value: "1", Pending: "2"}}
		h.fixture(t, "nodes", nodeList(append(slices.Clone(masterNames), n.Name)...))
		p := h.plan(t)
		if got := kinds(rowNamed(t, p, n.Name)); !slices.Equal(got, []ActionKind{ActPowerCycle}) {
			t.Fatalf("kinds = %v; want the cycle alone", got)
		}
		res, err := Apply(context.Background(), p, true)
		if err != nil {
			t.Fatalf("Apply: %v", err)
		}
		if want := []string{"ensure-tools", "power-cycle:" + n.Name}; !slices.Equal(res.Executed, want) {
			t.Errorf("Executed = %q; want %q", res.Executed, want)
		}
		lines := h.argvLines(t)
		assertArgvLacks(t, lines, " adm cordon ", " adm drain ", " debug node/")
		assertArgvOrder(t, lines, " adm uncordon "+n.Name)
		if want := []string{"Start " + itoa(n.VMID)}; !slices.Equal(h.fake.Calls, want) || vm.Status != vmRunning {
			t.Errorf("calls = %q, status = %s; want %q and running", h.fake.Calls, vm.Status, want)
		}
		if want := []string{"start " + n.Name, "uncordon " + n.Name}; !slices.Equal(h.rep.progress["power-cycle:"+n.Name], want) {
			t.Errorf("progress = %q; want %q", h.rep.progress["power-cycle:"+n.Name], want)
		}
	})

	t.Run("resumes a booting cordoned node at the ready wait", func(t *testing.T) {
		h := newHarness(t)
		h.synced(t)
		n := &h.workers(t, 1)[0]
		h.existing(t, n)
		h.fixture(t, "nodes", bootingNodeList(n.Name, masterNames...))
		p := h.plan(t)
		row := rowNamed(t, p, n.Name)
		if !slices.Equal(kinds(row), []ActionKind{ActPowerCycle}) || p.Disruptive() || action(t, row, ActPowerCycle).Detail != waitReady {
			t.Fatalf("kinds = %v, Disruptive = %v, detail = %q; want the non-disruptive ready wait", kinds(row), p.Disruptive(), action(t, row, ActPowerCycle).Detail)
		}
		h.rep.onProgress = func(id, line string) {
			if id == "power-cycle:"+n.Name && line == "node "+n.Name+" not ready" {
				h.fixture(t, "nodes", cordonedNodeList(n.Name, masterNames...))
			}
		}
		res, err := Apply(context.Background(), p, false)
		if err != nil {
			t.Fatalf("Apply: %v", err)
		}
		if want := []string{"ensure-tools", "power-cycle:" + n.Name}; !slices.Equal(res.Executed, want) {
			t.Errorf("Executed = %q; want %q", res.Executed, want)
		}
		lines := h.argvLines(t)
		assertArgvLacks(t, lines, " adm cordon ", " adm drain ", " debug node/")
		assertArgvOrder(t, lines, " adm uncordon "+n.Name)
		if len(h.fake.Calls) != 0 {
			t.Errorf("calls = %q; want none", h.fake.Calls)
		}
		if want := []string{"node " + n.Name + " not ready", "uncordon " + n.Name}; !slices.Equal(h.rep.progress["power-cycle:"+n.Name], want) {
			t.Errorf("progress = %q; want %q", h.rep.progress["power-cycle:"+n.Name], want)
		}
	})

	t.Run("resumes a cordoned ready node at uncordon", func(t *testing.T) {
		h := newHarness(t)
		h.synced(t)
		n := &h.workers(t, 1)[0]
		h.existing(t, n)
		h.fixture(t, "nodes", cordonedNodeList(n.Name, masterNames...))
		p := h.plan(t)
		if row := rowNamed(t, p, n.Name); !slices.Equal(kinds(row), []ActionKind{ActPowerCycle}) || p.Disruptive() {
			t.Fatalf("kinds = %v, Disruptive = %v; want the uncordon-only cycle", kinds(row), p.Disruptive())
		}
		if want := []string{"ensure-tools", "power-cycle:" + n.Name}; !slices.Equal(stepIDs(p.Steps())[1:], want) {
			t.Fatalf("Steps = %q; want preflight then %q", stepIDs(p.Steps()), want)
		}
		res, err := Apply(context.Background(), p, false)
		if err != nil {
			t.Fatalf("Apply: %v", err)
		}
		if want := []string{"ensure-tools", "power-cycle:" + n.Name}; !slices.Equal(res.Executed, want) {
			t.Errorf("Executed = %q; want %q", res.Executed, want)
		}
		lines := h.argvLines(t)
		assertArgvLacks(t, lines, " adm cordon ", " adm drain ", " debug node/")
		assertArgvOrder(t, lines, " adm uncordon "+n.Name)
		if len(h.fake.Calls) != 0 {
			t.Errorf("calls = %q; want none", h.fake.Calls)
		}
		if want := []string{"uncordon " + n.Name}; !slices.Equal(h.rep.progress["power-cycle:"+n.Name], want) {
			t.Errorf("progress = %q; want %q", h.rep.progress["power-cycle:"+n.Name], want)
		}
	})
}

func TestApply_MasterBehindEtcdGate(t *testing.T) {
	h := newHarness(t)
	h.synced(t)
	m := &h.masters(t)[0]
	vm := h.fake.VMs[m.VMID]
	vm.Spec.Cores = 1
	h.fixture(t, "etcd", etcdDegraded)
	p := h.plan(t)
	if got := action(t, rowNamed(t, p, m.Name), ActPowerCycle).Detail; got != etcdGate {
		t.Fatalf("power-cycle detail = %q; want %q", got, etcdGate)
	}
	_, err := Apply(context.Background(), p, true)
	if err == nil || !strings.Contains(err.Error(), "etcd gate: EtcdMembersDegraded") {
		t.Fatalf("Apply = %v; want the etcd gate refusal", err)
	}
	lines := h.argvLines(t)
	if indexContaining(lines, " debug node/") >= 0 || indexContaining(lines, " adm cordon ") >= 0 {
		t.Errorf("argv touched the node behind a failing gate:\n%s", strings.Join(lines, "\n"))
	}
	if len(vm.Pending) != 1 || vm.Status != vmRunning {
		t.Errorf("vm = %+v; want the change still queued on a running vm", vm)
	}

	h.fixture(t, "etcd", etcdHealthy)
	if _, err := Apply(context.Background(), h.plan(t), true); err != nil {
		t.Fatalf("Apply with a healthy etcd: %v", err)
	}
	lines = h.argvLines(t)
	var gates []int
	for i, l := range lines {
		if strings.Contains(l, " get etcd cluster ") {
			gates = append(gates, i)
		}
	}
	debug := indexContaining(lines, " debug node/"+m.Name)
	if len(gates) != 3 || debug < 0 || gates[1] >= debug || debug >= gates[2] {
		t.Errorf("etcd gates at %v, debug at %d; want one refused read then two around the cycle:\n%s", gates, debug, strings.Join(lines, "\n"))
	}
	if vm.Spec.Cores != 4 || len(vm.Pending) != 0 || vm.Status != vmRunning {
		t.Errorf("vm = %+v; want 4 cores applied, nothing pending, running", vm)
	}
}

// strayAndWorkers stages a prune of the stray VM plus a cores diff on count
// workers, every node Ready, and returns the workers.
func (h *harness) strayAndWorkers(t *testing.T, count int) []model.NodeSpec {
	t.Helper()
	h.unmanaged(t, strayVMID, strayName)
	w := h.workers(t, count)
	names := append(slices.Clone(masterNames), strayName)
	for i := range w {
		h.existing(t, &w[i]).Spec.Cores = 1
		names = append(names, w[i].Name)
	}
	h.fixture(t, "nodes", nodeList(names...))
	return w
}

func TestApply_HookBeforeEachNextNode(t *testing.T) {
	t.Run("two nodes", func(t *testing.T) {
		h := newHarness(t)
		h.synced(t)
		log := h.hookLog(t)
		n := &h.strayAndWorkers(t, 1)[0]
		p := h.planWith(t, ApplyOptions{Prune: pruneAll})
		res, err := Apply(context.Background(), p, true)
		if err != nil {
			t.Fatalf("Apply: %v", err)
		}
		want := []string{"ensure-tools", "reconfigure:" + n.Name, "prune:" + strayName, "hook:" + n.Name, "power-cycle:" + n.Name}
		if !slices.Equal(res.Executed, want) {
			t.Errorf("Executed = %q; want %q", res.Executed, want)
		}
		if got := read(t, log); got != n.Name+"\n" {
			t.Errorf("hook log = %q; want the second node alone", got)
		}

		if _, err := Apply(context.Background(), p, true); err != nil {
			t.Fatalf("Apply again: %v", err)
		}
		if got := read(t, log); got != n.Name+"\n" {
			t.Errorf("hook log after the re-run = %q; want it unchanged", got)
		}
		want = []string{"reconfigure:" + n.Name, "prune:" + strayName, "hook:" + n.Name, "power-cycle:" + n.Name}
		if got := h.rep.skipped("already done"); !slices.Equal(got, want) {
			t.Errorf("skipped as done = %q; want %q", got, want)
		}
	})

	t.Run("three nodes", func(t *testing.T) {
		h := newHarness(t)
		h.synced(t)
		log := h.hookLog(t)
		w := h.strayAndWorkers(t, 2)
		res, err := Apply(context.Background(), h.planWith(t, ApplyOptions{Prune: pruneAll}), true)
		if err != nil {
			t.Fatalf("Apply: %v", err)
		}
		want := []string{
			"ensure-tools", "reconfigure:" + w[0].Name, "reconfigure:" + w[1].Name, "prune:" + strayName,
			"hook:" + w[0].Name, "power-cycle:" + w[0].Name, "hook:" + w[1].Name, "power-cycle:" + w[1].Name,
		}
		if !slices.Equal(res.Executed, want) {
			t.Errorf("Executed = %q; want %q", res.Executed, want)
		}
		if got := read(t, log); got != w[0].Name+"\n"+w[1].Name+"\n" {
			t.Errorf("hook log = %q; want the two nodes after the first", got)
		}
	})

	t.Run("a failed hook runs again before the next node", func(t *testing.T) {
		h := newHarness(t)
		h.synced(t)
		log := h.hookLog(t)
		ok := filepath.Join(h.root, "hook.ok")
		h.cfg.Lifecycle.BeforeNextNode.Command += "; [ -f '" + ok + "' ] || exit 3"
		n := &h.strayAndWorkers(t, 1)[0]
		vm := h.fake.VMs[n.VMID]
		p := h.planWith(t, ApplyOptions{Prune: pruneAll})
		_, err := Apply(context.Background(), p, true)
		if err == nil || !strings.Contains(err.Error(), "before_next_node hook for "+n.Name+": exit 3") {
			t.Fatalf("Apply = %v; want the hook's exit 3", err)
		}
		if want := []string{"ensure-tools", "reconfigure:" + n.Name, "prune:" + strayName, "hook:" + n.Name}; !slices.Equal(h.rep.started, want) {
			t.Errorf("started = %q; want %q", h.rep.started, want)
		}
		if len(vm.Pending) != 1 || vm.Status != vmRunning {
			t.Fatalf("vm = %+v; want the change still queued on a running vm", vm)
		}

		write(t, ok, "")
		res, err := Apply(context.Background(), p, true)
		if err != nil {
			t.Fatalf("Apply again: %v", err)
		}
		if want := []string{"ensure-tools", "hook:" + n.Name, "power-cycle:" + n.Name}; !slices.Equal(res.Executed, want) {
			t.Errorf("Executed = %q; want %q", res.Executed, want)
		}
		if got := read(t, log); got != n.Name+"\n"+n.Name+"\n" {
			t.Errorf("hook log = %q; want the hook run twice for %s", got, n.Name)
		}
		if vm.Spec.Cores != 2 || len(vm.Pending) != 0 || vm.Status != vmRunning {
			t.Errorf("vm = %+v; want 2 cores applied, nothing pending, running", vm)
		}
	})
}

func TestApply_HookFailureStopsPlan(t *testing.T) {
	h := newHarness(t)
	h.synced(t)
	h.cfg.Lifecycle.BeforeNextNode.Command = "echo hook says no; exit 3"
	h.unmanaged(t, strayVMID, strayName)
	h.unmanaged(t, otherVMID, "other")
	p := h.planWith(t, ApplyOptions{Prune: pruneAll})
	_, err := Apply(context.Background(), p, true)
	if err == nil || !strings.Contains(err.Error(), "before_next_node hook for other: exit 3") {
		t.Fatalf("Apply = %v; want the hook's exit 3", err)
	}
	if want := []string{"ensure-tools", "prune:" + strayName, "hook:other"}; !slices.Equal(h.rep.started, want) {
		t.Errorf("started = %q; want %q", h.rep.started, want)
	}
	if h.fake.VMs[strayVMID] != nil || h.fake.VMs[otherVMID] == nil {
		t.Errorf("vms = %v; want %d gone and %d untouched", slices.Sorted(maps.Keys(h.fake.VMs)), strayVMID, otherVMID)
	}
	if got := h.rep.progress["hook:other"]; !slices.Contains(got, "hook says no") {
		t.Errorf("hook progress = %q; want its stdout", got)
	}

	h.cfg.Lifecycle.BeforeNextNode.Command = ""
	if _, err := Apply(context.Background(), p, true); err != nil {
		t.Fatalf("Apply without a hook: %v", err)
	}
	if got := h.rep.skipped(hookEmpty); !slices.Equal(got, []string{"hook:other"}) {
		t.Errorf("skipped = %q; want the hook before other", got)
	}
	if h.fake.VMs[otherVMID] != nil {
		t.Error("other kept although its prune followed an empty hook")
	}
}

func TestApply_WorkersBeforeMasters(t *testing.T) {
	h := newHarness(t)
	h.synced(t)
	h.unmanaged(t, strayVMID, strayName)
	w := h.workers(t, 2)
	for i := range w {
		h.existing(t, &w[i]).Spec.Cores = 1
	}
	m := h.masters(t)
	h.fake.VMs[m[0].VMID].Spec.Cores = 1
	h.fake.VMs[m[2].VMID].Spec.Cores = 1
	h.fixture(t, "nodes", nodeList(append(slices.Clone(masterNames), w[0].Name, w[1].Name, strayName)...))
	p := h.planWith(t, ApplyOptions{Prune: pruneAll})
	if len(p.Refusals) != 0 {
		t.Fatalf("Refusals = %q", p.Refusals)
	}
	want := []string{
		"preflight", "ensure-tools",
		"reconfigure:" + m[0].Name, "reconfigure:" + m[2].Name, "reconfigure:" + w[0].Name, "reconfigure:" + w[1].Name,
		"prune:" + strayName,
		"hook:" + w[0].Name, "power-cycle:" + w[0].Name, "hook:" + w[1].Name, "power-cycle:" + w[1].Name,
		"hook:" + m[0].Name, "power-cycle:" + m[0].Name, "hook:" + m[2].Name, "power-cycle:" + m[2].Name,
	}
	if got := stepIDs(p.Steps()); !slices.Equal(got, want) {
		t.Errorf("Steps = %q\nwant %q", got, want)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
