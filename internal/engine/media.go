package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"

	"github.com/qxtaiba/okdctl/internal/agent"
	"github.com/qxtaiba/okdctl/internal/model"
	"github.com/qxtaiba/okdctl/internal/proxmox"
	"github.com/qxtaiba/okdctl/internal/steps"
	"github.com/qxtaiba/okdctl/internal/workspace"
)

// media is an ISO in its three homes: the local file, the ISO storage of
// each placement host and the VMs' CD-ROM slots.
type media struct {
	driver  proxmox.Driver
	storage string
	name    string
	volID   string
	local   string
	nodes   []string
}

// newMedia is the cluster's agent ISO.
func newMedia(d *Deps, inv *model.Inventory) *media {
	return newMediaNamed(d, inv, agent.ISOName(inv.InfraID), workspace.ISOPath(d.Root))
}

// newJoinMedia is the join ISO called name.
func newJoinMedia(d *Deps, inv *model.Inventory, name string) *media {
	return newMediaNamed(d, inv, name, agent.JoinISOPath(d.Root, name))
}

func newMediaNamed(d *Deps, inv *model.Inventory, name, local string) *media {
	px := &d.Cfg.Provider.Proxmox
	storage := cmp.Or(px.ISOStorage, px.Storage)
	m := &media{driver: d.Driver, storage: storage, name: name, volID: storage + ":iso/" + name, local: local}
	for i := range inv.Nodes {
		if h := inv.Nodes[i].Host; !slices.Contains(m.nodes, h) {
			m.nodes = append(m.nodes, h)
		}
	}
	return m
}

// hosts lists where the volume must live: each placement host, or the first
// alone when the ISO storage is shared.
func (m *media) hosts(ctx context.Context) ([]string, error) {
	storages, err := m.driver.Storages(ctx, m.nodes[0])
	if err != nil {
		return nil, fmt.Errorf("list storages on %s: %w", m.nodes[0], err)
	}
	i := slices.IndexFunc(storages, func(s proxmox.StorageInfo) bool { return s.Name == m.storage })
	if i >= 0 && storages[i].Shared {
		return m.nodes[:1], nil
	}
	return m.nodes, nil
}

// listedOn reports whether host's ISO storage holds the volume, at size when
// size is positive.
func (m *media) listedOn(ctx context.Context, host string, size int64) (bool, error) {
	vols, err := m.driver.ListISOs(ctx, host, m.storage)
	if err != nil {
		return false, fmt.Errorf("list isos on %s: %w", host, err)
	}
	return slices.ContainsFunc(vols, func(v proxmox.Volume) bool {
		return v.VolID == m.volID && (size <= 0 || v.Size == size)
	}), nil
}

// uploaded reports whether every host lists the volume at the local ISO's size.
func (m *media) uploaded(ctx context.Context) (bool, error) {
	fi, err := os.Stat(m.local)
	if err != nil {
		return false, fmt.Errorf("stat iso: %w", err)
	}
	hosts, err := m.hosts(ctx)
	if err != nil {
		return false, err
	}
	for _, h := range hosts {
		listed, err := m.listedOn(ctx, h, fi.Size())
		if err != nil || !listed {
			return false, err
		}
	}
	return true, nil
}

// upload puts the local ISO on every host that lacks it at this size,
// removing a same-named volume of another size first.
func (m *media) upload(ctx context.Context, progress steps.Progress) error {
	hosts, err := m.hosts(ctx)
	if err != nil {
		return err
	}
	info, err := agent.StatISO(ctx, m.local)
	if err != nil {
		return err
	}
	for _, h := range hosts {
		listed, err := m.listedOn(ctx, h, info.Size)
		if err != nil {
			return err
		}
		if listed {
			continue
		}
		if err := m.deleteOn(ctx, h, progress); err != nil {
			return err
		}
		progress(fmt.Sprintf("upload %s to %s/%s", m.volID, h, m.storage))
		task, err := m.driver.UploadISO(ctx, h, m.storage, info.Path, m.name, info.SHA256)
		if err := await(ctx, m.driver, "upload iso to "+h, task, err); err != nil {
			return err
		}
	}
	return nil
}

// deleteOn removes the volume from host when it lists it, whatever its size.
func (m *media) deleteOn(ctx context.Context, host string, progress steps.Progress) error {
	listed, err := m.listedOn(ctx, host, 0)
	if err != nil || !listed {
		return err
	}
	return m.deleteVolume(ctx, host, m.volID, progress)
}

func (m *media) deleteVolume(ctx context.Context, host, volID string, progress steps.Progress) error {
	progress(fmt.Sprintf("delete %s on %s", volID, host))
	task, err := m.driver.DeleteVolume(ctx, host, m.storage, volID)
	return await(ctx, m.driver, "delete iso on "+host, task, err)
}

func (m *media) deleteVolumes(ctx context.Context, progress steps.Progress) error {
	hosts, err := m.hosts(ctx)
	if err != nil {
		return err
	}
	for _, h := range hosts {
		if err := m.deleteOn(ctx, h, progress); err != nil {
			return err
		}
	}
	return nil
}

// volumesByPrefix lists the ISO volumes on host whose name starts with prefix.
func (m *media) volumesByPrefix(ctx context.Context, host, prefix string) ([]proxmox.Volume, error) {
	vols, err := m.driver.ListISOs(ctx, host, m.storage)
	if err != nil {
		return nil, fmt.Errorf("list isos on %s: %w", host, err)
	}
	return slices.DeleteFunc(vols, func(v proxmox.Volume) bool {
		_, name, _ := strings.Cut(v.VolID, ":iso/")
		return !strings.HasPrefix(name, prefix)
	}), nil
}

func (m *media) anyByPrefix(ctx context.Context, prefix string) (bool, error) {
	hosts, err := m.hosts(ctx)
	if err != nil {
		return false, err
	}
	for _, h := range hosts {
		vols, err := m.volumesByPrefix(ctx, h, prefix)
		if err != nil || len(vols) > 0 {
			return len(vols) > 0, err
		}
	}
	return false, nil
}

// deleteByPrefix removes every ISO volume whose name starts with prefix from
// every host.
func (m *media) deleteByPrefix(ctx context.Context, prefix string, progress steps.Progress) error {
	hosts, err := m.hosts(ctx)
	if err != nil {
		return err
	}
	for _, h := range hosts {
		vols, err := m.volumesByPrefix(ctx, h, prefix)
		if err != nil {
			return err
		}
		for i := range vols {
			if err := m.deleteVolume(ctx, h, vols[i].VolID, progress); err != nil {
				return err
			}
		}
	}
	return nil
}

// detached reports whether the local ISO is gone, no VM config carries a
// CD-ROM and no host lists the volume.
func (m *media) detached(ctx context.Context, configs map[int]proxmox.VMConfig) (bool, error) {
	if present(m.local) {
		return false, nil
	}
	for vmid := range configs {
		if configs[vmid].CDROM != "" {
			return false, nil
		}
	}
	hosts, err := m.hosts(ctx)
	if err != nil {
		return false, err
	}
	for _, h := range hosts {
		listed, err := m.listedOn(ctx, h, 0)
		if err != nil || listed {
			return false, err
		}
	}
	return true, nil
}

// detach ejects the ISO from every VM still holding it, deletes the volume
// from every host and removes the local file.
func (m *media) detach(ctx context.Context, vms []proxmox.VMSummary, progress steps.Progress) error {
	if err := ejectAll(ctx, m.driver, vms, progress); err != nil {
		return err
	}
	if err := m.deleteVolumes(ctx, progress); err != nil {
		return err
	}
	if err := os.Remove(m.local); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove iso: %w", err)
	}
	return nil
}

// ejectAll detaches the CD-ROM of every VM in vms still holding one.
func ejectAll(ctx context.Context, d proxmox.Driver, vms []proxmox.VMSummary, progress steps.Progress) error {
	for i := range vms {
		vm := &vms[i]
		cfg, err := d.VMConfig(ctx, vm.VMRef)
		if err != nil {
			return fmt.Errorf("read config of %s: %w", vm.Name, err)
		}
		if cfg.CDROM == "" {
			continue
		}
		progress("detach iso from " + vm.Name)
		task, err := d.DetachISO(ctx, vm.VMRef)
		if err := await(ctx, d, "detach iso from "+vm.Name, task, err); err != nil {
			return err
		}
	}
	return nil
}

// await settles a driver task, prefixing either failure with what it did.
func await(ctx context.Context, d proxmox.Driver, what string, task proxmox.Task, err error) error {
	if err == nil {
		err = d.WaitTask(ctx, task)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	return nil
}

func present(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
