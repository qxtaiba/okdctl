package proxmoxtest

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/qxtaiba/okdctl/internal/config"
	"github.com/qxtaiba/okdctl/internal/model"
	"github.com/qxtaiba/okdctl/internal/proxmox"
)

const (
	tag  = "lab-9f3a1c"
	vmid = 6010
)

func spec(t string) proxmox.VMSpec {
	return proxmox.VMSpec{
		VMID: vmid, Name: "lab-9f3a1c-master-0", Cores: 4, MemoryMiB: 16384,
		MAC: "BC:24:11:00:17:7A", ISOVolID: "local:iso/agent.x86_64.iso", Tag: t,
	}
}

func create(t *testing.T, f *Fake) {
	t.Helper()
	if _, err := f.CreateVM(context.Background(), "pve", spec(tag)); err != nil {
		t.Fatal(err)
	}
}

func TestFakeCreateVM(t *testing.T) {
	t.Run("same tag twice keeps one vm", func(t *testing.T) {
		f := New()
		create(t, f)
		create(t, f)
		if len(f.VMs) != 1 {
			t.Fatalf("VMs = %d, want 1", len(f.VMs))
		}
		if want := []string{"CreateVM 6010", "CreateVM 6010"}; !reflect.DeepEqual(f.Calls, want) {
			t.Fatalf("Calls = %q, want %q", f.Calls, want)
		}
	})
	t.Run("different tag errors", func(t *testing.T) {
		f := New()
		create(t, f)
		if _, err := f.CreateVM(context.Background(), "pve", spec("other-1a2b3c")); err == nil {
			t.Fatal("CreateVM with another tag succeeded")
		}
	})
}

func TestFakeFail(t *testing.T) {
	f := New()
	create(t, f)
	want := errors.New("boom")
	f.Fail["Start"] = want
	if _, err := f.Start(context.Background(), proxmox.VMRef{Node: "pve", VMID: vmid}); !errors.Is(err, want) {
		t.Fatalf("Start err = %v, want %v", err, want)
	}
	if st, _ := f.Status(context.Background(), proxmox.VMRef{VMID: vmid}); st.Status != "stopped" {
		t.Fatalf("Status = %q after refused Start, want stopped", st.Status)
	}
}

func TestFakeVMLifecycle(t *testing.T) {
	ctx := context.Background()
	f := New()
	create(t, f)
	ref := proxmox.VMRef{Node: "pve", VMID: vmid}
	if _, err := f.Start(ctx, ref); err != nil {
		t.Fatal(err)
	}
	if st, err := f.Status(ctx, ref); err != nil || st.Status != "running" {
		t.Fatalf("Status = %+v, %v; want running", st, err)
	}
	if _, err := f.Reset(ctx, ref); err != nil {
		t.Fatal(err)
	}
	cfg, err := f.VMConfig(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CDROM != "local:iso/agent.x86_64.iso" || cfg.MAC != "BC:24:11:00:17:7A" || cfg.Name != "lab-9f3a1c-master-0" {
		t.Fatalf("VMConfig = %+v", cfg)
	}
	if _, err := f.DetachISO(ctx, ref); err != nil {
		t.Fatal(err)
	}
	if cfg, _ = f.VMConfig(ctx, ref); cfg.CDROM != "" {
		t.Fatalf("CDROM = %q after DetachISO", cfg.CDROM)
	}
	vms, err := f.ListVMs(ctx)
	if err != nil || len(vms) != 1 || !reflect.DeepEqual(vms[0].Tags, []string{tag}) || vms[0].Status != "running" {
		t.Fatalf("ListVMs = %+v, %v", vms, err)
	}
	if err := f.WaitTask(ctx, proxmox.Task{}); err != nil {
		t.Fatal(err)
	}
	want := []string{"CreateVM 6010", "Start 6010", "Reset 6010", "DetachISO 6010"}
	if !reflect.DeepEqual(f.Calls, want) {
		t.Fatalf("Calls = %q, want %q", f.Calls, want)
	}
}

func TestFakeUnknownVMID(t *testing.T) {
	ctx := context.Background()
	f := New()
	ref := proxmox.VMRef{Node: "pve", VMID: 9999}
	for name, call := range map[string]func() error{
		"Status":   func() error { _, err := f.Status(ctx, ref); return err },
		"VMConfig": func() error { _, err := f.VMConfig(ctx, ref); return err },
		"Start":    func() error { _, err := f.Start(ctx, ref); return err },
		"DeleteVM": func() error { _, err := f.DeleteVM(ctx, ref); return err },
	} {
		if err := call(); !errors.Is(err, proxmox.ErrNotFound) {
			t.Errorf("%s err = %v, want ErrNotFound", name, err)
		}
	}
	if len(f.Calls) != 0 {
		t.Fatalf("Calls = %q after refused operations", f.Calls)
	}
}

func TestFakeUploadISO(t *testing.T) {
	ctx := context.Background()
	f := New()
	path := filepath.Join(t.TempDir(), "agent.iso")
	if err := os.WriteFile(path, []byte("0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.UploadISO(ctx, "pve", "local", path, "okd-x.iso", ""); err != nil {
		t.Fatal(err)
	}
	vols, err := f.ListISOs(ctx, "pve", "local")
	if err != nil {
		t.Fatal(err)
	}
	if want := []proxmox.Volume{{VolID: "local:iso/okd-x.iso", Size: 10}}; !reflect.DeepEqual(vols, want) {
		t.Fatalf("ListISOs = %+v, want %+v", vols, want)
	}
	if want := []string{"UploadISO pve/local okd-x.iso"}; !reflect.DeepEqual(f.Calls, want) {
		t.Fatalf("Calls = %q, want %q", f.Calls, want)
	}
	if _, err := f.UploadISO(ctx, "pve", "local", filepath.Join(t.TempDir(), "missing.iso"), "x.iso", ""); err == nil {
		t.Fatal("UploadISO of a missing file succeeded")
	}
}

type probe struct{ api, ingress netip.Addr }

func (probe) Alive(context.Context, netip.Addr) (proxmox.Liveness, error) {
	return proxmox.NoReply, nil
}

func (p probe) Resolve(_ context.Context, _ netip.Addr, name string) ([]netip.Addr, error) {
	if strings.HasPrefix(name, "api.") || strings.HasPrefix(name, "api-int.") {
		return []netip.Addr{p.api}, nil
	}
	return []netip.Addr{p.ingress}, nil
}

func (probe) NTPOffset(context.Context, string) (time.Duration, error) { return 0, nil }

func TestFakePreflightCleanFootprint(t *testing.T) {
	cfg := config.MinimalConfig()
	inv, err := model.Build(cfg, tag)
	if err != nil {
		t.Fatal(err)
	}
	in := proxmox.PreflightInputFor(&inv, cfg, "", 0)
	p := probe{api: inv.APIVIP, ingress: inv.IngressVIP}
	findings, err := proxmox.Preflight(context.Background(), New(), p, in)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 0 {
		t.Fatalf("findings = %+v, want none", findings)
	}
}
