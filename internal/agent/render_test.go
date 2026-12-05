package agent

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/qxtaiba/okdctl/internal/config"
	"github.com/qxtaiba/okdctl/internal/model"
)

const (
	testInfraID    = "lab-9f3a1c"
	testPullSecret = `{"auths":{"registry.example":{"auth":"Zm9vOmJhcg=="}}}`
	testSSHKey     = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIHOwTnV4aMCOpfu75ZVipPPDHWOU9MUdXloUa6MGF/Dc okdctl-golden"
)

func labConfig(mutate func(*config.Config)) *config.Config {
	cfg := config.MinimalConfig()
	cfg.Cluster.Name = "lab"
	if mutate != nil {
		mutate(cfg)
	}
	return cfg
}

func mustBuild(t *testing.T, cfg *config.Config) *model.Inventory {
	t.Helper()
	inv, err := model.Build(cfg, testInfraID)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	return &inv
}

func mustRender(t *testing.T, cfg *config.Config, pullSecret, sshKey string) Rendered {
	t.Helper()
	r, err := Render(&RenderInput{Cfg: cfg, Inv: mustBuild(t, cfg), PullSecret: []byte(pullSecret), SSHKey: []byte(sshKey)})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	return r
}

func golden(t *testing.T, path string, got []byte) {
	t.Helper()
	if os.Getenv("OKDCTL_UPDATE_GOLDEN") != "" {
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, got, 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read golden: %v (accept with OKDCTL_UPDATE_GOLDEN=1 go test ./internal/agent/)", err)
	}
	if !bytes.Equal(want, got) {
		t.Errorf("%s differs from golden (accept with OKDCTL_UPDATE_GOLDEN=1):\n--- want\n%s\n--- got\n%s", path, want, got)
	}
}

func TestRender_Golden(t *testing.T) {
	cases := map[string]func(*config.Config){
		"3+0": nil,
		"3+2": func(c *config.Config) { c.Workers.Count = 2 },
		"override-ip": func(c *config.Config) {
			c.Workers.Count = 2
			c.Nodes = map[string]config.NodeOverride{"lab-worker1": {IP: "192.168.1.177"}}
		},
		"vlan": func(c *config.Config) { c.Provider.Proxmox.VLAN = 100 },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			r := mustRender(t, labConfig(mutate), testPullSecret, testSSHKey)
			dir := filepath.Join("testdata", "render", name)
			golden(t, filepath.Join(dir, "install-config.yaml"), r.InstallConfig)
			golden(t, filepath.Join(dir, "agent-config.yaml"), r.AgentConfig)
		})
	}
}

func TestRender_SecretsSurviveYAML(t *testing.T) {
	secret := "{\"auths\":{\"it's\":{\"auth\":\"a#b\"}}}\n# not a comment\n"
	key := "ssh-ed25519 AAAA 'quoted' \"double\" #tail"
	r := mustRender(t, labConfig(nil), secret, key)
	var got struct {
		PullSecret string `json:"pullSecret"`
		SSHKey     string `json:"sshKey"`
	}
	if err := yaml.Unmarshal(r.InstallConfig, &got); err != nil {
		t.Fatalf("unmarshal install-config: %v", err)
	}
	if got.PullSecret != secret {
		t.Errorf("pullSecret = %q; want %q", got.PullSecret, secret)
	}
	if got.SSHKey != key {
		t.Errorf("sshKey = %q; want %q", got.SSHKey, key)
	}
}

func TestRender_RendezvousIsMaster0(t *testing.T) {
	cfg := labConfig(func(c *config.Config) {
		c.Nodes = map[string]config.NodeOverride{"lab-master0": {IP: "192.168.1.201"}}
	})
	r := mustRender(t, cfg, testPullSecret, testSSHKey)
	var got struct {
		RendezvousIP string `json:"rendezvousIP"`
	}
	if err := yaml.Unmarshal(r.AgentConfig, &got); err != nil {
		t.Fatalf("unmarshal agent-config: %v", err)
	}
	if got.RendezvousIP != "192.168.1.201" {
		t.Errorf("rendezvousIP = %q; want master0's 192.168.1.201", got.RendezvousIP)
	}
}
