package config

import (
	"errors"
	"slices"
	"testing"

	"github.com/qxtaiba/okdctl/internal/errtypes"
)

func TestAddWorkers_RaisesCount(t *testing.T) {
	cfg := DefaultConfig()
	if err := cfg.AddWorkers(3); err != nil {
		t.Fatalf("AddWorkers(3): %v", err)
	}
	if cfg.Workers.Count != 5 {
		t.Errorf("Count = %d, want 5", cfg.Workers.Count)
	}
	if err := cfg.AddWorkers(0); err == nil {
		t.Error("AddWorkers(0) accepted")
	}
	if err := cfg.AddWorkers(MaxWorkers); err == nil {
		t.Error("AddWorkers past MaxWorkers accepted")
	}
	if cfg.Workers.Count != 5 {
		t.Errorf("Count after refusals = %d, want 5", cfg.Workers.Count)
	}
}

func TestRemoveWorker_PinsTheOthers(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Workers.Count = 3
	if err := cfg.RemoveWorker("lab-worker1"); err != nil {
		t.Fatalf("RemoveWorker: %v", err)
	}
	if cfg.Workers.Count != 2 {
		t.Errorf("Count = %d, want 2", cfg.Workers.Count)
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
	if got := cfg.WorkerIndices(); !slices.Equal(got, []int{0, 2}) {
		t.Errorf("WorkerIndices() = %v, want [0 2]", got)
	}
}

func TestRemoveWorker_RefusesMaster(t *testing.T) {
	cfg := DefaultConfig()
	err := cfg.RemoveWorker("lab-master0")
	if err == nil {
		t.Fatal("RemoveWorker(lab-master0) accepted")
	}
	var cfgErr *errtypes.ConfigError
	if !errors.As(err, &cfgErr) {
		t.Errorf("RemoveWorker(lab-master0) = %T, want *errtypes.ConfigError", err)
	}
	if cfg.Workers.Count != 2 || len(cfg.Nodes) != 0 {
		t.Errorf("config mutated: count %d, nodes %v", cfg.Workers.Count, cfg.Nodes)
	}
}

func TestRemoveWorker_RefusesUnknown(t *testing.T) {
	cfg := DefaultConfig()
	for _, name := range []string{"lab-worker2", "other-worker0", "lab-worker"} {
		if err := cfg.RemoveWorker(name); err == nil {
			t.Errorf("RemoveWorker(%s) accepted", name)
		}
	}
	if cfg.Workers.Count != 2 || len(cfg.Nodes) != 0 {
		t.Errorf("config mutated: count %d, nodes %v", cfg.Workers.Count, cfg.Nodes)
	}
}

func TestResizeNodes_Masters(t *testing.T) {
	cfg := DefaultConfig()
	cpu := 8
	if err := cfg.ResizeNodes("masters", Resize{CPU: &cpu}); err != nil {
		t.Fatalf("ResizeNodes(masters): %v", err)
	}
	if cfg.ControlPlane.CPU != 8 {
		t.Errorf("control_plane.cpu = %d, want 8", cfg.ControlPlane.CPU)
	}
	if cfg.ControlPlane.MemoryMiB != 16384 || cfg.Workers.CPU != 8 {
		t.Error("ResizeNodes touched fields it was not given")
	}
	mem := 32768
	if err := cfg.ResizeNodes("workers", Resize{MemoryMiB: &mem, Disks: map[int]int{1: 1000}}); err != nil {
		t.Fatalf("ResizeNodes(workers): %v", err)
	}
	if cfg.Workers.MemoryMiB != 32768 || cfg.Workers.Disks[1].SizeGiB != 1000 || cfg.Workers.Disks[0].SizeGiB != 120 {
		t.Errorf("workers = %+v, want memory 32768 and disks [120 1000]", cfg.Workers.NodeDefaults)
	}
	if err := cfg.ResizeNodes("storage", Resize{CPU: &cpu}); err == nil {
		t.Error("ResizeNodes(storage) accepted")
	}
}

func TestResizeNodes_OverrideCopiesDisks(t *testing.T) {
	cfg := DefaultConfig()
	if err := cfg.ResizeNodes("lab-worker1", Resize{Disks: map[int]int{1: 600}}); err != nil {
		t.Fatalf("ResizeNodes(lab-worker1): %v", err)
	}
	o := cfg.Nodes["lab-worker1"]
	if len(o.Disks) != 2 || o.Disks[0].SizeGiB != 120 || o.Disks[1].SizeGiB != 600 {
		t.Errorf("override disks = %+v, want [120 600]", o.Disks)
	}
	if o.Disks[1].Storage != "local-lvm" || o.Disks[1].Wipe == nil || !*o.Disks[1].Wipe {
		t.Errorf("override disks[1] = %+v, want the role's storage and wipe kept", o.Disks[1])
	}
	if cfg.Workers.Disks[1].SizeGiB != 500 {
		t.Errorf("workers.disks[1] = %d, want the role untouched at 500", cfg.Workers.Disks[1].SizeGiB)
	}
	cpu := 2
	if err := cfg.ResizeNodes("lab-worker1", Resize{CPU: &cpu}); err != nil {
		t.Fatalf("second ResizeNodes: %v", err)
	}
	o = cfg.Nodes["lab-worker1"]
	if o.CPU == nil || *o.CPU != 2 || o.Disks[1].SizeGiB != 600 {
		t.Errorf("override = %+v, want cpu 2 and the resized disks kept", o)
	}
	if err := cfg.ResizeNodes("lab-master0", Resize{Disks: map[int]int{0: 200}}); err != nil {
		t.Fatalf("ResizeNodes(lab-master0): %v", err)
	}
	if m := cfg.Nodes["lab-master0"]; len(m.Disks) != 1 || m.Disks[0].SizeGiB != 200 {
		t.Errorf("master override disks = %+v, want [200]", m.Disks)
	}
}

func TestResizeNodes_BadDiskIndex(t *testing.T) {
	cfg := DefaultConfig()
	cpu := 8
	for _, tc := range []struct {
		target string
		index  int
	}{
		{"masters", 1},
		{"workers", 2},
		{"workers", -1},
		{"lab-worker0", 2},
	} {
		if err := cfg.ResizeNodes(tc.target, Resize{CPU: &cpu, Disks: map[int]int{tc.index: 900}}); err == nil {
			t.Errorf("ResizeNodes(%s, disk %d) accepted", tc.target, tc.index)
		}
	}
	if cfg.ControlPlane.CPU != 4 || cfg.Workers.CPU != 8 || len(cfg.Nodes) != 0 {
		t.Error("a refused resize mutated the config")
	}
	if err := cfg.ResizeNodes("lab-worker5", Resize{CPU: &cpu}); err == nil {
		t.Error("ResizeNodes(lab-worker5) accepted a worker past workers.count")
	}
}
