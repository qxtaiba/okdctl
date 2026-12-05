package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"

	"github.com/qxtaiba/okdctl/internal/agent"
	"github.com/qxtaiba/okdctl/internal/model"
	"github.com/qxtaiba/okdctl/internal/proxmox"
	"github.com/qxtaiba/okdctl/internal/steps"
	"github.com/qxtaiba/okdctl/internal/workspace"
)

// media is the agent ISO in its three homes: the local file, the ISO storage
// of each placement host and the VMs' CD-ROM slots.
type media struct {
	driver  proxmox.Driver
	root    string
	storage string
	name    string
	volID   string
	nodes   []string
}

func newMedia(d *Deps, inv *model.Inventory) *media {
	px := &d.Cfg.Provider.Proxmox
	storage, name := cmp.Or(px.ISOStorage, px.Storage), agent.ISOName(inv.InfraID)
	m := &media{driver: d.Driver, root: d.Root, storage: storage, name: name, volID: storage + ":iso/" + name}
	for i := range inv.Nodes {
		if h := inv.Nodes[i].Host; !slices.Contains(m.nodes, h) {
			m.nodes = append(m.nodes, h)
		}
	}
	return m
}

func (m *media) path() string { return workspace.ISOPath(m.root) }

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
	fi, err := os.Stat(m.path())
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
	info, err := agent.StatISO(ctx, m.root)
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
	progress(fmt.Sprintf("delete %s on %s", m.volID, host))
	task, err := m.driver.DeleteVolume(ctx, host, m.storage, m.volID)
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

// detached reports whether the local ISO is gone, no VM carries a CD-ROM and
// no host lists the volume.
func (m *media) detached(ctx context.Context, vms []proxmox.VMSummary) (bool, error) {
	if present(m.path()) {
		return false, nil
	}
	for i := range vms {
		cfg, err := m.driver.VMConfig(ctx, vms[i].VMRef)
		if err != nil {
			return false, fmt.Errorf("read config of %s: %w", vms[i].Name, err)
		}
		if cfg.CDROM != "" {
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
	for i := range vms {
		vm := &vms[i]
		cfg, err := m.driver.VMConfig(ctx, vm.VMRef)
		if err != nil {
			return fmt.Errorf("read config of %s: %w", vm.Name, err)
		}
		if cfg.CDROM == "" {
			continue
		}
		progress("detach iso from " + vm.Name)
		task, err := m.driver.DetachISO(ctx, vm.VMRef)
		if err := await(ctx, m.driver, "detach iso from "+vm.Name, task, err); err != nil {
			return err
		}
	}
	if err := m.deleteVolumes(ctx, progress); err != nil {
		return err
	}
	if err := os.Remove(m.path()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove iso: %w", err)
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
