package agent

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/qxtaiba/okdctl/internal/config"
	"github.com/qxtaiba/okdctl/internal/workspace"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLoadInputs(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	writeFile(t, filepath.Join(root, "pull-secret.json"), testPullSecret)
	writeFile(t, filepath.Join(root, "id.pub"), testSSHKey+"\n")
	manifests := workspace.ExtraManifestsDir(root)
	writeFile(t, filepath.Join(manifests, "98-a.yaml"), "a: 1\n")
	writeFile(t, filepath.Join(manifests, "99-b.yml"), "b: 1\n")
	writeFile(t, filepath.Join(manifests, "README.md"), "ignored\n")

	cfg := labConfig(func(c *config.Config) {
		c.Provider.Proxmox.VLAN = 7
		c.Files.PullSecret = "./pull-secret.json"
		c.Files.SSHPublicKey = "~/id.pub"
	})
	inv := mustBuild(t, cfg)
	in, err := LoadInputs(cfg, inv, root)
	if err != nil {
		t.Fatalf("LoadInputs: %v", err)
	}
	if in.Inventory.InfraID != testInfraID || len(in.Inventory.Nodes) != 3 {
		t.Errorf("Inventory = %+v; want the built inventory", in.Inventory)
	}
	if in.Domain != "k8s.local" || in.VLAN != 7 || in.Release != config.DefaultOKDVersion ||
		in.Network.MachineCIDR != cfg.Networking.MachineCIDR {
		t.Errorf("Domain/VLAN/Release/Network = %q/%d/%q/%q", in.Domain, in.VLAN, in.Release, in.Network.MachineCIDR)
	}
	if string(in.PullSecret) != testPullSecret {
		t.Errorf("PullSecret = %q", in.PullSecret)
	}
	if string(in.SSHKey) != testSSHKey {
		t.Errorf("SSHKey = %q", in.SSHKey)
	}
	if len(in.ExtraManifests) != 2 || string(in.ExtraManifests["98-a.yaml"]) != "a: 1\n" ||
		string(in.ExtraManifests["99-b.yml"]) != "b: 1\n" {
		t.Errorf("ExtraManifests = %q", in.ExtraManifests)
	}
}

func TestLoadInputs_TrimsTheSecrets(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "ps.json"), testPullSecret+"\n")
	writeFile(t, filepath.Join(root, "id.pub"), testSSHKey+"\n")
	cfg := labConfig(func(c *config.Config) {
		c.Files.PullSecret = filepath.Join(root, "ps.json")
		c.Files.SSHPublicKey = filepath.Join(root, "id.pub")
	})
	in, err := LoadInputs(cfg, mustBuild(t, cfg), root)
	if err != nil {
		t.Fatalf("LoadInputs: %v", err)
	}
	if string(in.PullSecret) != testPullSecret || string(in.SSHKey) != testSSHKey {
		t.Errorf("PullSecret/SSHKey = %q/%q; want them without the trailing newline", in.PullSecret, in.SSHKey)
	}
}

func TestLoadInputs_NoExtraManifestsDir(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "ps.json"), testPullSecret)
	writeFile(t, filepath.Join(root, "id.pub"), testSSHKey)
	cfg := labConfig(func(c *config.Config) {
		c.Files.PullSecret = filepath.Join(root, "ps.json")
		c.Files.SSHPublicKey = filepath.Join(root, "id.pub")
	})
	in, err := LoadInputs(cfg, mustBuild(t, cfg), root)
	if err != nil {
		t.Fatalf("LoadInputs: %v", err)
	}
	if len(in.ExtraManifests) != 0 {
		t.Errorf("ExtraManifests = %q; want none", in.ExtraManifests)
	}
}

func TestLoadInputs_MissingPullSecret(t *testing.T) {
	root := t.TempDir()
	missing := filepath.Join(root, "nope", "pull-secret.json")
	cfg := labConfig(func(c *config.Config) { c.Files.PullSecret = missing })
	_, err := LoadInputs(cfg, mustBuild(t, cfg), root)
	if err == nil || !strings.Contains(err.Error(), missing) {
		t.Fatalf("LoadInputs error = %v; want one naming %s", err, missing)
	}
}

func TestWriteInputs(t *testing.T) {
	root := t.TempDir()
	r := Rendered{InstallConfig: []byte("install: 1\n"), AgentConfig: []byte("agent: 1\n")}
	if err := WriteInputs(root, &r); err != nil {
		t.Fatalf("WriteInputs: %v", err)
	}
	dir := workspace.ClusterDir(root)
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Errorf("cluster dir perm = %o; want 700", perm)
	}
	for name, want := range map[string][]byte{"install-config.yaml": r.InstallConfig, "agent-config.yaml": r.AgentConfig} {
		path := filepath.Join(dir, name)
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s = %q; want %q", name, got, want)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Errorf("%s perm = %o; want 600", name, perm)
		}
	}
}
