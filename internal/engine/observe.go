package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/qxtaiba/okdctl/internal/errtypes"
	"github.com/qxtaiba/okdctl/internal/model"
	"github.com/qxtaiba/okdctl/internal/proxmox"
	"github.com/qxtaiba/okdctl/internal/workspace"
)

const clusterProbeTimeout = 15 * time.Second

// Observe reads the cluster record, the VMs carrying its tag, where its
// install media still lives and whether the installed cluster answers; a
// failed Proxmox query is an error, never an empty observation.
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
		inv, err := model.Build(d.Cfg, rec.InfraID)
		if err != nil {
			return obs, fmt.Errorf("build node model: %w", err)
		}
		if obs.MediaDetached, err = newMedia(d, &inv).detached(ctx, obs.VMs); err != nil {
			return obs, err
		}
	}
	obs.ClusterUp = clusterUp(ctx, d)
	return obs, nil
}

func taggedVMs(vms []proxmox.VMSummary, tag string) []proxmox.VMSummary {
	return slices.DeleteFunc(slices.Clone(vms), func(vm proxmox.VMSummary) bool {
		return !slices.Contains(vm.Tags, tag)
	})
}

// clusterUp answers false without running oc when the kubeconfig or the oc
// binary is absent, and false when the API does not answer in time.
func clusterUp(ctx context.Context, d *Deps) bool {
	tools := d.tools()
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
