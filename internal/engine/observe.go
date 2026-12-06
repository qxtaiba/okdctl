package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/qxtaiba/okdctl/internal/agent"
	"github.com/qxtaiba/okdctl/internal/cluster"
	"github.com/qxtaiba/okdctl/internal/errtypes"
	"github.com/qxtaiba/okdctl/internal/model"
	"github.com/qxtaiba/okdctl/internal/proxmox"
	"github.com/qxtaiba/okdctl/internal/workspace"
)

const clusterProbeTimeout = 15 * time.Second

// Observe reads the cluster record, the VMs carrying its tag with their
// configs and queued changes, where its install media still lives and, when
// the installed cluster answers, its Nodes; a failed Proxmox query is an
// error, never an empty observation.
func Observe(ctx context.Context, d *Deps) (Observation, error) {
	var obs Observation
	rec, err := model.LoadRecord(workspace.RecordPath(d.Root))
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return obs, &errtypes.ConfigError{Msg: err.Error(), Err: err}
	default:
		obs.Record = rec
		vms, err := d.Driver.ListVMs(ctx)
		if err != nil {
			return obs, fmt.Errorf("list vms: %w", err)
		}
		obs.VMs = taggedVMs(vms, rec.InfraID)
		if obs.Configs, obs.Pending, err = vmConfigs(ctx, d.Driver, obs.VMs); err != nil {
			return obs, err
		}
		inv, err := model.Build(d.Cfg, rec.InfraID)
		if err != nil {
			return obs, fmt.Errorf("build node model: %w", err)
		}
		if obs.MediaDetached, err = newMedia(d, &inv).detached(ctx, obs.Configs); err != nil {
			return obs, err
		}
	}
	tools := d.tools()
	if obs.ClusterUp = clusterUp(ctx, d, tools); obs.ClusterUp {
		if obs.Nodes, err = clusterNodes(ctx, d, tools); err != nil {
			return obs, err
		}
	}
	return obs, nil
}

// clusterNodes bounds the nodes read like the probe: oc adds no request
// timeout of its own, so a hanging API must not stall the gate.
func clusterNodes(ctx context.Context, d *Deps, tools *agent.Tools) ([]cluster.Node, error) {
	ctx, cancel := context.WithTimeout(ctx, clusterProbeTimeout)
	defer cancel()
	return d.oc(tools).Nodes(ctx)
}

// vmConfigs reads every VM's config and queued changes, keyed by VMID.
func vmConfigs(ctx context.Context, driver proxmox.Driver, vms []proxmox.VMSummary) (configs map[int]proxmox.VMConfig, pending map[int][]proxmox.Pending, err error) {
	configs = make(map[int]proxmox.VMConfig, len(vms))
	pending = make(map[int][]proxmox.Pending, len(vms))
	for i := range vms {
		vm := &vms[i]
		cfg, err := driver.VMConfig(ctx, vm.VMRef)
		if err != nil {
			return nil, nil, fmt.Errorf("read config of %s: %w", vm.Name, err)
		}
		queued, err := driver.VMPending(ctx, vm.VMRef)
		if err != nil {
			return nil, nil, fmt.Errorf("read pending changes of %s: %w", vm.Name, err)
		}
		configs[vm.VMID], pending[vm.VMID] = cfg, queued
	}
	return configs, pending, nil
}

func taggedVMs(vms []proxmox.VMSummary, tag string) []proxmox.VMSummary {
	return slices.DeleteFunc(slices.Clone(vms), func(vm proxmox.VMSummary) bool {
		return !slices.Contains(vm.Tags, tag)
	})
}

// restoreTools pins the tools before Observe probes an installed cluster
// through oc, since bin/ is gitignored and per-OS and a workspace moved to
// another host would otherwise read as "cluster api unreachable"; Ensure's
// lines reach the Reporter under the ensure-tools step.
func restoreTools(ctx context.Context, d *Deps) error {
	if !present(workspace.KubeconfigPath(d.Root)) {
		return nil
	}
	progress := func(line string) {
		if d.Reporter != nil {
			d.Reporter.StepProgress("ensure-tools", line)
		}
	}
	if err := d.ensureTools(ctx, d.tools(), progress); err != nil {
		return fmt.Errorf("ensure tools: %w", err)
	}
	return nil
}

// clusterUp answers false without running oc when the kubeconfig or the oc
// binary is absent, and false when the API does not answer in time.
func clusterUp(ctx context.Context, d *Deps, tools *agent.Tools) bool {
	for _, path := range []string{workspace.KubeconfigPath(d.Root), tools.Path("oc")} {
		if !present(path) {
			return false
		}
	}
	ctx, cancel := context.WithTimeout(ctx, clusterProbeTimeout)
	defer cancel()
	up, err := d.oc(tools).ClusterVersionAvailable(ctx)
	return err == nil && up
}
