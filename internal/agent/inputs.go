package agent

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/qxtaiba/okdctl/internal/config"
	"github.com/qxtaiba/okdctl/internal/model"
	"github.com/qxtaiba/okdctl/internal/system"
	"github.com/qxtaiba/okdctl/internal/workspace"
)

// LoadInputs reads the pull secret and the SSH key, trimmed of surrounding
// whitespace, plus every *.yaml or *.yml extra manifest under the workspace
// and fills the ISO-baked Inputs; a relative files path resolves against root.
func LoadInputs(cfg *config.Config, inv *model.Inventory, root string) (*model.Inputs, error) {
	pullSecret, err := os.ReadFile(InputPath(root, cfg.Files.PullSecret))
	if err != nil {
		return nil, fmt.Errorf("read pull secret: %w", err)
	}
	sshKey, err := os.ReadFile(InputPath(root, cfg.Files.SSHPublicKey))
	if err != nil {
		return nil, fmt.Errorf("read ssh public key: %w", err)
	}
	manifests, err := readManifests(workspace.ExtraManifestsDir(root))
	if err != nil {
		return nil, err
	}
	return &model.Inputs{
		Inventory:      *inv,
		Domain:         cfg.Cluster.Domain,
		Network:        cfg.Networking,
		VLAN:           cfg.Provider.Proxmox.VLAN,
		Release:        cfg.Distribution.Version,
		PullSecret:     bytes.TrimSpace(pullSecret),
		SSHKey:         bytes.TrimSpace(sshKey),
		ExtraManifests: manifests,
	}, nil
}

// InputPath resolves a files entry: ~ expands and a relative path is taken
// against the workspace root.
func InputPath(root, path string) string {
	path = system.ExpandPath(path)
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(root, path)
}

func readManifests(dir string) (map[string][]byte, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list extra manifests: %w", err)
	}
	manifests := map[string][]byte{}
	for _, e := range entries {
		if ext := filepath.Ext(e.Name()); e.IsDir() || (ext != ".yaml" && ext != ".yml") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, fmt.Errorf("read extra manifest: %w", err)
		}
		manifests[e.Name()] = data
	}
	return manifests, nil
}

// WriteInputs writes install-config.yaml and agent-config.yaml into the
// cluster directory at 0600, creating it 0700.
func WriteInputs(root string, r *Rendered) error {
	dir := workspace.ClusterDir(root)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create cluster dir: %w", err)
	}
	files := map[string][]byte{"install-config.yaml": r.InstallConfig, "agent-config.yaml": r.AgentConfig}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			return fmt.Errorf("write %s: %w", name, err)
		}
	}
	return nil
}
