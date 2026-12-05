package agent

import (
	"context"
	"fmt"
	"os"

	"github.com/qxtaiba/okdctl/internal/download"
	"github.com/qxtaiba/okdctl/internal/executor"
	"github.com/qxtaiba/okdctl/internal/workspace"
)

const installer = "openshift-install"

// ISOInfo describes the built agent ISO.
type ISOInfo struct {
	Path   string
	Size   int64
	SHA256 string
}

// ISOName returns the volume name the ISO is uploaded under on Proxmox.
func ISOName(infraID string) string { return "okd-" + infraID + "-agent.iso" }

// BuildISO runs openshift-install agent create image in the cluster directory,
// streaming every output line to progress, then locks the ISO and the
// installer state file down to 0600. A non-zero exit surfaces as an
// *executor.ExitError.
func BuildISO(ctx context.Context, root string, tools *Tools, progress func(string)) (ISOInfo, error) {
	// A dedicated executor: only this child needs tools.Dir on PATH (for
	// nmstatectl) and WithEnv is a construction option, not a per-call one.
	ex := executor.New(executor.WithEnv(tools.Env()))
	proc, err := ex.Start(ctx, func(l executor.Line) { progress(l.Text) }, tools.Path(installer),
		"agent", "create", "image", "--dir", workspace.ClusterDir(root), "--log-level", "info")
	if err != nil {
		return ISOInfo{}, fmt.Errorf("build iso: %w", err)
	}
	res, err := proc.Wait()
	if err != nil {
		return ISOInfo{}, fmt.Errorf("build iso: %w", err)
	}
	if res.ExitCode != 0 {
		return ISOInfo{}, fmt.Errorf("build iso: %w", &executor.ExitError{Command: installer, ExitCode: res.ExitCode, Stderr: res.Stderr})
	}
	for _, path := range []string{workspace.ISOPath(root), workspace.StateFilePath(root)} {
		if err := os.Chmod(path, 0o600); err != nil {
			return ISOInfo{}, fmt.Errorf("lock down %s: %w", path, err)
		}
	}
	return StatISO(ctx, root)
}

// StatISO returns the size and sha256 of the ISO already in the cluster directory.
func StatISO(ctx context.Context, root string) (ISOInfo, error) {
	path := workspace.ISOPath(root)
	fi, err := os.Stat(path)
	if err != nil {
		return ISOInfo{}, fmt.Errorf("stat iso: %w", err)
	}
	sum, err := download.CalculateChecksum(ctx, path)
	if err != nil {
		return ISOInfo{}, fmt.Errorf("checksum iso: %w", err)
	}
	return ISOInfo{Path: path, Size: fi.Size(), SHA256: sum}, nil
}
