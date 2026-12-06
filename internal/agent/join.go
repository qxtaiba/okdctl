package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/qxtaiba/okdctl/internal/executor"
	"github.com/qxtaiba/okdctl/internal/model"
	"github.com/qxtaiba/okdctl/internal/workspace"
)

const (
	ocTool      = "oc"
	joinISOFile = "node.x86_64.iso"
)

type joinConfig struct {
	CPUArchitecture string      `json:"cpuArchitecture"`
	SSHKey          string      `json:"sshKey"`
	Hosts           []agentHost `json:"hosts"`
}

// JoinISOName returns the volume name of the join ISO for the batch of node
// names, the same for any order of the same names.
func JoinISOName(infraID string, names []string) string {
	sorted := slices.Clone(names)
	slices.Sort(sorted)
	sum := sha256.Sum256([]byte(strings.Join(sorted, "\n")))
	return "okd-" + infraID + "-join-" + hex.EncodeToString(sum[:4]) + ".iso"
}

// JoinISOPath returns where BuildJoinISO leaves the join ISO called name.
func JoinISOPath(root, name string) string {
	return filepath.Join(workspace.JoinDir(root), name)
}

// RenderJoin marshals nodes-config.yaml for oc adm node-image create over
// the nodes to join.
func RenderJoin(in *RenderInput, nodes []model.NodeSpec) ([]byte, error) {
	machine, err := netip.ParsePrefix(in.Cfg.Networking.MachineCIDR)
	if err != nil {
		return nil, fmt.Errorf("parse machine_cidr: %w", err)
	}
	hosts := make([]agentHost, 0, len(nodes))
	for i := range nodes {
		n := &nodes[i]
		hosts = append(hosts, agentHost{
			Hostname:        n.Name,
			Interfaces:      []hostInterface{{Name: nicName, MACAddress: n.MAC}},
			RootDeviceHints: rootDeviceHints{SerialNumber: n.Disks[0].Serial},
			NetworkConfig:   nmstateFor(in.Cfg, n, machine.Bits()),
		})
	}
	out, err := yaml.Marshal(joinConfig{CPUArchitecture: "x86_64", SSHKey: string(in.SSHKey), Hosts: hosts})
	if err != nil {
		return nil, fmt.Errorf("marshal nodes-config: %w", err)
	}
	return out, nil
}

// BuildJoinISO writes config to the join directory, runs oc adm node-image
// create there streaming every output line to progress, renames the ISO to
// name and locks the cluster directory down. A non-zero exit removes the
// partial ISO and surfaces as an *executor.ExitError.
func BuildJoinISO(ctx context.Context, root string, tools *Tools, kubeconfig, pullSecretPath string,
	config []byte, name string, progress func(string),
) (ISOInfo, error) {
	join := workspace.JoinDir(root)
	if err := os.MkdirAll(join, 0o700); err != nil {
		return ISOInfo{}, fmt.Errorf("create join dir: %w", err)
	}
	if err := os.WriteFile(workspace.JoinConfigPath(root), config, 0o600); err != nil {
		return ISOInfo{}, fmt.Errorf("write nodes-config: %w", err)
	}
	built := filepath.Join(join, joinISOFile)
	proc, err := tools.Ex.Start(ctx, func(l executor.Line) { progress(l.Text) }, tools.Path(ocTool),
		"--kubeconfig", kubeconfig, "adm", "node-image", "create", "--dir", join, "--registry-config", pullSecretPath)
	if err != nil {
		return ISOInfo{}, fmt.Errorf("build join iso: %w", err)
	}
	res, err := proc.Wait()
	if err != nil {
		return ISOInfo{}, fmt.Errorf("build join iso: %w", err)
	}
	if res.ExitCode != 0 {
		if rmErr := os.Remove(built); rmErr != nil && !errors.Is(rmErr, fs.ErrNotExist) {
			return ISOInfo{}, fmt.Errorf("remove partial join iso: %w", rmErr)
		}
		exitErr := &executor.ExitError{Command: ocTool, ExitCode: res.ExitCode, Stderr: res.Stderr}
		return ISOInfo{}, fmt.Errorf("build join iso: %w", exitErr)
	}
	path := JoinISOPath(root, name)
	if err := os.Rename(built, path); err != nil {
		return ISOInfo{}, fmt.Errorf("rename join iso: %w", err)
	}
	if err := LockDown(root); err != nil {
		return ISOInfo{}, err
	}
	return statISOAt(ctx, path)
}
