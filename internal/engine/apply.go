package engine

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/qxtaiba/okdctl/internal/errtypes"
	"github.com/qxtaiba/okdctl/internal/model"
	"github.com/qxtaiba/okdctl/internal/proxmox"
	"github.com/qxtaiba/okdctl/internal/steps"
)

// Apply runs the plan's steps, each skipping itself when a fresh look shows
// it done; it refuses a plan with refusals and, without yes, one with a
// disruptive action.
func Apply(ctx context.Context, plan *ApplyPlan, yes bool) (*ApplyResult, error) {
	if len(plan.Refusals) > 0 {
		return nil, &errtypes.ConfigError{Msg: "plan has refusals: " + strings.Join(plan.Refusals, "; ")}
	}
	if plan.Disruptive() && !yes {
		pending := &errtypes.PendingError{Msg: "plan has disruptive steps: " + strings.Join(plan.Disruptions, "; ")}
		return nil, pending.WithHint("re-run with --yes to proceed")
	}
	orch := steps.NewOrchestrator(plan.st.d.Reporter, steps.BuildSteps(plan.Steps())...)
	err := orch.Run(ctx)
	if err != nil {
		return nil, err
	}
	res := &ApplyResult{}
	for _, r := range orch.Results() {
		if !r.Skipped {
			res.Executed = append(res.Executed, string(r.StepID))
		}
	}
	return res, nil
}

// Steps lists the plan's steps in execution order: the preflight and the
// tools, each node's reconfigure, grow and eject, the join batch, then the
// prunes and power cycles one node at a time with the hook before each after
// the first; a dry run prints the IDs. With a batch in the plan the ejects
// leave the join media to detach-join-media, since the batch's VMs may still
// boot from it.
func (p *ApplyPlan) Steps() []steps.StepDef {
	st := p.st
	join := st.join(p.nodesWith(ActJoin), len(p.nodesWith(ActCreate)) == 0)
	defs := []steps.StepDef{
		{
			ID: "preflight", Name: "Check the Proxmox cluster and this host",
			SkipWhen:   func() bool { return join.vmsExist },
			SkipReason: "no vm to create",
			Exec: func(ctx context.Context, progress steps.Progress) error {
				return st.runPreflight(ctx, progress, st.record.InfraID, join.isoBytes())
			},
		},
		{ID: "ensure-tools", Name: "Pin the installer tools", Exec: st.ensureTools},
	}
	for i := range p.Rows {
		defs = append(defs, st.rowSteps(&p.Rows[i], len(join.nodes) == 0)...)
	}
	if len(join.nodes) > 0 {
		defs = append(defs, join.steps()...)
	}
	return append(defs, st.rolling(p.Rows)...)
}

func (p *ApplyPlan) nodesWith(kind ActionKind) []model.NodeSpec {
	var out []model.NodeSpec
	for i := range p.Rows {
		if r := &p.Rows[i]; r.Spec != nil && hasKind(r, kind) {
			out = append(out, *r.Spec)
		}
	}
	return out
}

func hasKind(r *PlanRow, kind ActionKind) bool {
	return slices.ContainsFunc(r.Actions, func(a Action) bool { return a.Kind == kind })
}

func disruptive(r *PlanRow, kind ActionKind) bool {
	return slices.ContainsFunc(r.Actions, func(a Action) bool { return a.Kind == kind && a.Disruptive })
}

// nodeStep is one existing VM the non-disruptive steps act on; clearMedia
// makes its eject clear the cluster's join media too.
type nodeStep struct {
	*applyState
	spec       *model.NodeSpec
	vm         *proxmox.VMSummary
	clearMedia bool
}

func (st *applyState) rowSteps(r *PlanRow, clearMedia bool) []steps.StepDef {
	if r.Spec == nil || r.VM == nil {
		return nil
	}
	n := &nodeStep{applyState: st, spec: r.Spec, vm: r.VM, clearMedia: clearMedia}
	var defs []steps.StepDef
	if hasKind(r, ActReconfigure) {
		defs = append(defs, steps.StepDef{
			ID: steps.StepID("reconfigure:" + r.Name), Name: "Reconfigure " + r.Name,
			AlreadyDone: n.reconfigured, Exec: n.reconfigure,
		})
	}
	if hasKind(r, ActGrow) {
		defs = append(defs, steps.StepDef{
			ID: steps.StepID("grow:" + r.Name), Name: "Grow the disks of " + r.Name,
			AlreadyDone: n.grown, Exec: n.grow,
		})
	}
	if hasKind(r, ActEject) {
		defs = append(defs, steps.StepDef{
			ID: steps.StepID("eject:" + r.Name), Name: "Eject and delete the join ISO of " + r.Name,
			AlreadyDone: n.ejected, Exec: n.eject,
		})
	}
	return defs
}

func (n *nodeStep) vmSpec() proxmox.VMSpec { return vmSpec(n.spec, n.px, n.inv.InfraID, "") }

// patch is what the VM still lacks of its spec among the keys UpdateVM can
// set, leaving out a change PVE already queues at the wanted value.
func (n *nodeStep) patch(ctx context.Context) (proxmox.VMPatch, string, error) {
	cfg, err := n.d.Driver.VMConfig(ctx, n.vm.VMRef)
	if err != nil {
		return proxmox.VMPatch{}, "", fmt.Errorf("read config of %s: %w", n.spec.Name, err)
	}
	queued, err := n.d.Driver.VMPending(ctx, n.vm.VMRef)
	if err != nil {
		return proxmox.VMPatch{}, "", fmt.Errorf("read pending changes of %s: %w", n.spec.Name, err)
	}
	var p proxmox.VMPatch
	for _, c := range cfg.Diff(n.vmSpec()) {
		if queuedAt(queued, c.Field, c.Want) {
			continue
		}
		switch c.Field {
		case keyCores:
			p.Cores = ptr(n.spec.CPU)
		case keyMemory:
			p.MemoryMiB = ptr(n.spec.MemoryMiB)
		case "tags":
			p.Tags = strings.Split(c.Want, ";")
		case "onboot":
			p.OnBoot = ptr(true)
		}
	}
	return p, cfg.Digest, nil
}

func ptr[T any](v T) *T { return &v }

func patchFields(p *proxmox.VMPatch) []string {
	var fields []string
	if p.Cores != nil {
		fields = append(fields, keyCores)
	}
	if p.MemoryMiB != nil {
		fields = append(fields, keyMemory)
	}
	if p.Tags != nil {
		fields = append(fields, "tags")
	}
	if p.OnBoot != nil {
		fields = append(fields, "onboot")
	}
	return fields
}

func (n *nodeStep) reconfigured(ctx context.Context) (bool, error) {
	p, _, err := n.patch(ctx)
	return err == nil && len(patchFields(&p)) == 0, err
}

func (n *nodeStep) reconfigure(ctx context.Context, progress steps.Progress) error {
	p, digest, err := n.patch(ctx)
	if err != nil {
		return err
	}
	fields := patchFields(&p)
	if len(fields) == 0 {
		return nil
	}
	progress("update " + n.spec.Name + ": " + strings.Join(fields, ", "))
	task, err := n.d.Driver.UpdateVM(ctx, n.vm.VMRef, p, digest)
	return await(ctx, n.d.Driver, "reconfigure "+n.spec.Name, task, err)
}

type diskGrow struct {
	slot string
	gib  int
}

// growth lists the disks the VM holds smaller than the spec, in slot order.
func (n *nodeStep) growth(ctx context.Context) ([]diskGrow, error) {
	cfg, err := n.d.Driver.VMConfig(ctx, n.vm.VMRef)
	if err != nil {
		return nil, fmt.Errorf("read config of %s: %w", n.spec.Name, err)
	}
	var out []diskGrow
	for _, want := range n.vmSpec().Disks {
		if have, ok := cfg.Disks[want.Slot]; ok && have.SizeGiB < want.SizeGiB {
			out = append(out, diskGrow{slot: want.Slot, gib: want.SizeGiB})
		}
	}
	return out, nil
}

func (n *nodeStep) grown(ctx context.Context) (bool, error) {
	g, err := n.growth(ctx)
	return err == nil && len(g) == 0, err
}

func (n *nodeStep) grow(ctx context.Context, progress steps.Progress) error {
	growth, err := n.growth(ctx)
	if err != nil {
		return err
	}
	for _, g := range growth {
		size := fmt.Sprintf("%dG", g.gib)
		progress(fmt.Sprintf("grow %s %s to %s", n.spec.Name, g.slot, size))
		task, err := n.d.Driver.ResizeDisk(ctx, n.vm.VMRef, g.slot, size)
		if err := await(ctx, n.d.Driver, "grow "+n.spec.Name+" "+g.slot, task, err); err != nil {
			return err
		}
	}
	return nil
}

func (n *nodeStep) ejected(ctx context.Context) (bool, error) {
	cfg, err := n.d.Driver.VMConfig(ctx, n.vm.VMRef)
	if err != nil {
		return false, fmt.Errorf("read config of %s: %w", n.spec.Name, err)
	}
	if cfg.CDROM != "" || !n.clearMedia {
		return cfg.CDROM == "", nil
	}
	return n.joinMediaGone(ctx)
}

// eject detaches a join ISO left after a Ready join and, when no batch in
// the plan still needs it, clears the join media as detach-join-media would
// have, token-bearing ISO included.
func (n *nodeStep) eject(ctx context.Context, progress steps.Progress) error {
	if err := ejectAll(ctx, n.d.Driver, []proxmox.VMSummary{*n.vm}, progress); err != nil {
		return err
	}
	if !n.clearMedia {
		return nil
	}
	return n.clearJoinMedia(ctx, progress)
}
