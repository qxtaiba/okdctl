package engine

import (
	"context"

	"github.com/qxtaiba/okdctl/internal/cluster"
	"github.com/qxtaiba/okdctl/internal/errtypes"
	"github.com/qxtaiba/okdctl/internal/model"
)

// Status is what okdctl status renders: the record, the three-way node table
// without actions and, when the API answers, the cluster version, the
// unsettled operators, the pending CSR names and the two UPI-gap reads.
type Status struct {
	Cluster                 string    `json:"cluster"`
	Domain                  string    `json:"domain"`
	InfraID                 string    `json:"infra_id"`
	Release                 string    `json:"release"`
	Recorded                bool      `json:"recorded"`
	APIReachable            bool      `json:"api_reachable"`
	ClusterVersion          string    `json:"cluster_version"`
	ClusterVersionAvailable bool      `json:"cluster_version_available"`
	Rows                    []PlanRow `json:"nodes"`
	UnsettledOperators      []string  `json:"unsettled_operators"`
	PendingCSRs             []string  `json:"pending_csrs"`
	ImageRegistryRemoved    bool      `json:"image_registry_removed"`
	DefaultStorageClass     string    `json:"default_storage_class"`
}

// ReadStatus observes the workspace and the cluster: without a record the
// rows come from the preview inventory and nothing is read from Proxmox or
// oc; with the API down the oc-derived fields stay zero; with it up every
// read must answer.
func ReadStatus(ctx context.Context, d *Deps) (*Status, error) {
	if err := restoreTools(ctx, d); err != nil {
		return nil, err
	}
	obs, err := Observe(ctx, d)
	if err != nil {
		return nil, err
	}
	s := &Status{
		Cluster: d.Cfg.Cluster.Name, Domain: d.Cfg.Cluster.Domain, Release: d.Cfg.Distribution.Version,
		APIReachable: obs.ClusterUp,
	}
	infraID := model.PreviewInfraID
	if rec := obs.Record; rec != nil {
		s.Recorded = true
		s.Cluster, s.Domain, s.InfraID, s.Release = rec.Cluster, rec.Domain, rec.InfraID, rec.Release
		infraID = rec.InfraID
	}
	inv, err := model.Build(d.Cfg, infraID)
	if err != nil {
		return nil, &errtypes.ConfigError{Msg: "build node model: " + err.Error(), Err: err}
	}
	s.Rows, _, _ = planRows(&inv, &d.Cfg.Provider.Proxmox, &obs, ApplyOptions{})
	for i := range s.Rows {
		s.Rows[i].Actions = nil
	}
	if !obs.ClusterUp {
		return s, nil
	}
	if err := s.readCluster(ctx, d.oc(d.tools())); err != nil {
		return nil, err
	}
	return s, nil
}

// readCluster types a failed read as a ClusterError naming it, so the cli
// exits 4 as status promises when the API answered but a read did not.
func (s *Status) readCluster(ctx context.Context, oc *cluster.OC) error {
	reads := []struct {
		what string
		read func(context.Context) error
	}{
		{"clusterversion", func(ctx context.Context) error {
			var err error
			s.ClusterVersion, s.ClusterVersionAvailable, err = oc.ClusterVersion(ctx)
			return err
		}},
		{"unsettled operators", func(ctx context.Context) error {
			var err error
			s.UnsettledOperators, err = oc.UnsettledOperators(ctx)
			return err
		}},
		{"pending csrs", func(ctx context.Context) error {
			csrs, err := oc.PendingCSRs(ctx)
			for i := range csrs {
				s.PendingCSRs = append(s.PendingCSRs, csrs[i].Name)
			}
			return err
		}},
		{"image registry", func(ctx context.Context) error {
			var err error
			s.ImageRegistryRemoved, err = oc.ImageRegistryRemoved(ctx)
			return err
		}},
		{"default storageclass", func(ctx context.Context) error {
			var err error
			s.DefaultStorageClass, err = oc.DefaultStorageClass(ctx)
			return err
		}},
	}
	for _, r := range reads {
		if err := probed(ctx, r.read); err != nil {
			return &errtypes.ClusterError{Msg: "read " + r.what + ": " + err.Error(), Err: err}
		}
	}
	return nil
}

// probed bounds one oc read like clusterNodes does, so a hanging API fails
// the status instead of stalling it.
func probed(ctx context.Context, read func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, clusterProbeTimeout)
	defer cancel()
	return read(ctx)
}
