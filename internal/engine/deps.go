package engine

import (
	"context"
	"runtime"
	"time"

	"github.com/qxtaiba/okdctl/internal/agent"
	"github.com/qxtaiba/okdctl/internal/cluster"
	"github.com/qxtaiba/okdctl/internal/config"
	"github.com/qxtaiba/okdctl/internal/executor"
	"github.com/qxtaiba/okdctl/internal/model"
	"github.com/qxtaiba/okdctl/internal/proxmox"
	"github.com/qxtaiba/okdctl/internal/steps"
	"github.com/qxtaiba/okdctl/internal/workspace"
)

// Deps is what the modes need from the cli: the workspace root and its
// config, the Proxmox driver and host probe and the step reporter every
// progress line reaches. The installer and oc children run on an executor
// the engine builds with bin/ first on PATH.
type Deps struct {
	Root     string
	Cfg      *config.Config
	Driver   proxmox.Driver
	Probe    proxmox.Probe
	Reporter steps.Reporter
	Now      func() time.Time
	// Supervise stands in for agent.Supervise when nil; tests stub it.
	Supervise func(context.Context, *agent.SuperviseDeps, agent.Phase) error
	// EnsureTools stands in for (*agent.Tools).Ensure when nil; tests stub it.
	EnsureTools func(context.Context, *agent.Tools, func(string)) error
}

// Observation is what Observe found: the cluster record, the VMs carrying its
// infra-ID tag with their configs and queued changes by VMID, the Kubernetes
// Nodes when the installed cluster's API answers and whether the install
// media is gone from the VMs, the ISO storage and the workspace.
type Observation struct {
	Record        *model.Record
	VMs           []proxmox.VMSummary
	Configs       map[int]proxmox.VMConfig
	Pending       map[int][]proxmox.Pending
	Nodes         []cluster.Node
	ClusterUp     bool
	MediaDetached bool
}

// Plan previews an Up run: the node inventory, the preflight findings and
// the step IDs in order.
type Plan struct {
	Inventory model.Inventory
	Findings  []proxmox.Finding
	Steps     []string
}

// ApplyResult lists the step IDs Apply executed, the skipped ones left out.
type ApplyResult struct{ Executed []string }

// Result is what Up hands the operator: the credential paths and the DNS
// records to keep.
type Result struct {
	KubeconfigPath, PasswordPath string
	DNSRecords                   []string
}

func (d *Deps) tools() *agent.Tools {
	t := &agent.Tools{
		Dir: workspace.BinDir(d.Root), Release: d.Cfg.Distribution.Version,
		GOOS: runtime.GOOS, GOARCH: runtime.GOARCH,
	}
	t.Ex = executor.New(executor.WithEnv(t.Env()))
	return t
}

func (d *Deps) oc(tools *agent.Tools) *cluster.OC {
	return &cluster.OC{Bin: tools.Path("oc"), Kubeconfig: workspace.KubeconfigPath(d.Root), Ex: tools.Ex}
}

func (d *Deps) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

func (d *Deps) supervise(ctx context.Context, sd *agent.SuperviseDeps, phase agent.Phase) error {
	if d.Supervise != nil {
		return d.Supervise(ctx, sd, phase)
	}
	return agent.Supervise(ctx, sd, phase)
}

func (d *Deps) ensureTools(ctx context.Context, tools *agent.Tools, progress func(string)) error {
	if d.EnsureTools != nil {
		return d.EnsureTools(ctx, tools, progress)
	}
	return tools.Ensure(ctx, progress)
}
