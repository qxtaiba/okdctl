package engine

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/qxtaiba/okdctl/internal/cluster"
	"github.com/qxtaiba/okdctl/internal/config"
	"github.com/qxtaiba/okdctl/internal/errtypes"
	"github.com/qxtaiba/okdctl/internal/model"
	"github.com/qxtaiba/okdctl/internal/proxmox"
)

// ActionKind names what apply does to one row of the plan.
type ActionKind string

// The actions of the spec's diff table; refuse and report change nothing.
const (
	ActCreate      ActionKind = "create"
	ActJoin        ActionKind = "join"
	ActReconfigure ActionKind = "reconfigure"
	ActPowerCycle  ActionKind = "power-cycle"
	ActGrow        ActionKind = "grow"
	ActEject       ActionKind = "eject"
	ActPrune       ActionKind = "prune"
	ActUnmanaged   ActionKind = "unmanaged"
	ActRefuse      ActionKind = "refuse"
	ActReport      ActionKind = "report"
)

const (
	pruneAll       = "*"
	keyCores       = "cores"
	keyMemory      = "memory"
	rootDiskSlot   = "scsi0"
	notReadyDetail = "node not ready (okdctl node replace, slice 5)"
	drainFirst     = "drain first"
	etcdGate       = "etcd gate before and after"
	uncordonOnly   = "uncordon only"
	waitReady      = "wait for ready, then uncordon"
	rootGrowNote   = "filesystem grows at node resize, slice 5"
)

// Action is one planned step on a row; Detail is the dry-run text after the
// kind, such as "disk scsi1 120G -> 500G" or a refusal's reason.
type Action struct {
	Kind       ActionKind
	Detail     string
	Disruptive bool
}

// PlanRow is one line of the dry-run table: the spec side, what Proxmox and
// Kubernetes hold, and the actions; an unmanaged VM has no Spec.
type PlanRow struct {
	Name    string
	Role    model.Role
	VMID    int
	Spec    *model.NodeSpec
	VM      *proxmox.VMSummary
	Config  *proxmox.VMConfig
	Node    *cluster.Node
	Actions []Action
}

// ApplyPlan is what apply would do: the rows in inventory order then the
// unmanaged VMs by VMID, the disruptive steps in execution order and the
// refusals that stop the run.
type ApplyPlan struct {
	Cluster, InfraID string
	ClusterUp        bool
	Rows             []PlanRow
	Disruptions      []string
	Refusals         []string
	st               *applyState
}

// ApplyOptions selects the unmanaged VMs to prune: none for "", every one
// for "*", else the VM of that name.
type ApplyOptions struct{ Prune string }

// applyState is what the apply steps share beyond baseState: the record, the
// observation the plan was built from and the prune selection.
type applyState struct {
	baseState
	record *model.Record
	obs    Observation
	opts   ApplyOptions
}

// Empty reports whether no row carries an action beyond report and unmanaged.
func (p *ApplyPlan) Empty() bool {
	return !p.anyAction(func(a *Action) bool { return a.Kind != ActReport && a.Kind != ActUnmanaged })
}

// Disruptive reports whether any row carries a disruptive action.
func (p *ApplyPlan) Disruptive() bool {
	return p.anyAction(func(a *Action) bool { return a.Disruptive })
}

func (p *ApplyPlan) anyAction(match func(*Action) bool) bool {
	for i := range p.Rows {
		if slices.ContainsFunc(p.Rows[i].Actions, func(a Action) bool { return match(&a) }) {
			return true
		}
	}
	return false
}

// PlanApply observes the cluster and plans the apply actions, writing
// nothing; it refuses a workspace without a record or recorded for another
// cluster.
func PlanApply(ctx context.Context, d *Deps, opts ApplyOptions) (*ApplyPlan, error) {
	if err := restoreTools(ctx, d); err != nil {
		return nil, err
	}
	obs, err := Observe(ctx, d)
	if err != nil {
		return nil, err
	}
	if obs.Record == nil {
		return nil, &errtypes.ConfigError{Msg: "no cluster record; run okdctl up"}
	}
	name := d.Cfg.Cluster.Name
	if obs.Record.Cluster != name {
		return nil, &errtypes.ConfigError{Msg: fmt.Sprintf("cluster/record.json belongs to cluster %s, not %s", obs.Record.Cluster, name)}
	}
	inv, err := model.Build(d.Cfg, obs.Record.InfraID)
	if err != nil {
		return nil, &errtypes.ConfigError{Msg: "build node model: " + err.Error(), Err: err}
	}
	rows, disruptions, refusals := planRows(&inv, &d.Cfg.Provider.Proxmox, &obs, opts)
	return &ApplyPlan{
		Cluster: name, InfraID: inv.InfraID, ClusterUp: obs.ClusterUp,
		Rows: rows, Disruptions: disruptions, Refusals: refusals,
		st: &applyState{baseState: newBaseState(d, &inv), record: obs.Record, obs: obs, opts: opts},
	}, nil
}

// planRows joins the inventory with the observation, by VMID for the VMs and
// by name for the Nodes, and maps every difference onto the diff table.
func planRows(inv *model.Inventory, px *config.ProxmoxConfig, obs *Observation, opts ApplyOptions) (rows []PlanRow, disruptions, refusals []string) {
	p := planner{inv: inv, px: px, obs: obs, opts: opts}
	for i := range inv.Nodes {
		p.rows = append(p.rows, p.nodeRow(&inv.Nodes[i]))
	}
	p.unmanagedRows()
	if named := opts.Prune; named != "" && named != pruneAll && !p.pruneNamed {
		p.refusals = append(p.refusals, "--prune="+named+": no unmanaged vm by that name")
	}
	return p.rows, p.disruptions(), p.refusals
}

type planner struct {
	inv        *model.Inventory
	px         *config.ProxmoxConfig
	obs        *Observation
	opts       ApplyOptions
	rows       []PlanRow
	refusals   []string
	pruneNamed bool
}

func (p *planner) vm(vmid int) *proxmox.VMSummary {
	if i := slices.IndexFunc(p.obs.VMs, byVMID(vmid)); i >= 0 {
		return &p.obs.VMs[i]
	}
	return nil
}

func (p *planner) config(vmid int) *proxmox.VMConfig {
	if cfg, ok := p.obs.Configs[vmid]; ok {
		return &cfg
	}
	return nil
}

func (p *planner) node(name string) *cluster.Node {
	if i := slices.IndexFunc(p.obs.Nodes, func(n cluster.Node) bool { return n.Name == name }); i >= 0 {
		return &p.obs.Nodes[i]
	}
	return nil
}

func (p *planner) refuse(r *PlanRow, reason string) {
	r.Actions = append(r.Actions, Action{Kind: ActRefuse, Detail: reason})
	p.refusals = append(p.refusals, r.Name+": "+reason)
}

func needsAPI(kind ActionKind) string {
	return fmt.Sprintf("cluster api unreachable; %s needs it", kind)
}

func (p *planner) nodeRow(n *model.NodeSpec) PlanRow {
	r := PlanRow{Name: n.Name, Role: n.Role, VMID: n.VMID, Spec: n, VM: p.vm(n.VMID), Node: p.node(n.Name)}
	if r.VM == nil {
		switch {
		case !p.obs.ClusterUp:
			p.refuse(&r, needsAPI(ActJoin))
		case r.Node != nil:
			p.refuse(&r, "node "+n.Name+" exists without its vm; delete the node or run okdctl node replace (slice 5)")
		default:
			r.Actions = []Action{{Kind: ActCreate}, {Kind: ActJoin}}
		}
		return r
	}
	if r.Config = p.config(n.VMID); r.Config != nil {
		p.diff(&r, n)
	}
	switch {
	case p.obs.ClusterUp && r.Node != nil && r.Node.Unschedulable && !hasKind(&r, ActPowerCycle):
		// A run cut short between Start and Uncordon leaves this; the cycle
		// step's leg reads the same state and finishes from there.
		detail := uncordonOnly
		if !r.Node.Ready {
			detail = waitReady
		}
		r.Actions = append(r.Actions, Action{Kind: ActPowerCycle, Detail: detail})
	case len(r.Actions) == 0 && p.obs.ClusterUp && (r.Node == nil || !r.Node.Ready):
		r.Actions = []Action{{Kind: ActReport, Detail: notReadyDetail}}
	}
	return r
}

// diff orders a row's actions reconfigure, then grow, eject and the
// refusals in config order, then the power cycle; a change already queued at
// the wanted value is not reconfigured again but still needs the cycle, and
// the boot order of a VM holding a CD-ROM follows the media's own verdict.
func (p *planner) diff(r *PlanRow, n *model.NodeSpec) {
	changes := r.Config.Diff(vmSpec(n, p.px, p.inv.InfraID, ""))
	queued := p.obs.Pending[n.VMID]
	cycle := slices.ContainsFunc(queued, func(q proxmox.Pending) bool { return needsCycle(q.Key) })
	var fields []string
	var rest []Action
	for i := range changes {
		c := &changes[i]
		switch {
		case needsCycle(c.Field):
			cycle = true
			if !queuedAt(queued, c.Field, c.Want) {
				fields = append(fields, fieldChange(c))
			}
		case c.Field == "tags" || c.Field == "onboot":
			fields = append(fields, fieldChange(c))
		case strings.HasPrefix(c.Field, "disks.") && strings.HasSuffix(c.Field, ".size"):
			rest = append(rest, diskChange(c))
		case c.Field == "ide2":
			rest = append(rest, p.mediaChange(r, c.Have))
		case c.Field == "boot" && r.Config.CDROM != "":
		default:
			rest = append(rest, Action{Kind: ActRefuse, Detail: fieldRefusal(c)})
		}
	}
	if len(fields) > 0 {
		r.Actions = append(r.Actions, Action{Kind: ActReconfigure, Detail: strings.Join(fields, ", ")})
	}
	for i := range rest {
		if rest[i].Kind == ActRefuse {
			p.refuse(r, rest[i].Detail)
		} else {
			r.Actions = append(r.Actions, rest[i])
		}
	}
	if cycle {
		p.powerCycle(r)
	}
}

func (p *planner) powerCycle(r *PlanRow) {
	if !p.obs.ClusterUp {
		p.refuse(r, needsAPI(ActPowerCycle))
		return
	}
	detail := drainFirst
	if r.Role == model.RoleMaster {
		detail = etcdGate
	}
	r.Actions = append(r.Actions, Action{Kind: ActPowerCycle, Detail: detail, Disruptive: true})
}

func needsCycle(key string) bool { return key == keyCores || key == keyMemory }

// mediaChange resumes the join of a VM still booting this cluster's join ISO
// and ejects it once the Node is Ready; the agent ISO or anything else in the
// slot is up's to detach, since ejecting it here would turn up's next run into
// an "already installed" refusal.
func (p *planner) mediaChange(r *PlanRow, volID string) Action {
	_, name, _ := strings.Cut(volID, ":iso/")
	switch {
	case !strings.HasPrefix(name, joinPrefix(p.inv.InfraID)):
		return Action{Kind: ActRefuse, Detail: "install media " + volID + " still attached; run okdctl up to finish"}
	case r.Node != nil && r.Node.Ready:
		return Action{Kind: ActEject, Detail: volID}
	case !p.obs.ClusterUp:
		return Action{Kind: ActRefuse, Detail: needsAPI(ActJoin)}
	default:
		return Action{Kind: ActJoin}
	}
}

func queuedAt(queued []proxmox.Pending, key, want string) bool {
	return slices.ContainsFunc(queued, func(q proxmox.Pending) bool { return q.Key == key && !q.Delete && q.Pending == want })
}

func fieldChange(c *proxmox.Change) string {
	have, want := cmp.Or(c.Have, "unset"), c.Want
	if c.Field == keyMemory {
		if h, err := strconv.Atoi(c.Have); err == nil {
			have = memText(h)
		}
		if w, err := strconv.Atoi(c.Want); err == nil {
			want = memText(w)
		}
	}
	return c.Field + " " + have + " -> " + want
}

func diskChange(c *proxmox.Change) Action {
	slot := strings.TrimSuffix(strings.TrimPrefix(c.Field, "disks."), ".size")
	want, errW := proxmox.ParseSize(c.Want)
	have, errH := proxmox.ParseSize(c.Have)
	switch {
	case errW != nil || errH != nil:
		return Action{Kind: ActRefuse, Detail: fmt.Sprintf("disk %s is %s, spec says %s; unreadable size", slot, c.Have, c.Want)}
	case want < have:
		return Action{Kind: ActRefuse, Detail: fmt.Sprintf("disk %s is %s, spec says %s; a disk cannot shrink", slot, c.Have, c.Want)}
	default:
		return Action{Kind: ActGrow, Detail: fmt.Sprintf("disk %s %s -> %s", slot, c.Have, c.Want)}
	}
}

func fieldRefusal(c *proxmox.Change) string {
	why := "needs a recreate"
	if c.Field == "name" || strings.HasPrefix(c.Field, "net0") {
		why = "identity"
	}
	return fmt.Sprintf("%s is %s, spec says %s; %s", c.Field, cmp.Or(c.Have, "unset"), c.Want, why)
}

func (p *planner) unmanagedRows() {
	vms := slices.Clone(p.obs.VMs)
	slices.SortFunc(vms, func(a, b proxmox.VMSummary) int { return cmp.Compare(a.VMID, b.VMID) })
	for i := range vms {
		vm := &vms[i]
		if _, ok := p.inv.ByVMID(vm.VMID); ok {
			continue
		}
		r := PlanRow{Name: vm.Name, VMID: vm.VMID, VM: vm, Config: p.config(vm.VMID)}
		shared := p.sharesName(vm)
		if shared == "" {
			r.Node = p.node(vm.Name)
		}
		switch {
		case p.opts.Prune != pruneAll && p.opts.Prune != vm.Name:
			r.Actions = []Action{{Kind: ActUnmanaged}}
		case shared != "":
			p.pruneNamed = true
			p.refuse(&r, fmt.Sprintf("vm %d shares the name %s with %s; prune it by hand", vm.VMID, vm.Name, shared))
		case !p.obs.ClusterUp:
			p.pruneNamed = true
			p.refuse(&r, needsAPI(ActPrune))
		default:
			p.pruneNamed = true
			r.Actions = []Action{{Kind: ActPrune, Detail: drainFirst, Disruptive: true}}
		}
		p.rows = append(p.rows, r)
	}
}

// sharesName names what else carries the VM's name, since prune finds the
// Node by it and would drain a spec'd node or another stray's.
func (p *planner) sharesName(vm *proxmox.VMSummary) string {
	if _, ok := p.inv.ByName(vm.Name); ok {
		return "the spec"
	}
	for i := range p.obs.VMs {
		if other := &p.obs.VMs[i]; other.Name == vm.Name && other.VMID != vm.VMID {
			return "vm " + strconv.Itoa(other.VMID)
		}
	}
	return ""
}

// disruptions lists the disruptive steps in execution order: every prune,
// then the worker power cycles, then the masters'.
func (p *planner) disruptions() []string {
	type entry struct {
		rank int
		text string
	}
	var entries []entry
	for i := range p.rows {
		r := &p.rows[i]
		for j := range r.Actions {
			a := &r.Actions[j]
			if !a.Disruptive {
				continue
			}
			rank := 1
			switch {
			case a.Kind == ActPrune:
				rank = 0
			case r.Role == model.RoleMaster:
				rank = 2
			}
			entries = append(entries, entry{rank, disruption(r, a)})
		}
	}
	slices.SortStableFunc(entries, func(a, b entry) int { return cmp.Compare(a.rank, b.rank) })
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.text)
	}
	return out
}

func disruption(r *PlanRow, a *Action) string {
	s := r.Name + " " + string(a.Kind)
	if a.Detail != "" {
		s += " (" + a.Detail + ")"
	}
	return s
}
