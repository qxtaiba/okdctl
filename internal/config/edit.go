package config

import (
	"fmt"
	"maps"
	"slices"

	"github.com/qxtaiba/okdctl/internal/errtypes"
)

// Targets ResizeNodes accepts beside a node name.
const (
	TargetMasters = "masters"
	TargetWorkers = "workers"
)

// Resize carries the sizes an edit sets; a nil field is left alone and Disks
// maps a disk index to its new size in GiB.
type Resize struct {
	CPU       *int
	MemoryMiB *int
	Disks     map[int]int
}

// AddWorkers raises workers.count by n without saving or validating.
func (c *Config) AddWorkers(n int) error {
	if n < 1 {
		return refuse("add %d workers: the count must be 1 or more", n)
	}
	if total := c.Workers.Count + n; total > MaxWorkers {
		return refuse("add %d workers: %d exceeds the maximum of %d", n, total, MaxWorkers)
	}
	c.Workers.Count += n
	return nil
}

// RemoveWorker drops name from the worker pool: the surviving workers are
// pinned as nodes overrides so their indices outlive the count change, name's
// override goes and workers.count falls by one.
func (c *Config) RemoveWorker(name string) error {
	role, ok := c.producedNode(name)
	if !ok {
		return refuse("%s is not a worker this config produces", name)
	}
	if role != RoleWorker {
		return refuse("%s is a master; the control plane is fixed at %d", name, MasterCount)
	}
	if c.Nodes == nil {
		c.Nodes = map[string]NodeOverride{}
	}
	for _, i := range c.WorkerIndices() {
		if key := c.NodeName(RoleWorker, i); key != name {
			if _, pinned := c.Nodes[key]; !pinned {
				c.Nodes[key] = NodeOverride{}
			}
		}
	}
	delete(c.Nodes, name)
	c.Workers.Count--
	return nil
}

// ResizeNodes applies r to the role defaults for TargetMasters or
// TargetWorkers, or to the nodes override of one node; an override that
// receives Disks copies its role's disk list before resizing.
func (c *Config) ResizeNodes(target string, r Resize) error {
	switch target {
	case TargetMasters:
		return resizeDefaults(target, &c.ControlPlane, r)
	case TargetWorkers:
		return resizeDefaults(target, &c.Workers.NodeDefaults, r)
	}
	role, ok := c.producedNode(target)
	if !ok {
		return refuse("%s is not %s, %s or a node this config produces", target, TargetMasters, TargetWorkers)
	}
	o := c.Nodes[target]
	if len(r.Disks) > 0 {
		disks := o.Disks
		if disks == nil {
			disks = slices.Clone(c.roleDefaults(role).Disks)
		}
		if err := resizeDisks(target, disks, r.Disks); err != nil {
			return err
		}
		o.Disks = disks
	}
	if r.CPU != nil {
		o.CPU = new(*r.CPU)
	}
	if r.MemoryMiB != nil {
		o.MemoryMiB = new(*r.MemoryMiB)
	}
	if c.Nodes == nil {
		c.Nodes = map[string]NodeOverride{}
	}
	c.Nodes[target] = o
	return nil
}

func resizeDefaults(target string, d *NodeDefaults, r Resize) error {
	if err := resizeDisks(target, d.Disks, r.Disks); err != nil {
		return err
	}
	if r.CPU != nil {
		d.CPU = *r.CPU
	}
	if r.MemoryMiB != nil {
		d.MemoryMiB = *r.MemoryMiB
	}
	return nil
}

// resizeDisks checks every index before it writes so a refused edit leaves
// disks untouched.
func resizeDisks(target string, disks []DiskSpec, sizes map[int]int) error {
	indices := slices.Sorted(maps.Keys(sizes))
	for _, i := range indices {
		if i < 0 || i >= len(disks) {
			return refuse("%s has no disk %d; it has %d", target, i, len(disks))
		}
	}
	for _, i := range indices {
		disks[i].SizeGiB = sizes[i]
	}
	return nil
}

// producedNode reports name's role when the config produces that node,
// which for a worker means its index is one WorkerIndices lists.
func (c *Config) producedNode(name string) (Role, bool) {
	role, i, ok := c.ParseNodeKey(name)
	if !ok || (role == RoleWorker && !slices.Contains(c.WorkerIndices(), i)) {
		return "", false
	}
	return role, true
}

func (c *Config) roleDefaults(role Role) *NodeDefaults {
	if role == RoleWorker {
		return &c.Workers.NodeDefaults
	}
	return &c.ControlPlane
}

// refuse types an edit refusal so the cli exits 2 without re-wrapping it.
func refuse(format string, args ...any) error {
	return &errtypes.ConfigError{Msg: fmt.Sprintf(format, args...)}
}
