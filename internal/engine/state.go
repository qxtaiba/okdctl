package engine

import (
	"context"
	"fmt"
	"os"
	"slices"

	"github.com/qxtaiba/okdctl/internal/agent"
	"github.com/qxtaiba/okdctl/internal/cluster"
	"github.com/qxtaiba/okdctl/internal/config"
	"github.com/qxtaiba/okdctl/internal/errtypes"
	"github.com/qxtaiba/okdctl/internal/model"
	"github.com/qxtaiba/okdctl/internal/proxmox"
	"github.com/qxtaiba/okdctl/internal/steps"
)

// baseState is what the up and apply steps share: the deps, the inventory,
// the pinned tools and the oc client over them.
type baseState struct {
	d     *Deps
	cfg   *config.Config
	root  string
	px    *config.ProxmoxConfig
	inv   model.Inventory
	tools *agent.Tools
	oc    *cluster.OC
	poll  pollTimings
}

func newBaseState(d *Deps, inv *model.Inventory) baseState {
	tools := d.tools()
	return baseState{
		d: d, cfg: d.Cfg, root: d.Root, px: &d.Cfg.Provider.Proxmox,
		inv: *inv, tools: tools, oc: d.oc(tools), poll: defaultPoll,
	}
}

func (b *baseState) taggedVMs(ctx context.Context) ([]proxmox.VMSummary, error) {
	vms, err := b.d.Driver.ListVMs(ctx)
	if err != nil {
		return nil, fmt.Errorf("list vms: %w", err)
	}
	return taggedVMs(vms, b.inv.InfraID), nil
}

func (b *baseState) findings(ctx context.Context, tag string, isoBytes int64) ([]proxmox.Finding, error) {
	in := proxmox.PreflightInputFor(&b.inv, b.cfg, tag, isoBytes)
	return proxmox.Preflight(ctx, b.d.Driver, b.d.Probe, in)
}

func (b *baseState) runPreflight(ctx context.Context, progress steps.Progress, tag string, isoBytes int64) error {
	findings, err := b.findings(ctx, tag, isoBytes)
	if err != nil {
		return err
	}
	failing := 0
	for i := range findings {
		f := &findings[i]
		progress(fmt.Sprintf("check %s %s: %s", f.Check, f.Severity, f.Message))
		if f.Severity == proxmox.SeverityFail {
			failing++
		}
	}
	switch failing {
	case 0:
		return nil
	case 1:
		return &errtypes.ConfigError{Msg: "preflight: 1 failing check"}
	default:
		return &errtypes.ConfigError{Msg: fmt.Sprintf("preflight: %d failing checks", failing)}
	}
}

func (b *baseState) ensureTools(ctx context.Context, progress steps.Progress) error {
	return b.d.ensureTools(ctx, b.tools, progress)
}

func (b *baseState) haveVMs(ctx context.Context, nodes []model.NodeSpec) (bool, error) {
	vms, err := b.taggedVMs(ctx)
	if err != nil {
		return false, err
	}
	for i := range nodes {
		if slices.IndexFunc(vms, byVMID(nodes[i].VMID)) < 0 {
			return false, nil
		}
	}
	return true, nil
}

func byVMID(vmid int) func(proxmox.VMSummary) bool {
	return func(vm proxmox.VMSummary) bool { return vm.VMID == vmid }
}

func (b *baseState) createVMsFor(ctx context.Context, nodes []model.NodeSpec, volID string, progress steps.Progress) error {
	for i := range nodes {
		n := &nodes[i]
		progress(fmt.Sprintf("create %s (vmid %d) on %s", n.Name, n.VMID, n.Host))
		task, err := b.d.Driver.CreateVM(ctx, n.Host, vmSpec(n, b.px, b.inv.InfraID, volID))
		if err := await(ctx, b.d.Driver, "create "+n.Name, task, err); err != nil {
			return err
		}
	}
	return nil
}

func (b *baseState) runningVMs(ctx context.Context, nodes []model.NodeSpec) (bool, error) {
	vms, err := b.taggedVMs(ctx)
	if err != nil {
		return false, err
	}
	for i := range nodes {
		j := slices.IndexFunc(vms, byVMID(nodes[i].VMID))
		if j < 0 || vms[j].Status != vmRunning {
			return false, nil
		}
	}
	return true, nil
}

func (b *baseState) startVMsFor(ctx context.Context, nodes []model.NodeSpec, progress steps.Progress) error {
	vms, err := b.taggedVMs(ctx)
	if err != nil {
		return err
	}
	for i := range nodes {
		n := &nodes[i]
		j := slices.IndexFunc(vms, byVMID(n.VMID))
		if j < 0 {
			return fmt.Errorf("start %s: vmid %d carries no %s tag", n.Name, n.VMID, b.inv.InfraID)
		}
		if vms[j].Status == vmRunning {
			continue
		}
		progress("start " + n.Name)
		task, err := b.d.Driver.Start(ctx, vms[j].VMRef)
		if err := await(ctx, b.d.Driver, "start "+n.Name, task, err); err != nil {
			return err
		}
	}
	return nil
}

// clusterSays runs an oc read, answering false when the kubeconfig is absent
// or the API does not answer, so a step before the cluster exists runs.
func (b *baseState) clusterSays(ctx context.Context, read func(context.Context) (bool, error)) (bool, error) {
	if !present(b.oc.Kubeconfig) {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, clusterProbeTimeout)
	defer cancel()
	return answered(read(ctx)), nil
}

func answered(ok bool, err error) bool { return err == nil && ok }

// approveExpected approves the pending CSRs that are a kubelet CSR of a node
// in inv and nothing else.
func (b *baseState) approveExpected(ctx context.Context, inv *model.Inventory) error {
	pending, err := b.oc.PendingCSRs(ctx)
	if err != nil {
		return err
	}
	var names []string
	for i := range pending {
		if cluster.Expected(inv, &pending[i]) {
			names = append(names, pending[i].Name)
		}
	}
	return b.oc.Approve(ctx, names...)
}

func fileSize(path string) int64 {
	fi, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return fi.Size()
}
