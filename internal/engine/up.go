package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/qxtaiba/okdctl/internal/agent"
	"github.com/qxtaiba/okdctl/internal/errtypes"
	"github.com/qxtaiba/okdctl/internal/handoff"
	"github.com/qxtaiba/okdctl/internal/model"
	"github.com/qxtaiba/okdctl/internal/proxmox"
	"github.com/qxtaiba/okdctl/internal/steps"
	"github.com/qxtaiba/okdctl/internal/workspace"
)

const vmRunning = "running"

// upState is what the fourteen steps share beyond baseState: the gate's
// record, the inputs once loaded and the result; the inventory is the preview
// until write-record names the infra-ID.
type upState struct {
	baseState
	record *model.Record
	inputs *model.Inputs
	result Result
}

// Up installs the cluster okdctl.yaml describes, resuming an interrupted run
// through each step's AlreadyDone; it refuses a workspace recorded for another
// cluster or one whose cluster answers with its install media already gone.
func Up(ctx context.Context, d *Deps) (*Result, error) {
	st, err := newUpState(ctx, d)
	if err != nil {
		return nil, err
	}
	orch := steps.NewOrchestrator(d.Reporter, steps.BuildSteps(st.steps())...)
	if err := orch.Run(ctx); err != nil {
		return nil, err
	}
	return &st.result, nil
}

// UpPlan runs the gate and the preflight and lists the steps Up would run,
// writing nothing.
func UpPlan(ctx context.Context, d *Deps) (Plan, error) {
	st, err := newUpState(ctx, d)
	if err != nil {
		return Plan{}, err
	}
	findings, err := st.findings(ctx, st.tag(), st.isoBytes())
	if err != nil {
		return Plan{}, err
	}
	defs := st.steps()
	ids := make([]string, len(defs))
	for i := range defs {
		ids[i] = string(defs[i].ID)
	}
	return Plan{Inventory: st.inv, Findings: findings, Steps: ids}, nil
}

// newUpState is the gate: a cluster that answers while its media is still
// attached resumes through post-install, detach-media and handoff.
func newUpState(ctx context.Context, d *Deps) (*upState, error) {
	obs, err := Observe(ctx, d)
	if err != nil {
		return nil, err
	}
	name, infraID := d.Cfg.Cluster.Name, model.PreviewInfraID
	if obs.Record != nil {
		if obs.Record.Cluster != name {
			return nil, &errtypes.ConfigError{Msg: fmt.Sprintf("cluster/record.json belongs to cluster %s, not %s", obs.Record.Cluster, name)}
		}
		infraID = obs.Record.InfraID
	}
	if obs.ClusterUp && obs.MediaDetached {
		return nil, &errtypes.ConfigError{Msg: fmt.Sprintf("cluster %s (%s) is already installed; use okdctl apply", name, infraID)}
	}
	inv, err := model.Build(d.Cfg, infraID)
	if err != nil {
		return nil, &errtypes.ConfigError{Msg: "build node model: " + err.Error(), Err: err}
	}
	return &upState{baseState: newBaseState(d, &inv), record: obs.Record}, nil
}

func (st *upState) steps() []steps.StepDef {
	return []steps.StepDef{
		{ID: "preflight", Name: "Check the Proxmox cluster and this host", Exec: st.preflight},
		{ID: "write-record", Name: "Write the cluster record", AlreadyDone: st.recordExists, Exec: st.writeRecord},
		{ID: "ensure-tools", Name: "Pin the installer tools", Exec: st.ensureTools},
		{ID: "render-inputs", Name: "Render the installer inputs", AlreadyDone: st.inputsRendered, Exec: st.renderInputs},
		{ID: "build-iso", Name: "Build the agent ISO", AlreadyDone: st.isoBuilt, Exec: st.buildISO},
		{ID: "upload-iso", Name: "Upload the ISO to Proxmox", AlreadyDone: st.isoUploaded, Exec: st.uploadISO},
		{ID: "create-vms", Name: "Create the VMs", AlreadyDone: st.vmsCreated, Exec: st.createVMs},
		{ID: "start-vms", Name: "Start the VMs", AlreadyDone: st.vmsRunning, Exec: st.startVMs},
		{ID: "supervise-bootstrap", Name: "Wait for bootstrap", AlreadyDone: st.bootstrapComplete, Exec: st.superviseBootstrap},
		{ID: "supervise-install", Name: "Wait for the install", AlreadyDone: st.installComplete, Exec: st.superviseInstall},
		{ID: "post-install", Name: "Settle the cluster", Exec: st.postInstall},
		{
			ID: "handoff", Name: "Apply the handoff directories", Exec: st.handoff,
			SkipWhen: func() bool { return !st.cfg.Handoff.Enabled }, SkipReason: "handoff.enabled is false",
		},
		{ID: "detach-media", Name: "Detach and delete the ISO", AlreadyDone: st.mediaDetached, Exec: st.detachMedia},
		{ID: "hand-over", Name: "Hand over", Exec: st.handOver},
	}
}

func (st *upState) tag() string {
	if st.record != nil {
		return st.record.InfraID
	}
	return ""
}

func (st *upState) media() *media { return newMedia(st.d, &st.inv) }

func (st *upState) isoExists() bool { return present(workspace.ISOPath(st.root)) }

func (st *upState) isoBytes() int64 { return fileSize(workspace.ISOPath(st.root)) }

func (st *upState) preflight(ctx context.Context, progress steps.Progress) error {
	return st.runPreflight(ctx, progress, st.tag(), st.isoBytes())
}

func (st *upState) recordExists(context.Context) (bool, error) { return st.record != nil, nil }

func (st *upState) writeRecord(_ context.Context, progress steps.Progress) error {
	infraID := model.NewInfraID(st.cfg.Cluster.Name)
	inv, err := model.Build(st.cfg, infraID)
	if err != nil {
		return fmt.Errorf("build node model: %w", err)
	}
	inputs, err := agent.LoadInputs(st.cfg, &inv, st.root)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(workspace.ClusterDir(st.root), 0o700); err != nil {
		return fmt.Errorf("create cluster dir: %w", err)
	}
	if err := handoff.EnsureLayout(st.root); err != nil {
		return err
	}
	names := make([]string, len(inv.Nodes))
	for i := range inv.Nodes {
		names[i] = inv.Nodes[i].Name
	}
	rec := &model.Record{
		InfraID: infraID, Cluster: st.cfg.Cluster.Name, Domain: st.cfg.Cluster.Domain, Created: st.d.now(),
		Release: st.cfg.Distribution.Version, InputsHash: inputs.Hash(), Nodes: names,
	}
	if err := model.SaveRecord(workspace.RecordPath(st.root), rec); err != nil {
		return err
	}
	st.record, st.inv, st.inputs = rec, inv, inputs
	progress("infra-id " + infraID)
	return nil
}

func (st *upState) loadInputs() (*model.Inputs, error) {
	if st.inputs == nil {
		in, err := agent.LoadInputs(st.cfg, &st.inv, st.root)
		if err != nil {
			return nil, err
		}
		st.inputs = in
	}
	return st.inputs, nil
}

func (st *upState) inputsRendered(context.Context) (bool, error) {
	if !st.isoExists() {
		return false, nil
	}
	in, err := st.loadInputs()
	if err != nil {
		return false, err
	}
	return st.record.InputsHash == in.Hash(), nil
}

func (st *upState) renderInputs(ctx context.Context, progress steps.Progress) error {
	in, err := st.loadInputs()
	if err != nil {
		return err
	}
	if hash := in.Hash(); hash != st.record.InputsHash {
		if err := st.rebake(ctx, hash, progress); err != nil {
			return err
		}
	}
	r, err := agent.Render(&agent.RenderInput{Cfg: st.cfg, Inv: &st.inv, PullSecret: in.PullSecret, SSHKey: in.SSHKey})
	if err != nil {
		return err
	}
	return agent.WriteInputs(st.root, &r)
}

// rebake refuses a baked-input change once a VM of the cluster exists and
// otherwise clears what the stale ISO produced, locally and on Proxmox, so
// build-iso and upload-iso run again.
func (st *upState) rebake(ctx context.Context, hash string, progress steps.Progress) error {
	vms, err := st.taggedVMs(ctx)
	if err != nil {
		return err
	}
	if len(vms) > 0 {
		return &errtypes.ConfigError{Msg: "baked inputs changed after the cluster booted; revert the change or run okdctl destroy"}
	}
	progress("baked inputs changed before any vm existed; rebuilding the iso")
	if err := st.media().deleteVolumes(ctx, progress); err != nil {
		return err
	}
	stale := []string{
		workspace.ISOPath(st.root), workspace.StateFilePath(st.root), workspace.AuthDir(st.root),
		filepath.Join(workspace.ClusterDir(st.root), "rendezvousIP"),
	}
	for _, path := range stale {
		if err := os.RemoveAll(path); err != nil {
			return fmt.Errorf("remove %s: %w", path, err)
		}
	}
	st.record.InputsHash = hash
	return model.SaveRecord(workspace.RecordPath(st.root), st.record)
}

func (st *upState) isoBuilt(context.Context) (bool, error) { return st.isoExists(), nil }

// buildISO removes a partial ISO on failure so the next run builds again;
// a kill -9 or power loss mid-write stays undetectable because spec
// principle 5 allows no marker.
func (st *upState) buildISO(ctx context.Context, progress steps.Progress) error {
	if _, err := agent.BuildISO(ctx, st.root, st.tools, progress); err != nil {
		if rmErr := os.Remove(workspace.ISOPath(st.root)); rmErr != nil && !errors.Is(rmErr, fs.ErrNotExist) {
			return fmt.Errorf("remove partial iso after %w: %w", err, rmErr)
		}
		return err
	}
	return nil
}

func (st *upState) isoUploaded(ctx context.Context) (bool, error) { return st.media().uploaded(ctx) }

func (st *upState) uploadISO(ctx context.Context, progress steps.Progress) error {
	return st.media().upload(ctx, progress)
}

func (st *upState) vmsCreated(ctx context.Context) (bool, error) {
	return st.haveVMs(ctx, st.inv.Nodes)
}

func (st *upState) createVMs(ctx context.Context, progress steps.Progress) error {
	return st.createVMsFor(ctx, st.inv.Nodes, st.media().volID, progress)
}

func (st *upState) vmsRunning(ctx context.Context) (bool, error) {
	return st.runningVMs(ctx, st.inv.Nodes)
}

func (st *upState) startVMs(ctx context.Context, progress steps.Progress) error {
	return st.startVMsFor(ctx, st.inv.Nodes, progress)
}

func (st *upState) bootstrapComplete(ctx context.Context) (bool, error) {
	return st.clusterSays(ctx, st.oc.BootstrapComplete)
}

func (st *upState) installComplete(ctx context.Context) (bool, error) {
	return st.clusterSays(ctx, st.oc.ClusterVersionAvailable)
}

func (st *upState) supervise(ctx context.Context, progress steps.Progress, phase agent.Phase, approve func(context.Context) error) error {
	rv, err := agent.OpenRendezvous(st.root)
	if err != nil {
		return err
	}
	return st.d.supervise(ctx, &agent.SuperviseDeps{
		Root: st.root, Tools: st.tools, Rendezvous: rv, Inv: &st.inv,
		Reset: st.resetNode, ApproveCSRs: approve, Progress: progress, Now: st.d.Now,
	}, phase)
}

func (st *upState) superviseBootstrap(ctx context.Context, progress steps.Progress) error {
	return st.supervise(ctx, progress, agent.PhaseBootstrap, nil)
}

// superviseInstall re-tightens cluster/ afterwards: wait-for install-complete
// rewrites auth/kubeconfig with the router CA at the installer's 0640.
func (st *upState) superviseInstall(ctx context.Context, progress steps.Progress) error {
	if err := st.supervise(ctx, progress, agent.PhaseInstall, st.approveCSRs); err != nil {
		return err
	}
	return agent.LockDown(st.root)
}

func (st *upState) resetNode(ctx context.Context, name string) error {
	n, ok := st.inv.ByName(name)
	if !ok {
		return fmt.Errorf("reset %s: not in the inventory", name)
	}
	task, err := st.d.Driver.Reset(ctx, proxmox.VMRef{Node: n.Host, VMID: n.VMID})
	return await(ctx, st.d.Driver, "reset "+name, task, err)
}

// approveCSRs approves the kubelet CSRs of inventory nodes only once the
// in-cluster controller that normally approves them is gone.
func (st *upState) approveCSRs(ctx context.Context) error {
	running, err := st.oc.ControllerRunning(ctx)
	if err != nil || running {
		return err
	}
	return st.approveExpected(ctx, &st.inv)
}

func (st *upState) mediaDetached(ctx context.Context) (bool, error) {
	vms, err := st.taggedVMs(ctx)
	if err != nil {
		return false, err
	}
	configs, _, err := vmConfigs(ctx, st.d.Driver, vms)
	if err != nil {
		return false, err
	}
	return st.media().detached(ctx, configs)
}

func (st *upState) detachMedia(ctx context.Context, progress steps.Progress) error {
	vms, err := st.taggedVMs(ctx)
	if err != nil {
		return err
	}
	return st.media().detach(ctx, vms, progress)
}

func (st *upState) handoff(ctx context.Context, progress steps.Progress) error {
	return handoff.Apply(ctx, st.oc, st.root, progress)
}

func (st *upState) handOver(_ context.Context, progress steps.Progress) error {
	fqdn := st.cfg.Cluster.Name + "." + st.cfg.Cluster.Domain
	api, ingress := st.inv.APIVIP.String(), st.inv.IngressVIP.String()
	st.result = Result{
		KubeconfigPath: workspace.KubeconfigPath(st.root),
		PasswordPath:   workspace.KubeadminPasswordPath(st.root),
		DNSRecords: []string{
			"api." + fqdn + " A " + api,
			"api-int." + fqdn + " A " + api,
			"*.apps." + fqdn + " A " + ingress,
		},
	}
	progress("kubeconfig: " + st.result.KubeconfigPath)
	progress("kubeadmin password: " + st.result.PasswordPath)
	for _, r := range st.result.DNSRecords {
		progress("dns record to keep: " + r)
	}
	return nil
}
