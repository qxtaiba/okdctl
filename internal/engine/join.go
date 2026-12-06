package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/qxtaiba/okdctl/internal/agent"
	"github.com/qxtaiba/okdctl/internal/cluster"
	"github.com/qxtaiba/okdctl/internal/executor"
	"github.com/qxtaiba/okdctl/internal/model"
	"github.com/qxtaiba/okdctl/internal/proxmox"
	"github.com/qxtaiba/okdctl/internal/steps"
	"github.com/qxtaiba/okdctl/internal/workspace"
)

// joinISOMaxAge is how long a built join ISO is reused: the agent-auth token
// inside lasts 48 h.
const joinISOMaxAge = 24 * time.Hour

func joinPrefix(infraID string) string { return "okd-" + infraID + "-join-" }

// joinBatch is the nodes one apply run adds through a single node-image ISO;
// vmsExist says the plan found every one of them created already, so there
// is nothing to build or upload.
type joinBatch struct {
	*applyState
	nodes    []model.NodeSpec
	name     string
	config   []byte
	vmsExist bool
}

func (st *applyState) join(nodes []model.NodeSpec, vmsExist bool) *joinBatch {
	names := make([]string, len(nodes))
	for i := range nodes {
		names[i] = nodes[i].Name
	}
	return &joinBatch{applyState: st, nodes: nodes, name: agent.JoinISOName(st.inv.InfraID, names), vmsExist: vmsExist}
}

func (j *joinBatch) steps() []steps.StepDef {
	return []steps.StepDef{
		{
			ID: "render-join", Name: "Render the join inputs", Exec: j.render,
			SkipWhen: func() bool { return j.vmsExist }, SkipReason: "vms already exist",
		},
		{ID: "build-join-iso", Name: "Build the join ISO", AlreadyDone: j.isoUsable, Exec: j.buildISO},
		{ID: "upload-join-iso", Name: "Upload the join ISO to Proxmox", AlreadyDone: j.isoUploaded, Exec: j.uploadISO},
		{ID: "create-vms", Name: "Create the VMs", AlreadyDone: j.vmsCreated, Exec: j.createVMs},
		{ID: "start-vms", Name: "Start the VMs", AlreadyDone: j.vmsRunning, Exec: j.startVMs},
		{ID: "monitor-join", Name: "Wait for the nodes to join", AlreadyDone: j.joined, Exec: j.monitor},
		{ID: "detach-join-media", Name: "Detach and delete the join ISO", AlreadyDone: j.mediaDetached, Exec: j.detachMedia},
	}
}

func (j *joinBatch) path() string    { return agent.JoinISOPath(j.root, j.name) }
func (j *joinBatch) media() *media   { return newJoinMedia(j.d, &j.inv, j.name) }
func (j *joinBatch) isoBytes() int64 { return fileSize(j.path()) }

// inventory is the batch alone, so only its nodes' CSRs are approved.
func (j *joinBatch) inventory() *model.Inventory {
	return &model.Inventory{InfraID: j.inv.InfraID, Nodes: j.nodes}
}

func (j *joinBatch) render(_ context.Context, progress steps.Progress) error {
	in, err := agent.LoadInputs(j.cfg, &j.inv, j.root)
	if err != nil {
		return err
	}
	config, err := agent.RenderJoin(&agent.RenderInput{Cfg: j.cfg, Inv: &j.inv, PullSecret: in.PullSecret, SSHKey: in.SSHKey}, j.nodes)
	if err != nil {
		return err
	}
	j.config = config
	for i := range j.nodes {
		progress("join " + j.nodes[i].Name + " through " + j.name)
	}
	return nil
}

// isoUsable is every batch VM existing, whatever the local file, or else a
// local ISO younger than 24 h: the VMs boot the volume they were created
// with and a rebuild would swap it under them.
func (j *joinBatch) isoUsable(ctx context.Context) (bool, error) {
	if have, err := j.haveVMs(ctx, j.nodes); err != nil || have {
		return have, err
	}
	fi, err := os.Stat(j.path())
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("stat join iso: %w", err)
	}
	return j.d.now().Sub(fi.ModTime()) < joinISOMaxAge, nil
}

// buildISO clears the join directory on failure so the next run renders and
// builds afresh instead of meeting a partial image.
func (j *joinBatch) buildISO(ctx context.Context, progress steps.Progress) error {
	if j.config == nil {
		return errors.New("build join iso: inputs not rendered")
	}
	pullSecret := agent.InputPath(j.root, j.cfg.Files.PullSecret)
	_, err := agent.BuildJoinISO(ctx, j.root, j.tools, workspace.KubeconfigPath(j.root), pullSecret, j.config, j.name, progress)
	if err != nil {
		if rmErr := os.RemoveAll(workspace.JoinDir(j.root)); rmErr != nil {
			return fmt.Errorf("remove join dir after %w: %w", err, rmErr)
		}
		return err
	}
	return nil
}

func (j *joinBatch) isoUploaded(ctx context.Context) (bool, error) {
	if have, err := j.haveVMs(ctx, j.nodes); err != nil || have {
		return have, err
	}
	return j.media().uploaded(ctx)
}

func (j *joinBatch) uploadISO(ctx context.Context, progress steps.Progress) error {
	return j.media().upload(ctx, progress)
}

func (j *joinBatch) vmsCreated(ctx context.Context) (bool, error) { return j.haveVMs(ctx, j.nodes) }

func (j *joinBatch) createVMs(ctx context.Context, progress steps.Progress) error {
	return j.createVMsFor(ctx, j.nodes, j.media().volID, progress)
}

func (j *joinBatch) vmsRunning(ctx context.Context) (bool, error) { return j.runningVMs(ctx, j.nodes) }

func (j *joinBatch) startVMs(ctx context.Context, progress steps.Progress) error {
	return j.startVMsFor(ctx, j.nodes, progress)
}

func (j *joinBatch) joined(ctx context.Context) (bool, error) {
	return j.clusterSays(ctx, func(ctx context.Context) (bool, error) {
		pending, err := j.notReady(ctx)
		return pending == "", err
	})
}

// notReady names the batch nodes the cluster does not yet report Ready.
func (j *joinBatch) notReady(ctx context.Context) (string, error) {
	nodes, err := j.oc.Nodes(ctx)
	if err != nil {
		return "", err
	}
	var waiting []string
	for i := range j.nodes {
		name := j.nodes[i].Name
		k := slices.IndexFunc(nodes, func(n cluster.Node) bool { return n.Name == name })
		if k < 0 || !nodes[k].Ready {
			waiting = append(waiting, name)
		}
	}
	if len(waiting) == 0 {
		return "", nil
	}
	return "nodes not ready: " + strings.Join(waiting, ", "), nil
}

// monitor streams oc adm node-image monitor beside the poll that approves
// the batch's kubelet CSRs and waits for Ready; the poll's verdict is the
// step's, and its end stops the monitor.
func (j *joinBatch) monitor(ctx context.Context, progress steps.Progress) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var g errgroup.Group
	g.Go(func() error {
		j.watch(ctx, progress)
		return nil
	})
	g.Go(func() error {
		defer cancel()
		return poll(ctx, j.poll.csrEvery, j.poll.joinBudget, progress, "node join", j.approveThenCheck)
	})
	return g.Wait()
}

func (j *joinBatch) approveThenCheck(ctx context.Context) (string, error) {
	if err := j.approveExpected(ctx, j.inventory()); err != nil {
		return "", err
	}
	return j.notReady(ctx)
}

// watch reports the monitor's lines and its exit; a failing monitor never
// fails the join.
func (j *joinBatch) watch(ctx context.Context, progress steps.Progress) {
	ips := make([]string, len(j.nodes))
	for i := range j.nodes {
		ips[i] = j.nodes[i].IP.String()
	}
	proc, err := j.oc.Ex.Start(ctx, func(l executor.Line) { progress(l.Text) }, j.oc.Bin,
		"--kubeconfig", j.oc.Kubeconfig, "adm", "node-image", "monitor", "--ip-addresses", strings.Join(ips, ","))
	if err != nil {
		progress("node-image monitor: " + err.Error())
		return
	}
	res, err := proc.Wait()
	switch {
	case ctx.Err() != nil:
		progress("node-image monitor stopped")
	case err != nil:
		progress("node-image monitor: " + err.Error())
	default:
		progress(fmt.Sprintf("node-image monitor exited %d", res.ExitCode))
	}
}

func (j *joinBatch) batchVMs(ctx context.Context) ([]proxmox.VMSummary, error) {
	vms, err := j.taggedVMs(ctx)
	if err != nil {
		return nil, err
	}
	inv := j.inventory()
	return slices.DeleteFunc(vms, func(vm proxmox.VMSummary) bool {
		_, ok := inv.ByVMID(vm.VMID)
		return !ok
	}), nil
}

func (j *joinBatch) mediaDetached(ctx context.Context) (bool, error) {
	vms, err := j.batchVMs(ctx)
	if err != nil {
		return false, err
	}
	for i := range vms {
		cfg, err := j.d.Driver.VMConfig(ctx, vms[i].VMRef)
		if err != nil {
			return false, fmt.Errorf("read config of %s: %w", vms[i].Name, err)
		}
		if cfg.CDROM != "" {
			return false, nil
		}
	}
	return j.joinMediaGone(ctx)
}

// detachMedia ejects the join ISO from the batch's VMs, then clears the
// cluster's join media.
func (j *joinBatch) detachMedia(ctx context.Context, progress steps.Progress) error {
	vms, err := j.batchVMs(ctx)
	if err != nil {
		return err
	}
	if err := ejectAll(ctx, j.d.Driver, vms, progress); err != nil {
		return err
	}
	return j.clearJoinMedia(ctx, progress)
}

// joinMediaGone reports whether no host lists a join volume of the cluster
// and the join directory is gone.
func (st *applyState) joinMediaGone(ctx context.Context) (bool, error) {
	listed, err := newMedia(st.d, &st.inv).anyByPrefix(ctx, joinPrefix(st.inv.InfraID))
	if err != nil || listed {
		return false, err
	}
	return !present(workspace.JoinDir(st.root)), nil
}

// clearJoinMedia deletes every join volume of the cluster from the placement
// hosts and removes the join directory with the ISO and its token inside.
func (st *applyState) clearJoinMedia(ctx context.Context, progress steps.Progress) error {
	if err := newMedia(st.d, &st.inv).deleteByPrefix(ctx, joinPrefix(st.inv.InfraID), progress); err != nil {
		return err
	}
	if err := os.RemoveAll(workspace.JoinDir(st.root)); err != nil {
		return fmt.Errorf("remove join dir: %w", err)
	}
	return nil
}
