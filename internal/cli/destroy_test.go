package cli

import (
	"context"
	"errors"
	"testing"

	"github.com/qxtaiba/okdctl/internal/engine"
	"github.com/qxtaiba/okdctl/internal/errtypes"
	"github.com/qxtaiba/okdctl/internal/proxmox"
)

func destroyPlanFixture() *engine.DestroyPlan {
	return &engine.DestroyPlan{
		Cluster: "minimal", InfraID: testInfraID,
		VMs: []proxmox.VMSummary{
			{VMRef: proxmox.VMRef{Node: "pve", VMID: 6012}, Name: "minimal-master0", Status: "running"},
			{VMRef: proxmox.VMRef{Node: "pve", VMID: 6013}, Name: "minimal-master1", Status: "stopped"},
		},
		Volumes: []string{"local:iso/okd-" + testInfraID + "-agent.iso on pve"},
		Paths:   []string{"/ws/cluster"},
	}
}

const destroyListing = "destroy cluster minimal (infra " + testInfraID + "): 2 vms, 1 iso volumes, cluster/\n" +
	"  vm 6012 minimal-master0 (running) on pve\n" +
	"  vm 6013 minimal-master1 (stopped) on pve\n" +
	"  iso local:iso/okd-" + testInfraID + "-agent.iso on pve\n" +
	"  /ws/cluster\n"

func TestDestroy_FlagsRequired(t *testing.T) {
	for name, args := range map[string][]string{
		"none":         nil,
		"yes only":     {"--yes"},
		"confirm only": {"--confirm-cluster", "minimal"},
		"dry run only": {"--dry-run"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newCmdHarness(t)
			out, err := h.run(t, append([]string{"destroy"}, args...)...)
			var ue *errtypes.UsageError
			if !errors.As(err, &ue) {
				t.Fatalf("err = %T %v, want *errtypes.UsageError", err, err)
			}
			assertExit(t, err, 64)
			if h.deps != nil || out != "" {
				t.Fatalf("deps = %v stdout = %q, want no engine call and nothing printed", h.deps, out)
			}
		})
	}
}

func TestDestroy_NameMismatch(t *testing.T) {
	h := newCmdHarness(t)
	out, err := h.run(t, "destroy", "--yes", "--confirm-cluster", "other")
	var ce *errtypes.ConfigError
	if !errors.As(err, &ce) {
		t.Fatalf("err = %T %v, want *errtypes.ConfigError", err, err)
	}
	assertExit(t, err, 2)
	if h.deps != nil || h.destroy != nil || out != "" {
		t.Fatalf("deps = %v destroy = %v stdout = %q, want no engine call and nothing printed", h.deps, h.destroy, out)
	}
	assertContains(t, err.Error(), "other", "minimal")
}

func TestDestroy_DryRunListsAndStops(t *testing.T) {
	t.Run("lists what would go", func(t *testing.T) {
		h := newCmdHarness(t)
		out, err := h.run(t, "destroy", "--yes", "--confirm-cluster", "minimal", "--dry-run")
		if err != nil {
			t.Fatalf("err = %v, want nil", err)
		}
		if out != destroyListing {
			t.Fatalf("stdout = %q\nwant %q", out, destroyListing)
		}
		if h.deps == nil || h.destroy != nil {
			t.Fatalf("deps = %v destroy = %v, want the plan read and nothing destroyed", h.deps, h.destroy)
		}
	})

	t.Run("empty plan says so", func(t *testing.T) {
		h := newCmdHarness(t)
		runPlanDestroy = func(context.Context, *engine.Deps) (*engine.DestroyPlan, error) {
			return &engine.DestroyPlan{Cluster: "minimal"}, nil
		}
		out, err := h.run(t, "destroy", "--yes", "--confirm-cluster", "minimal", "--dry-run")
		if err != nil || out != "nothing to destroy\n" {
			t.Fatalf("err = %v stdout = %q, want nil and the nothing line", err, out)
		}
	})

	t.Run("plan error passes through typed", func(t *testing.T) {
		h := newCmdHarness(t)
		runPlanDestroy = func(context.Context, *engine.Deps) (*engine.DestroyPlan, error) {
			return nil, &errtypes.NetworkError{Msg: "list vms: dial tcp: connection refused"}
		}
		out, err := h.run(t, "destroy", "--yes", "--confirm-cluster", "minimal")
		if exitCodeFor(err) != 3 || out != "" || h.destroy != nil {
			t.Fatalf("err = %v (exit %d) stdout = %q destroy = %v, want exit 3, nothing printed, nothing destroyed", err, exitCodeFor(err), out, h.destroy)
		}
	})
}

func TestDestroy_Runs(t *testing.T) {
	t.Run("lists then destroys under the lock", func(t *testing.T) {
		h := newCmdHarness(t)
		out, err := h.run(t, "destroy", "--yes", "--confirm-cluster", "minimal")
		if err != nil {
			t.Fatalf("err = %v, want nil", err)
		}
		if out != destroyListing {
			t.Fatalf("stdout = %q\nwant %q", out, destroyListing)
		}
		if h.destroy == nil || h.destroy.InfraID != testInfraID || !h.lockHeld {
			t.Fatalf("destroy = %v lockHeld = %v, want the plan destroyed under the lock", h.destroy, h.lockHeld)
		}
	})

	t.Run("empty plan runs nothing", func(t *testing.T) {
		h := newCmdHarness(t)
		runPlanDestroy = func(context.Context, *engine.Deps) (*engine.DestroyPlan, error) {
			return &engine.DestroyPlan{Cluster: "minimal"}, nil
		}
		out, err := h.run(t, "destroy", "--yes", "--confirm-cluster", "minimal")
		if err != nil || out != "nothing to destroy\n" || h.destroy != nil {
			t.Fatalf("err = %v stdout = %q destroy = %v, want nil, the nothing line and no run", err, out, h.destroy)
		}
	})

	t.Run("engine error passes through typed", func(t *testing.T) {
		h := newCmdHarness(t)
		runDestroy = func(context.Context, *engine.DestroyPlan) error {
			return &errtypes.ClusterError{Msg: "step delete-vms failed: vm 6012 locked"}
		}
		_, err := h.run(t, "destroy", "--yes", "--confirm-cluster", "minimal")
		assertExit(t, err, 4)
	})
}
