package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/qxtaiba/okdctl/internal/cluster"
	"github.com/qxtaiba/okdctl/internal/executor"
	"github.com/qxtaiba/okdctl/internal/model"
	"github.com/qxtaiba/okdctl/internal/proxmox"
	"github.com/qxtaiba/okdctl/internal/steps"
)

const vmStopped = "stopped"

// rolling is the disruptive tail of one apply run: every prune, then the
// power cycles of the workers and then the masters, the before_next_node
// hook leading in to every disruptive step after the first.
type rolling struct {
	*applyState
	defs       []steps.StepDef
	disruptive int
}

func (st *applyState) rolling(rows []PlanRow) []steps.StepDef {
	r := &rolling{applyState: st}
	for i := range rows {
		if row := &rows[i]; row.Spec == nil && row.VM != nil && hasKind(row, ActPrune) {
			r.add(r.pruneStep(row), row.Name, true)
		}
	}
	for _, role := range []model.Role{model.RoleWorker, model.RoleMaster} {
		for i := range rows {
			if row := &rows[i]; row.Role == role && row.VM != nil && hasKind(row, ActPowerCycle) {
				r.add(r.cycleStep(row), row.Name, disruptive(row, ActPowerCycle))
			}
		}
	}
	return r.defs
}

// add appends the step, led in by the hook when it is a disruptive step
// after the first; an uncordon-only cycle neither takes a hook nor counts.
func (r *rolling) add(def *steps.StepDef, name string, disruptive bool) {
	if disruptive {
		if r.disruptive > 0 {
			r.defs = append(r.defs, r.hookStep(name, def.AlreadyDone))
		}
		r.disruptive++
	}
	r.defs = append(r.defs, *def)
}

// hookStep shares the led step's AlreadyDone: a node with nothing left to
// do needs no gate, and a hook that failed or was interrupted runs again on
// the resume before its node.
func (r *rolling) hookStep(name string, done func(context.Context) (bool, error)) steps.StepDef {
	command := r.cfg.Lifecycle.BeforeNextNode.Command
	return steps.StepDef{
		ID: steps.StepID("hook:" + name), Name: "Run the before_next_node hook before " + name,
		SkipWhen: func() bool { return command == "" }, SkipReason: "hook command empty",
		AlreadyDone: done,
		Exec:        func(ctx context.Context, progress steps.Progress) error { return r.hook(ctx, name, progress) },
	}
}

// hook runs the command under its own timeout, which is reported as the
// hook's failure and never as the run's cancellation.
func (r *rolling) hook(ctx context.Context, name string, progress steps.Progress) error {
	h := &r.cfg.Lifecycle.BeforeNextNode
	hookCtx := ctx
	if h.Timeout > 0 {
		var cancel context.CancelFunc
		hookCtx, cancel = context.WithTimeout(ctx, h.Timeout)
		defer cancel()
	}
	progress("run before_next_node hook for " + name)
	ex := executor.New(executor.WithEnv([]string{"OKDCTL_NODE=" + name}))
	res, err := ex.Run(hookCtx, "/bin/sh", "-c", h.Command)
	for _, out := range []string{res.Stdout, res.Stderr} {
		for line := range strings.Lines(out) {
			progress(strings.TrimRight(line, "\n"))
		}
	}
	switch {
	case err != nil && ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("before_next_node hook for %s: timed out after %s", name, h.Timeout)
	case err != nil:
		return fmt.Errorf("before_next_node hook for %s: %w", name, err)
	case res.ExitCode != 0:
		return fmt.Errorf("before_next_node hook for %s: exit %d", name, res.ExitCode)
	}
	return nil
}

func (r *rolling) pruneStep(row *PlanRow) *steps.StepDef {
	vm := *row.VM
	return &steps.StepDef{
		ID: steps.StepID("prune:" + row.Name), Name: "Drain and delete " + row.Name,
		AlreadyDone: func(ctx context.Context) (bool, error) { return r.vmGone(ctx, vm.VMID) },
		Exec:        func(ctx context.Context, progress steps.Progress) error { return r.prune(ctx, &vm, progress) },
	}
}

func (r *rolling) vmGone(ctx context.Context, vmid int) (bool, error) {
	vms, err := r.taggedVMs(ctx)
	if err != nil {
		return false, err
	}
	return slices.IndexFunc(vms, byVMID(vmid)) < 0, nil
}

// prune drains and deletes the Node when the cluster still has one, then
// stops the VM if it runs and deletes it.
func (r *rolling) prune(ctx context.Context, vm *proxmox.VMSummary, progress steps.Progress) error {
	node, err := r.node(ctx, vm.Name)
	if err != nil {
		return err
	}
	if node != nil {
		if err := r.drain(ctx, vm.Name, progress); err != nil {
			return err
		}
		progress("delete node " + vm.Name)
		if err := r.oc.DeleteNode(ctx, vm.Name); err != nil {
			return err
		}
	}
	status, err := r.d.Driver.Status(ctx, vm.VMRef)
	if err != nil {
		return fmt.Errorf("read status of %s: %w", vm.Name, err)
	}
	if status.Status == vmRunning {
		progress("stop " + vm.Name)
		task, err := r.d.Driver.Stop(ctx, vm.VMRef)
		if err := await(ctx, r.d.Driver, "stop "+vm.Name, task, err); err != nil {
			return err
		}
	}
	progress("delete vm " + vm.Name)
	task, err := r.d.Driver.DeleteVM(ctx, vm.VMRef)
	return await(ctx, r.d.Driver, "delete "+vm.Name, task, err)
}

func (r *rolling) cycleStep(row *PlanRow) *steps.StepDef {
	name, ref, master := row.Name, row.VM.VMRef, row.Role == model.RoleMaster
	return &steps.StepDef{
		ID: steps.StepID("power-cycle:" + name), Name: "Power-cycle " + name,
		AlreadyDone: func(ctx context.Context) (bool, error) { return r.cycled(ctx, name, ref) },
		Exec: func(ctx context.Context, progress steps.Progress) error {
			return r.powerCycle(ctx, name, ref, master, progress)
		},
	}
}

// cycleLeg is where an interrupted cycle left the node, in execution order.
type cycleLeg int

const (
	fullCycle cycleLeg = iota
	startLeg
	readyLeg
	uncordonLeg
	cycleDone
)

// leg reads the VM and its Node: a stopped VM needs the start leg alone (its
// pods died with it, so a drain would only wait out its timeout); a running
// VM with nothing queued whose Node is cordoned needs the ready wait while it
// boots and the uncordon once Ready, and nothing when schedulable and Ready;
// anything else, a schedulable NotReady node included, the full cycle.
func (r *rolling) leg(ctx context.Context, name string, ref proxmox.VMRef) (cycleLeg, error) {
	status, err := r.d.Driver.Status(ctx, ref)
	if err != nil {
		return fullCycle, fmt.Errorf("read status of %s: %w", name, err)
	}
	if status.Status == vmStopped {
		return startLeg, nil
	}
	queued, err := r.d.Driver.VMPending(ctx, ref)
	if err != nil {
		return fullCycle, fmt.Errorf("read pending changes of %s: %w", name, err)
	}
	node, err := r.node(ctx, name)
	if err != nil {
		return fullCycle, err
	}
	switch {
	case len(queued) > 0 || node == nil:
		return fullCycle, nil
	case node.Ready && node.Unschedulable:
		return uncordonLeg, nil
	case node.Ready:
		return cycleDone, nil
	case node.Unschedulable:
		return readyLeg, nil
	default:
		return fullCycle, nil
	}
}

func (r *rolling) cycled(ctx context.Context, name string, ref proxmox.VMRef) (bool, error) {
	leg, err := r.leg(ctx, name, ref)
	return leg == cycleDone, err
}

// powerCycle resumes where the last run stopped: the full cycle drains the
// node and shuts it down from inside, the start leg boots the stopped VM, the
// ready leg waits for the Node Ready, the uncordon leg reopens it; a master
// passes the etcd gate before a full cycle and after every leg.
func (r *rolling) powerCycle(ctx context.Context, name string, ref proxmox.VMRef, master bool, progress steps.Progress) error {
	leg, err := r.leg(ctx, name, ref)
	if err != nil {
		return err
	}
	switch leg {
	case fullCycle:
		if master {
			if err := r.etcdGate(ctx, progress); err != nil {
				return err
			}
		}
		if err := r.shutDown(ctx, name, ref, progress); err != nil {
			return err
		}
		fallthrough
	case startLeg:
		if err := r.boot(ctx, name, ref, progress); err != nil {
			return err
		}
		fallthrough
	case readyLeg:
		if err := poll(ctx, r.poll.readyEvery, r.poll.readyBudget, progress, "node "+name, r.ready(name)); err != nil {
			return err
		}
		fallthrough
	case uncordonLeg:
		progress("uncordon " + name)
		if err := r.oc.Uncordon(ctx, name); err != nil {
			return err
		}
	case cycleDone:
	}
	if master {
		return r.etcdGate(ctx, progress)
	}
	return nil
}

func (r *rolling) shutDown(ctx context.Context, name string, ref proxmox.VMRef, progress steps.Progress) error {
	if err := r.drain(ctx, name, progress); err != nil {
		return err
	}
	progress("shut down " + name)
	if err := r.oc.Poweroff(ctx, name); err != nil {
		return err
	}
	return poll(ctx, r.poll.stopEvery, r.poll.stopBudget, progress, "vm "+name, r.stopped(name, ref))
}

func (r *rolling) boot(ctx context.Context, name string, ref proxmox.VMRef, progress steps.Progress) error {
	progress("start " + name)
	task, err := r.d.Driver.Start(ctx, ref)
	return await(ctx, r.d.Driver, "start "+name, task, err)
}

func (r *rolling) drain(ctx context.Context, name string, progress steps.Progress) error {
	progress("cordon " + name)
	if err := r.oc.Cordon(ctx, name); err != nil {
		return err
	}
	progress("drain " + name)
	return r.oc.Drain(ctx, name, r.cfg.Lifecycle.DrainTimeout, progress)
}

func (r *rolling) etcdGate(ctx context.Context, progress steps.Progress) error {
	ok, reason, err := r.oc.EtcdGate(ctx)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("etcd gate: %s", reason)
	}
	progress("etcd gate: 3 members available, none degraded or progressing")
	return nil
}

func (r *rolling) stopped(name string, ref proxmox.VMRef) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		status, err := r.d.Driver.Status(ctx, ref)
		if err != nil {
			return "", err
		}
		if status.Status == vmStopped {
			return "", nil
		}
		return "vm " + name + " still " + status.Status, nil
	}
}

func (r *rolling) ready(name string) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		node, err := r.node(ctx, name)
		if err != nil {
			return "", err
		}
		if node != nil && node.Ready {
			return "", nil
		}
		return "node " + name + " not ready", nil
	}
}

func (r *rolling) node(ctx context.Context, name string) (*cluster.Node, error) {
	nodes, err := r.oc.Nodes(ctx)
	if err != nil {
		return nil, err
	}
	if i := slices.IndexFunc(nodes, func(n cluster.Node) bool { return n.Name == name }); i >= 0 {
		return &nodes[i], nil
	}
	return nil, nil
}
