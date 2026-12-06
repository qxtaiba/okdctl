package engine

import (
	"cmp"
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/qxtaiba/okdctl/internal/model"
)

const noneText = "—"

// SpecText renders the config column: cores, memory, the disks joined by +
// and the host, or — without a spec.
func (r *PlanRow) SpecText() string {
	if r.Spec == nil {
		return noneText
	}
	sizes := make([]int, len(r.Spec.Disks))
	for i := range r.Spec.Disks {
		sizes[i] = r.Spec.Disks[i].SizeGiB
	}
	return shapeText(r.Spec.CPU, r.Spec.MemoryMiB, sizes, r.Spec.Host)
}

// ProxmoxText renders the proxmox column in SpecText's shape from the VM
// config and the host it runs on, or — without a config.
func (r *PlanRow) ProxmoxText() string {
	if r.Config == nil {
		return noneText
	}
	slots := slices.SortedFunc(maps.Keys(r.Config.Disks), compareSlots)
	sizes := make([]int, len(slots))
	for i, slot := range slots {
		sizes[i] = r.Config.Disks[slot].SizeGiB
	}
	host := ""
	if r.VM != nil {
		host = r.VM.Node
	}
	return shapeText(r.Config.Cores, r.Config.MemoryMiB, sizes, host)
}

// KubernetesText renders the Node's state: Ready or NotReady, with
// ",cordoned" when unschedulable, or — without a Node.
func (r *PlanRow) KubernetesText() string {
	if r.Node == nil {
		return noneText
	}
	s := "Ready"
	if !r.Node.Ready {
		s = "NotReady"
	}
	if r.Node.Unschedulable {
		s += ",cordoned"
	}
	return s
}

// MarshalJSON emits the dry-run table's text columns, so the status JSON is
// stable and small; the actions are left out.
func (r *PlanRow) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Name       string     `json:"name"`
		Role       model.Role `json:"role"`
		VMID       int        `json:"vmid"`
		Spec       string     `json:"spec"`
		Proxmox    string     `json:"proxmox"`
		Kubernetes string     `json:"kubernetes"`
	}{r.Name, r.Role, r.VMID, r.SpecText(), r.ProxmoxText(), r.KubernetesText()})
}

// ActionText renders the action column: the kinds joined by ", ", a refusal
// as "refuse: <reason>", or "none".
func (r *PlanRow) ActionText() string {
	if len(r.Actions) == 0 {
		return "none"
	}
	labels := make([]string, len(r.Actions))
	for i := range r.Actions {
		labels[i] = r.Actions[i].label()
	}
	return strings.Join(labels, ", ")
}

func (a *Action) label() string {
	switch {
	case a.Kind == ActRefuse:
		return "refuse: " + a.Detail
	case a.Kind == ActUnmanaged:
		return "unmanaged (--prune to remove)"
	case a.Kind == ActGrow && strings.HasPrefix(a.Detail, "disk "+rootDiskSlot+" "):
		return "grow (" + rootGrowNote + ")"
	case a.Kind == ActPowerCycle && !a.Disruptive && a.Detail != "":
		return "power-cycle (" + a.Detail + ")"
	}
	return string(a.Kind)
}

func shapeText(cores, memoryMiB int, sizesGiB []int, host string) string {
	parts := []string{strconv.Itoa(cores) + "c", memText(memoryMiB)}
	if len(sizesGiB) > 0 {
		disks := make([]string, len(sizesGiB))
		for i, g := range sizesGiB {
			disks[i] = strconv.Itoa(g) + "G"
		}
		parts = append(parts, strings.Join(disks, "+"))
	}
	if host != "" {
		parts = append(parts, host)
	}
	return strings.Join(parts, " ")
}

func memText(mib int) string {
	if mib%1024 == 0 {
		return strconv.Itoa(mib/1024) + "Gi"
	}
	return strconv.Itoa(mib) + "Mi"
}

// compareSlots orders disk slots by bus then number, so scsi10 follows scsi9.
func compareSlots(a, b string) int {
	ab, an := splitSlot(a)
	bb, bn := splitSlot(b)
	return cmp.Or(cmp.Compare(ab, bb), cmp.Compare(an, bn))
}

func splitSlot(slot string) (bus string, n int) {
	i := strings.LastIndexFunc(slot, func(r rune) bool { return r < '0' || r > '9' }) + 1
	n, _ = strconv.Atoi(slot[i:])
	return slot[:i], n
}
