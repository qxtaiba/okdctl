package cli

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/qxtaiba/okdctl/internal/config"
	"github.com/qxtaiba/okdctl/internal/engine"
	"github.com/qxtaiba/okdctl/internal/errtypes"
)

func (h *cmdHarness) writeConfig(t *testing.T, cfg *config.Config) []byte {
	t.Helper()
	if err := config.NewLoader().Save(cfg, "okdctl.yaml"); err != nil {
		t.Fatal(err)
	}
	return h.configBytes(t)
}

func (h *cmdHarness) configBytes(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile("okdctl.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func (h *cmdHarness) loadConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg, err := config.NewLoader().LoadFile("okdctl.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func labWithThreeWorkers() *config.Config {
	cfg := config.DefaultConfig()
	cfg.Workers.Count = 3
	return cfg
}

func emptyPlan() *engine.ApplyPlan {
	return &engine.ApplyPlan{Cluster: "minimal", InfraID: testInfraID, ClusterUp: true}
}

func TestNodeAdd_RaisesCountAndApplies(t *testing.T) {
	t.Run("one worker by default", func(t *testing.T) {
		h := newCmdHarness(t)
		h.planStub(emptyPlan())
		out, err := h.run(t, "node", "add")
		if err != nil {
			t.Fatalf("err = %v, want nil", err)
		}
		if got := h.loadConfig(t).Workers.Count; got != 1 {
			t.Errorf("workers.count = %d, want 1", got)
		}
		if h.opts != (engine.ApplyOptions{}) || h.applied != nil {
			t.Errorf("opts = %+v applied = %v, want no prune and an empty plan left alone", h.opts, h.applied)
		}
		assertContains(t, out, "\nnothing to change\n")
	})

	t.Run("count three", func(t *testing.T) {
		h := newCmdHarness(t)
		h.planStub(emptyPlan())
		if _, err := h.run(t, "node", "add", "--count", "3"); err != nil {
			t.Fatalf("err = %v, want nil", err)
		}
		if got := h.loadConfig(t).Workers.Count; got != 3 {
			t.Errorf("workers.count = %d, want 3", got)
		}
		if h.opts != (engine.ApplyOptions{}) {
			t.Errorf("opts = %+v, want ApplyOptions{}", h.opts)
		}
	})

	t.Run("yes reaches the engine", func(t *testing.T) {
		h := newCmdHarness(t)
		h.planStub(cyclePlan(t))
		out, err := h.run(t, "node", "add", "--yes")
		if err != nil {
			t.Fatalf("err = %v, want nil", err)
		}
		if h.applied == nil || !h.yes || !h.lockHeld {
			t.Fatalf("applied = %v yes = %v lockHeld = %v, want the plan applied with yes under the lock", h.applied, h.yes, h.lockHeld)
		}
		assertContains(t, out, "\napplied 2 steps\n")
	})

	t.Run("dry run saves then plans the join", func(t *testing.T) {
		h := newCmdHarness(t)
		h.recorded(t, true)
		out, err := h.run(t, "node", "add", "--dry-run")
		assertExit(t, err, 2)
		if h.applied != nil {
			t.Fatal("dry run reached the apply seam")
		}
		if got := h.loadConfig(t).Workers.Count; got != 1 {
			t.Errorf("workers.count = %d, want 1 saved before the dry run", got)
		}
		assertContains(t, out, "minimal-worker0", "refused: minimal-worker0: cluster api unreachable; join needs it", "\nSTEPS\n")
	})

	t.Run("count below one is a usage error", func(t *testing.T) {
		h := newCmdHarness(t)
		before := h.configBytes(t)
		out, err := h.run(t, "node", "add", "--count", "0")
		var ue *errtypes.UsageError
		if !errors.As(err, &ue) {
			t.Fatalf("err = %T %v, want *errtypes.UsageError", err, err)
		}
		assertExit(t, err, 64)
		if h.deps != nil || out != "" || !bytes.Equal(h.configBytes(t), before) {
			t.Fatalf("deps = %v stdout = %q, want no plan, nothing printed and the file unchanged", h.deps, out)
		}
	})
}

func TestNodeRemove_PinsAndPrunes(t *testing.T) {
	h := newCmdHarness(t)
	h.writeConfig(t, labWithThreeWorkers())
	h.planStub(emptyPlan())
	if _, err := h.run(t, "node", "remove", "lab-worker1"); err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	if h.opts != (engine.ApplyOptions{Prune: "lab-worker1"}) {
		t.Errorf("opts = %+v, want Prune lab-worker1", h.opts)
	}
	cfg := h.loadConfig(t)
	if cfg.Workers.Count != 2 {
		t.Errorf("workers.count = %d, want 2", cfg.Workers.Count)
	}
	if _, ok := cfg.Nodes["lab-worker1"]; ok {
		t.Error("lab-worker1 still has an override")
	}
	for _, name := range []string{"lab-worker0", "lab-worker2"} {
		o, ok := cfg.Nodes[name]
		if !ok {
			t.Errorf("%s not pinned", name)
		}
		if o.CPU != nil || o.MemoryMiB != nil || o.Disks != nil || o.Host != "" || o.IP != "" {
			t.Errorf("%s pinned as %+v, want an empty override", name, o)
		}
	}
}

func TestNodeRemove_MasterRefused(t *testing.T) {
	for name, target := range map[string]string{
		"master":  "lab-master0",
		"unknown": "lab-worker7",
	} {
		t.Run(name, func(t *testing.T) {
			h := newCmdHarness(t)
			before := h.writeConfig(t, labWithThreeWorkers())
			out, err := h.run(t, "node", "remove", target)
			var ce *errtypes.ConfigError
			if !errors.As(err, &ce) {
				t.Fatalf("err = %T %v, want *errtypes.ConfigError", err, err)
			}
			assertExit(t, err, 2)
			assertContains(t, err.Error(), target)
			if h.deps != nil || out != "" {
				t.Fatalf("deps = %v stdout = %q, want no plan and nothing printed", h.deps, out)
			}
			if !bytes.Equal(h.configBytes(t), before) {
				t.Fatal("okdctl.yaml changed on a refused remove")
			}
		})
	}
}

func TestNodeResize_NeedsAFlag(t *testing.T) {
	for name, args := range map[string][]string{
		"no flag":        {"workers"},
		"disk no equals": {"workers", "--disk", "1"},
		"disk bad index": {"workers", "--disk", "a=600"},
		"disk bad size":  {"workers", "--disk", "1=big"},
		"disk twice":     {"workers", "--disk", "1=600", "--disk", "1=700"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newCmdHarness(t)
			before := h.writeConfig(t, labWithThreeWorkers())
			out, err := h.run(t, append([]string{"node", "resize"}, args...)...)
			var ue *errtypes.UsageError
			if !errors.As(err, &ue) {
				t.Fatalf("err = %T %v, want *errtypes.UsageError", err, err)
			}
			assertExit(t, err, 64)
			if h.deps != nil || out != "" {
				t.Fatalf("deps = %v stdout = %q, want no plan and nothing printed", h.deps, out)
			}
			if !bytes.Equal(h.configBytes(t), before) {
				t.Fatal("okdctl.yaml changed on a usage error")
			}
		})
	}
}

func TestNodeResize_OverrideDisk(t *testing.T) {
	t.Run("one node copies the role's disks", func(t *testing.T) {
		h := newCmdHarness(t)
		h.writeConfig(t, labWithThreeWorkers())
		h.planStub(emptyPlan())
		if _, err := h.run(t, "node", "resize", "lab-worker1", "--disk", "1=600"); err != nil {
			t.Fatalf("err = %v, want nil", err)
		}
		if h.opts != (engine.ApplyOptions{}) {
			t.Errorf("opts = %+v, want ApplyOptions{}", h.opts)
		}
		cfg := h.loadConfig(t)
		o := cfg.Nodes["lab-worker1"]
		if len(o.Disks) != 2 || o.Disks[0].SizeGiB != 120 || o.Disks[1].SizeGiB != 600 {
			t.Errorf("override disks = %+v, want [120 600]", o.Disks)
		}
		if o.CPU != nil || o.MemoryMiB != nil || cfg.Workers.Disks[1].SizeGiB != 500 {
			t.Errorf("override = %+v workers.disks[1] = %d, want only the disks touched", o, cfg.Workers.Disks[1].SizeGiB)
		}
	})

	t.Run("masters take cpu and memory", func(t *testing.T) {
		h := newCmdHarness(t)
		h.writeConfig(t, labWithThreeWorkers())
		h.planStub(emptyPlan())
		if _, err := h.run(t, "node", "resize", "masters", "--cpu", "8", "--memory-mib", "32768"); err != nil {
			t.Fatalf("err = %v, want nil", err)
		}
		cfg := h.loadConfig(t)
		if cfg.ControlPlane.CPU != 8 || cfg.ControlPlane.MemoryMiB != 32768 || cfg.ControlPlane.Disks[0].SizeGiB != 120 {
			t.Errorf("control_plane = %+v, want cpu 8, memory 32768 and the disk kept", cfg.ControlPlane)
		}
		if cfg.Workers.CPU != 8 || cfg.Workers.MemoryMiB != 16384 || len(cfg.Nodes) != 0 {
			t.Errorf("workers = %+v nodes = %v, want them untouched", cfg.Workers.NodeDefaults, cfg.Nodes)
		}
	})
}

func TestNode_InvalidEditWritesNothing(t *testing.T) {
	h := newCmdHarness(t)
	before := h.writeConfig(t, labWithThreeWorkers())
	out, err := h.run(t, "node", "resize", "workers", "--memory-mib", "1")
	var ce *errtypes.ConfigError
	if !errors.As(err, &ce) {
		t.Fatalf("err = %T %v, want *errtypes.ConfigError", err, err)
	}
	assertExit(t, err, 2)
	if d, _ := errtypes.Describe(err); !strings.Contains(d.Hint, "config validate") || strings.Contains(d.Hint, "init") {
		t.Errorf("hint = %q, want it to name config validate and not init", d.Hint)
	}
	if h.deps != nil || out != "" {
		t.Fatalf("deps = %v stdout = %q, want no plan and nothing on stdout", h.deps, out)
	}
	assertContains(t, h.errOut.String(), "memory_mib")
	if !bytes.Equal(h.configBytes(t), before) {
		t.Fatal("okdctl.yaml changed on an invalid edit")
	}
}
