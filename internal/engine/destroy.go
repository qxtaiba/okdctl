package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/qxtaiba/okdctl/internal/errtypes"
	"github.com/qxtaiba/okdctl/internal/model"
	"github.com/qxtaiba/okdctl/internal/proxmox"
	"github.com/qxtaiba/okdctl/internal/steps"
	"github.com/qxtaiba/okdctl/internal/workspace"
)

// ErrAmbiguousTag reports several <cluster>-<6 hex> tags on the VMs and no
// record to pick one; it is wrapped with the tags.
var ErrAmbiguousTag = errors.New("several cluster tags found")

// DestroyPlan is what Destroy removes: the VMs carrying the cluster's tag,
// the ISO volumes with their host and the workspace paths.
type DestroyPlan struct {
	Cluster, InfraID string
	VMs              []proxmox.VMSummary
	Volumes          []string
	Paths            []string
	st               *destroyState
}

// destroyState is what the destroy steps share: the deps, the resolved tag
// and the cluster's media, nil when no tag was found.
type destroyState struct {
	d       *Deps
	infraID string
	media   *media
}

// Empty reports whether nothing carries the tag and the workspace holds no
// cluster/ directory.
func (p *DestroyPlan) Empty() bool {
	return len(p.VMs) == 0 && len(p.Volumes) == 0 && len(p.Paths) == 0
}

// PlanDestroy resolves the tag (the record's infra-ID, else the one
// <cluster>-<6 hex> tag found on the VMs) and lists what Destroy removes,
// writing nothing; a failed listing is an error, so nothing is destroyed on
// a listing that cannot be trusted.
func PlanDestroy(ctx context.Context, d *Deps) (*DestroyPlan, error) {
	name := d.Cfg.Cluster.Name
	rec, err := model.LoadRecord(workspace.RecordPath(d.Root))
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, &errtypes.ConfigError{Msg: err.Error(), Err: err}
	case rec.Cluster != name:
		return nil, &errtypes.ConfigError{Msg: fmt.Sprintf("cluster/record.json belongs to cluster %s, not %s", rec.Cluster, name)}
	}
	vms, err := d.Driver.ListVMs(ctx)
	if err != nil {
		return nil, fmt.Errorf("list vms: %w", err)
	}
	infraID, err := clusterTag(rec, vms, name)
	if err != nil {
		return nil, err
	}
	plan := &DestroyPlan{Cluster: name, InfraID: infraID, st: &destroyState{d: d, infraID: infraID}}
	if infraID != "" {
		inv, err := model.Build(d.Cfg, infraID)
		if err != nil {
			return nil, &errtypes.ConfigError{Msg: "build node model: " + err.Error(), Err: err}
		}
		plan.st.media = newMedia(d, &inv)
		plan.VMs = taggedVMs(vms, infraID)
		if plan.Volumes, err = plan.st.volumes(ctx); err != nil {
			return nil, err
		}
	}
	if dir := workspace.ClusterDir(d.Root); present(dir) {
		plan.Paths = []string{dir}
	}
	return plan, nil
}

// clusterTag is the record's infra-ID, else the one tag of the form
// <cluster>-<6 hex> across vms, "" when none carries one.
func clusterTag(rec *model.Record, vms []proxmox.VMSummary, cluster string) (string, error) {
	if rec != nil {
		return rec.InfraID, nil
	}
	re := regexp.MustCompile("^" + regexp.QuoteMeta(cluster) + "-[0-9a-f]{6}$")
	var tags []string
	for i := range vms {
		for _, tag := range vms[i].Tags {
			if re.MatchString(tag) && !slices.Contains(tags, tag) {
				tags = append(tags, tag)
			}
		}
	}
	slices.Sort(tags)
	switch len(tags) {
	case 0:
		return "", nil
	case 1:
		return tags[0], nil
	default:
		return "", fmt.Errorf("%w: %s", ErrAmbiguousTag, strings.Join(tags, ", "))
	}
}

// Destroy runs stop-vms, delete-vms, delete-isos and delete-workspace, each
// skipping itself when a fresh look shows it done; the record goes last, only
// once a fresh listing shows no VM still tagged.
func Destroy(ctx context.Context, plan *DestroyPlan) error {
	st := plan.st
	orch := steps.NewOrchestrator(st.d.Reporter, steps.BuildSteps(st.steps())...)
	return orch.Run(ctx)
}

func (st *destroyState) steps() []steps.StepDef {
	return []steps.StepDef{
		{ID: "stop-vms", Name: "Stop the VMs", AlreadyDone: st.vmsStopped, Exec: st.stopVMs},
		{ID: "delete-vms", Name: "Delete the VMs", AlreadyDone: st.vmsGone, Exec: st.deleteVMs},
		{
			ID: "delete-isos", Name: "Delete the ISO volumes", AlreadyDone: st.isosGone, Exec: st.deleteISOs,
			SkipWhen: func() bool { return st.media == nil }, SkipReason: "no cluster tag",
		},
		{ID: "delete-workspace", Name: "Remove cluster/", AlreadyDone: st.workspaceGone, Exec: st.deleteWorkspace},
	}
}

func (st *destroyState) prefix() string { return "okd-" + st.infraID + "-" }

// volumes lists every <storage>:iso/okd-<infraID>-* volume on the placement
// hosts as "<volid> on <host>".
func (st *destroyState) volumes(ctx context.Context) ([]string, error) {
	hosts, err := st.media.hosts(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, h := range hosts {
		vols, err := st.media.volumesByPrefix(ctx, h, st.prefix())
		if err != nil {
			return nil, err
		}
		for i := range vols {
			out = append(out, vols[i].VolID+" on "+h)
		}
	}
	return out, nil
}

func (st *destroyState) taggedVMs(ctx context.Context) ([]proxmox.VMSummary, error) {
	if st.infraID == "" {
		return nil, nil
	}
	vms, err := st.d.Driver.ListVMs(ctx)
	if err != nil {
		return nil, fmt.Errorf("list vms: %w", err)
	}
	return taggedVMs(vms, st.infraID), nil
}

func (st *destroyState) vmsStopped(ctx context.Context) (bool, error) {
	vms, err := st.taggedVMs(ctx)
	if err != nil {
		return false, err
	}
	return !slices.ContainsFunc(vms, func(vm proxmox.VMSummary) bool { return vm.Status == vmRunning }), nil
}

// stopVMs stops hard: the cluster is going, so no guest gets a shutdown.
func (st *destroyState) stopVMs(ctx context.Context, progress steps.Progress) error {
	vms, err := st.taggedVMs(ctx)
	if err != nil {
		return err
	}
	for i := range vms {
		vm := &vms[i]
		if vm.Status != vmRunning {
			continue
		}
		progress("stop " + vm.Name)
		task, err := st.d.Driver.Stop(ctx, vm.VMRef)
		if err := await(ctx, st.d.Driver, "stop "+vm.Name, task, err); err != nil {
			return err
		}
	}
	return nil
}

func (st *destroyState) vmsGone(ctx context.Context) (bool, error) {
	vms, err := st.taggedVMs(ctx)
	return len(vms) == 0, err
}

func (st *destroyState) deleteVMs(ctx context.Context, progress steps.Progress) error {
	vms, err := st.taggedVMs(ctx)
	if err != nil {
		return err
	}
	for i := range vms {
		vm := &vms[i]
		progress(fmt.Sprintf("delete %s (vmid %d)", vm.Name, vm.VMID))
		task, err := st.d.Driver.DeleteVM(ctx, vm.VMRef)
		if err := await(ctx, st.d.Driver, "delete "+vm.Name, task, err); err != nil {
			return err
		}
	}
	return nil
}

func (st *destroyState) isosGone(ctx context.Context) (bool, error) {
	listed, err := st.media.anyByPrefix(ctx, st.prefix())
	return !listed, err
}

func (st *destroyState) deleteISOs(ctx context.Context, progress steps.Progress) error {
	return st.media.deleteByPrefix(ctx, st.prefix(), progress)
}

func (st *destroyState) workspaceGone(context.Context) (bool, error) {
	return !present(workspace.ClusterDir(st.d.Root)), nil
}

// deleteWorkspace removes everything under cluster/ but the record, then
// asks Proxmox once more: a VM still tagged keeps the record, so a later run
// can find the cluster again.
func (st *destroyState) deleteWorkspace(ctx context.Context, progress steps.Progress) error {
	dir := workspace.ClusterDir(st.d.Root)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("read cluster dir: %w", err)
	}
	for _, e := range entries {
		if e.Name() == workspace.RecordFile {
			continue
		}
		path := filepath.Join(dir, e.Name())
		progress("remove " + path)
		if err := os.RemoveAll(path); err != nil {
			return fmt.Errorf("remove %s: %w", path, err)
		}
	}
	vms, err := st.taggedVMs(ctx)
	if err != nil {
		return err
	}
	if len(vms) > 0 {
		return fmt.Errorf("vm %s (%d) still carries %s", vms[0].Name, vms[0].VMID, st.infraID)
	}
	progress("remove " + dir)
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("remove cluster dir: %w", err)
	}
	return nil
}
