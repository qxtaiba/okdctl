// Package proxmoxtest provides an in-memory proxmox.Driver that records its
// mutating calls and fails any method on demand, for engine and cli tests.
package proxmoxtest

import (
	"context"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/qxtaiba/okdctl/internal/proxmox"
)

const (
	statusStopped = "stopped"
	statusRunning = "running"
)

var privileges = []string{
	"Datastore.Allocate", "Datastore.AllocateSpace", "Datastore.AllocateTemplate", "Datastore.Audit",
	"Group.Allocate", "Mapping.Audit", "Mapping.Modify", "Mapping.Use", "Permissions.Modify",
	"Pool.Allocate", "Pool.Audit", "Realm.Allocate", "Realm.AllocateUser",
	"SDN.Allocate", "SDN.Audit", "SDN.Use",
	"Sys.AccessNetwork", "Sys.Audit", "Sys.Console", "Sys.Incoming", "Sys.Modify", "Sys.PowerMgmt", "Sys.Syslog",
	"User.Modify",
	"VM.Allocate", "VM.Audit", "VM.Backup", "VM.Clone", "VM.Config.CDROM", "VM.Config.CPU",
	"VM.Config.Cloudinit", "VM.Config.Disk", "VM.Config.HWType", "VM.Config.Memory", "VM.Config.Network",
	"VM.Config.Options", "VM.Console", "VM.Migrate", "VM.Monitor", "VM.PowerMgmt", "VM.Snapshot",
	"VM.Snapshot.Rollback",
}

// VM is one fake VM: the spec it was created from, its power state, the ISO
// in its CD-ROM slot, the live tags and onboot flag, and the changes queued
// for its next stop. Spec.Tag stays the infra-ID tag whatever Tags holds.
type VM struct {
	Ref     proxmox.VMRef
	Spec    proxmox.VMSpec
	Status  string
	CDROM   string
	Tags    []string
	OnBoot  bool
	Pending []proxmox.Pending
}

func (vm *VM) tags() []string { return slices.Sorted(slices.Values(vm.Tags)) }

// Fake is an in-memory proxmox.Driver; Calls records every mutating call as
// "<Method> <subject>" and Fail[method] makes that method return the error
// instead of acting. Every method holds the mutex, so tests may read the
// fields between calls but not concurrently with them.
type Fake struct {
	mu        sync.Mutex
	VMs       map[int]*VM
	ISOs      map[string][]proxmox.Volume
	Calls     []string
	Fail      map[string]error
	Perms     proxmox.Permissions
	NodeInfos []proxmox.NodeInfo
	Storage   []proxmox.StorageInfo
	Bridge    []proxmox.Bridge
	Ver       proxmox.Version
}

var _ proxmox.Driver = (*Fake)(nil)

// New returns a Fake modelling one online 64 GiB node "pve" on PVE 9.0.3 with
// storages local-lvm (images) and local (iso), bridge vmbr0 and every
// privilege granted on /.
func New() *Fake {
	root := make(map[string]bool, len(privileges))
	for _, p := range privileges {
		root[p] = true
	}
	const tib = 1 << 40
	return &Fake{
		VMs:   map[int]*VM{},
		ISOs:  map[string][]proxmox.Volume{},
		Fail:  map[string]error{},
		Perms: proxmox.Permissions{"/": root},
		NodeInfos: []proxmox.NodeInfo{{
			Name: "pve", Status: "online", MemTotalMiB: 64 * 1024, CPUs: 32,
			CPUModel: "AMD EPYC 7302P", CPUFlags: []string{"avx2", "bmi2", "fma", "movbe"},
		}},
		Storage: []proxmox.StorageInfo{
			{Name: "local-lvm", Type: "lvmthin", Active: true, Content: []string{"images", "rootdir"}, AvailBytes: tib, TotalBytes: tib},
			{Name: "local", Type: "dir", Active: true, Content: []string{"iso", "vztmpl", "backup"}, AvailBytes: tib, TotalBytes: tib},
		},
		Bridge: []proxmox.Bridge{{Name: "vmbr0", VLANAware: true, Active: true}},
		Ver:    proxmox.Version{Version: "9.0.3", Release: "9.0"},
	}
}

func (f *Fake) record(method, subject string) proxmox.Task {
	f.Calls = append(f.Calls, method+" "+subject)
	return proxmox.Task{Node: "pve", UPID: "UPID:pve:" + method + ":" + subject}
}

func (f *Fake) vm(vmid int) (*VM, error) {
	vm, ok := f.VMs[vmid]
	if !ok {
		return nil, fmt.Errorf("vm %d: %w", vmid, proxmox.ErrNotFound)
	}
	return vm, nil
}

// vmOp records the call only once the fail check, the lookup and mutate
// pass, so a refused operation leaves Calls untouched.
func (f *Fake) vmOp(method string, ref proxmox.VMRef, mutate func(*VM) error) (proxmox.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.Fail[method]; err != nil {
		return proxmox.Task{}, err
	}
	vm, err := f.vm(ref.VMID)
	if err != nil {
		return proxmox.Task{}, err
	}
	if mutate != nil {
		if err := mutate(vm); err != nil {
			return proxmox.Task{}, err
		}
	}
	return f.record(method, strconv.Itoa(ref.VMID)), nil
}

func start(vm *VM) error {
	vm.Status = statusRunning
	return nil
}

// stop applies the queued changes the way PVE does on the next power-off.
func stop(vm *VM) error {
	for _, p := range vm.Pending {
		n, _ := strconv.Atoi(p.Pending)
		switch p.Key {
		case "cores":
			vm.Spec.Cores = n
		case "memory":
			vm.Spec.MemoryMiB = n
		}
	}
	vm.Pending = nil
	vm.Status = statusStopped
	return nil
}

// queue upserts the pending entry for key; a value equal to the live one
// drops it instead, as PVE does.
func (vm *VM) queue(key string, have, want int) {
	i := slices.IndexFunc(vm.Pending, func(p proxmox.Pending) bool { return p.Key == key })
	if have == want {
		if i >= 0 {
			vm.Pending = slices.Delete(vm.Pending, i, i+1)
		}
		return
	}
	p := proxmox.Pending{Key: key, Value: strconv.Itoa(have), Pending: strconv.Itoa(want)}
	if i >= 0 {
		vm.Pending[i] = p
		return
	}
	vm.Pending = append(vm.Pending, p)
}

// Version implements proxmox.Driver.
func (f *Fake) Version(context.Context) (proxmox.Version, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.Ver, f.Fail["Version"]
}

// Permissions implements proxmox.Driver.
func (f *Fake) Permissions(context.Context) (proxmox.Permissions, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.Perms, f.Fail["Permissions"]
}

// Nodes implements proxmox.Driver.
func (f *Fake) Nodes(context.Context) ([]proxmox.NodeInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.NodeInfos), f.Fail["Nodes"]
}

// Storages implements proxmox.Driver; every node reports the same pools.
func (f *Fake) Storages(context.Context, string) ([]proxmox.StorageInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.Storage), f.Fail["Storages"]
}

// Bridges implements proxmox.Driver; every node reports the same bridges.
func (f *Fake) Bridges(context.Context, string) ([]proxmox.Bridge, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.Bridge), f.Fail["Bridges"]
}

// ListVMs implements proxmox.Driver, in VMID order.
func (f *Fake) ListVMs(context.Context) ([]proxmox.VMSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.Fail["ListVMs"]; err != nil {
		return nil, err
	}
	out := make([]proxmox.VMSummary, 0, len(f.VMs))
	for _, vmid := range slices.Sorted(maps.Keys(f.VMs)) {
		vm := f.VMs[vmid]
		out = append(out, proxmox.VMSummary{
			VMRef: vm.Ref, Type: "qemu", Name: vm.Spec.Name, Status: vm.Status,
			Tags: vm.tags(), Pool: vm.Spec.Pool,
			MaxMemMiB: vm.Spec.MemoryMiB, MaxCPU: vm.Spec.Cores,
		})
	}
	return out, nil
}

// VMConfig implements proxmox.Driver.
func (f *Fake) VMConfig(_ context.Context, ref proxmox.VMRef) (proxmox.VMConfig, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.Fail["VMConfig"]; err != nil {
		return proxmox.VMConfig{}, err
	}
	vm, err := f.vm(ref.VMID)
	if err != nil {
		return proxmox.VMConfig{}, err
	}
	spec := &vm.Spec
	boot := []string{"scsi0"}
	if vm.CDROM != "" {
		boot = append(boot, "ide2")
	}
	disks := make(map[string]proxmox.DiskConfig, len(spec.Disks))
	for _, d := range spec.Disks {
		disks[d.Slot] = proxmox.DiskConfig{
			Storage: d.Storage, VolID: d.Storage + ":vm-" + strconv.Itoa(spec.VMID) + "-disk-" + d.Slot,
			SizeGiB: d.SizeGiB, Serial: d.Serial, IOThread: true, Discard: true,
		}
	}
	return proxmox.VMConfig{
		Name: spec.Name, Cores: spec.Cores, Sockets: 1, CPUType: spec.CPUType, MemoryMiB: spec.MemoryMiB,
		Balloon: 0, BIOS: "ovmf", Machine: "q35", SCSIHW: "virtio-scsi-single", OSType: "l26",
		OnBoot: vm.OnBoot, AgentEnabled: true, BootOrder: boot, Tags: vm.tags(),
		NICModel: "virtio", MAC: spec.MAC, MACs: []string{spec.MAC}, Bridge: spec.Bridge, VLAN: spec.VLAN,
		Disks: disks, EFI: &proxmox.EFIConfig{Storage: spec.EFIStorage}, CDROM: vm.CDROM,
	}, nil
}

// VMPending implements proxmox.Driver.
func (f *Fake) VMPending(_ context.Context, ref proxmox.VMRef) ([]proxmox.Pending, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.Fail["VMPending"]; err != nil {
		return nil, err
	}
	vm, err := f.vm(ref.VMID)
	if err != nil {
		return nil, err
	}
	return slices.Clone(vm.Pending), nil
}

// CreateVM implements proxmox.Driver: a second create of the same VMID is a
// no-op under the same tag and an error under another.
func (f *Fake) CreateVM(_ context.Context, node string, spec proxmox.VMSpec) (proxmox.Task, error) { //nolint:gocritic // hugeParam: Driver passes specs by value
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.Fail["CreateVM"]; err != nil {
		return proxmox.Task{}, err
	}
	if have, ok := f.VMs[spec.VMID]; ok {
		if have.Spec.Tag != spec.Tag {
			return proxmox.Task{}, fmt.Errorf("vmid %d already used by %q (tag %s)", spec.VMID, have.Spec.Name, have.Spec.Tag)
		}
	} else {
		f.VMs[spec.VMID] = &VM{
			Ref: proxmox.VMRef{Node: node, VMID: spec.VMID}, Spec: spec, Status: statusStopped,
			CDROM: spec.ISOVolID, Tags: []string{spec.Tag}, OnBoot: true,
		}
	}
	return f.record("CreateVM", strconv.Itoa(spec.VMID)), nil
}

// UpdateVM implements proxmox.Driver: Tags and OnBoot apply at once, while
// Cores and MemoryMiB on a running VM queue as pending until Stop or Shutdown.
func (f *Fake) UpdateVM(_ context.Context, ref proxmox.VMRef, patch proxmox.VMPatch, _ string) (proxmox.Task, error) {
	return f.vmOp("UpdateVM", ref, func(vm *VM) error {
		if patch.Tags != nil {
			vm.Tags = slices.Clone(patch.Tags)
		}
		if patch.OnBoot != nil {
			vm.OnBoot = *patch.OnBoot
		}
		running := vm.Status == statusRunning
		if patch.Cores != nil {
			if running {
				vm.queue("cores", vm.Spec.Cores, *patch.Cores)
			} else {
				vm.Spec.Cores = *patch.Cores
			}
		}
		if patch.MemoryMiB != nil {
			if running {
				vm.queue("memory", vm.Spec.MemoryMiB, *patch.MemoryMiB)
			} else {
				vm.Spec.MemoryMiB = *patch.MemoryMiB
			}
		}
		return nil
	})
}

// ResizeDisk implements proxmox.Driver; size is <N>G to set or +<N>G to grow.
func (f *Fake) ResizeDisk(_ context.Context, ref proxmox.VMRef, disk, size string) (proxmox.Task, error) {
	return f.vmOp("ResizeDisk", ref, func(vm *VM) error {
		i := slices.IndexFunc(vm.Spec.Disks, func(d proxmox.DiskSpec) bool { return d.Slot == disk })
		if i < 0 {
			return fmt.Errorf("resize %s: no such disk", disk)
		}
		n, grow := strings.CutPrefix(size, "+")
		bytes, err := proxmox.ParseSize(n)
		if err != nil {
			return fmt.Errorf("resize %s: %w", disk, err)
		}
		gib := int(bytes >> 30)
		if grow {
			gib += vm.Spec.Disks[i].SizeGiB
		}
		vm.Spec.Disks[i].SizeGiB = gib
		return nil
	})
}

// DetachISO implements proxmox.Driver.
func (f *Fake) DetachISO(_ context.Context, ref proxmox.VMRef) (proxmox.Task, error) {
	return f.vmOp("DetachISO", ref, func(vm *VM) error { vm.CDROM = ""; return nil })
}

// DeleteVM implements proxmox.Driver.
func (f *Fake) DeleteVM(_ context.Context, ref proxmox.VMRef) (proxmox.Task, error) {
	return f.vmOp("DeleteVM", ref, func(*VM) error { delete(f.VMs, ref.VMID); return nil })
}

// Start implements proxmox.Driver.
func (f *Fake) Start(_ context.Context, ref proxmox.VMRef) (proxmox.Task, error) {
	return f.vmOp("Start", ref, start)
}

// Shutdown implements proxmox.Driver.
func (f *Fake) Shutdown(_ context.Context, ref proxmox.VMRef, _ time.Duration, _ bool) (proxmox.Task, error) {
	return f.vmOp("Shutdown", ref, stop)
}

// Stop implements proxmox.Driver.
func (f *Fake) Stop(_ context.Context, ref proxmox.VMRef) (proxmox.Task, error) {
	return f.vmOp("Stop", ref, stop)
}

// Reset implements proxmox.Driver.
func (f *Fake) Reset(_ context.Context, ref proxmox.VMRef) (proxmox.Task, error) {
	return f.vmOp("Reset", ref, nil)
}

// Status implements proxmox.Driver.
func (f *Fake) Status(_ context.Context, ref proxmox.VMRef) (proxmox.VMStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.Fail["Status"]; err != nil {
		return proxmox.VMStatus{}, err
	}
	vm, err := f.vm(ref.VMID)
	if err != nil {
		return proxmox.VMStatus{}, err
	}
	return proxmox.VMStatus{Status: vm.Status, QMPStatus: vm.Status}, nil
}

// WaitTask implements proxmox.Driver; every fake task has already finished.
func (f *Fake) WaitTask(context.Context, proxmox.Task) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.Fail["WaitTask"]
}

// UploadISO implements proxmox.Driver, taking the volume's size from path.
func (f *Fake) UploadISO(_ context.Context, node, storage, path, name, _ string) (proxmox.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.Fail["UploadISO"]; err != nil {
		return proxmox.Task{}, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return proxmox.Task{}, fmt.Errorf("upload iso: %w", err)
	}
	key := node + "/" + storage
	f.ISOs[key] = append(f.ISOs[key], proxmox.Volume{VolID: storage + ":iso/" + name, Size: info.Size()})
	return f.record("UploadISO", key+" "+name), nil
}

// ListISOs implements proxmox.Driver.
func (f *Fake) ListISOs(_ context.Context, node, storage string) ([]proxmox.Volume, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.ISOs[node+"/"+storage]), f.Fail["ListISOs"]
}

// DeleteVolume implements proxmox.Driver.
func (f *Fake) DeleteVolume(_ context.Context, node, storage, volid string) (proxmox.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.Fail["DeleteVolume"]; err != nil {
		return proxmox.Task{}, err
	}
	key := node + "/" + storage
	i := slices.IndexFunc(f.ISOs[key], func(v proxmox.Volume) bool { return v.VolID == volid })
	if i < 0 {
		return proxmox.Task{}, fmt.Errorf("volume %s: %w", volid, proxmox.ErrNotFound)
	}
	f.ISOs[key] = slices.Delete(f.ISOs[key], i, i+1)
	return f.record("DeleteVolume", key+" "+volid), nil
}

// SetHA implements proxmox.Driver.
func (f *Fake) SetHA(_ context.Context, ref proxmox.VMRef, _ proxmox.HASpec) error {
	_, err := f.vmOp("SetHA", ref, nil)
	return err
}

// ClearHA implements proxmox.Driver.
func (f *Fake) ClearHA(_ context.Context, ref proxmox.VMRef) error {
	_, err := f.vmOp("ClearHA", ref, nil)
	return err
}
