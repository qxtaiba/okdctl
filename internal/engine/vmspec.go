package engine

import (
	"strconv"

	"github.com/qxtaiba/okdctl/internal/config"
	"github.com/qxtaiba/okdctl/internal/model"
	"github.com/qxtaiba/okdctl/internal/proxmox"
)

// vmSpec maps a node of the model onto the VM the driver creates for it:
// one SCSI slot per disk in order, the EFI vars on the main storage and the
// infra-ID as the tag.
func vmSpec(n *model.NodeSpec, px *config.ProxmoxConfig, infraID, isoVolID string) proxmox.VMSpec {
	disks := make([]proxmox.DiskSpec, len(n.Disks))
	for i, d := range n.Disks {
		disks[i] = proxmox.DiskSpec{Slot: "scsi" + strconv.Itoa(i), Storage: d.Storage, SizeGiB: d.SizeGiB, Serial: d.Serial}
	}
	return proxmox.VMSpec{
		VMID:       n.VMID,
		Name:       n.Name,
		CPUType:    px.CPUType,
		Cores:      n.CPU,
		MemoryMiB:  n.MemoryMiB,
		Disks:      disks,
		EFIStorage: px.Storage,
		MAC:        n.MAC,
		Bridge:     px.Bridge,
		VLAN:       px.VLAN,
		ISOVolID:   isoVolID,
		Tag:        infraID,
		Pool:       px.Pool,
	}
}
