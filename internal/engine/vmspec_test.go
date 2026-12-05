package engine

import (
	"reflect"
	"testing"

	"github.com/qxtaiba/okdctl/internal/config"
	"github.com/qxtaiba/okdctl/internal/model"
	"github.com/qxtaiba/okdctl/internal/proxmox"
)

func TestVMSpec_WorkerWithTwoDisks(t *testing.T) {
	n := &model.NodeSpec{
		Role: model.RoleWorker, Index: 1, Name: "lab-worker1", VMID: 6101, MAC: "02:9f:3a:00:17:d5",
		Host: "pve2", CPU: 8, MemoryMiB: 16384,
		Disks: []model.Disk{
			{SizeGiB: 120, Storage: "local-lvm", Serial: "okd6101d0"},
			{SizeGiB: 500, Storage: "ceph", Serial: "okd6101d1", Wipe: true},
		},
	}
	px := &config.ProxmoxConfig{
		Storage: "local-lvm", ISOStorage: "local", Bridge: "vmbr0", VLAN: 7, CPUType: "x86-64-v3", Pool: "okd",
	}
	got := vmSpec(n, px, "lab-9f3a1c", "local:iso/okd-lab-9f3a1c-agent.iso")
	want := proxmox.VMSpec{
		VMID: 6101, Name: "lab-worker1", CPUType: "x86-64-v3", Cores: 8, MemoryMiB: 16384,
		Disks: []proxmox.DiskSpec{
			{Slot: "scsi0", Storage: "local-lvm", SizeGiB: 120, Serial: "okd6101d0"},
			{Slot: "scsi1", Storage: "ceph", SizeGiB: 500, Serial: "okd6101d1"},
		},
		EFIStorage: "local-lvm", MAC: "02:9f:3a:00:17:d5", Bridge: "vmbr0", VLAN: 7,
		ISOVolID: "local:iso/okd-lab-9f3a1c-agent.iso", Tag: "lab-9f3a1c", Pool: "okd",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("vmSpec = %+v\nwant %+v", got, want)
	}
}
