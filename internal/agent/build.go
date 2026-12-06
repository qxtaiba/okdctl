package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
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
// streaming every output line to progress, then locks the cluster directory
// down with LockDown. A non-zero exit surfaces as an *executor.ExitError.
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
		exitErr := &executor.ExitError{Command: installer, ExitCode: res.ExitCode, Stderr: res.Stderr}
		return ISOInfo{}, fmt.Errorf("build iso: %w", exitErr)
	}
	if err := LockDown(root); err != nil {
		return ISOInfo{}, err
	}
	return StatISO(ctx, root)
}

// LockDown chmods every regular file under the cluster directory to 0600 and
// every directory to 0700, skipping symlinks and tolerating an absent
// directory. The engine calls it again after install-complete, which rewrites
// auth/kubeconfig.
func LockDown(root string) error {
	r, err := os.OpenRoot(workspace.ClusterDir(root))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("lock down cluster dir: %w", err)
	}
	defer r.Close()
	err = fs.WalkDir(r.FS(), ".", func(path string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir():
			return r.Chmod(path, 0o700)
		case d.Type().IsRegular():
			return r.Chmod(path, 0o600)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("lock down cluster dir: %w", err)
	}
	return nil
}

// StatISO returns the size and sha256 of the ISO already in the cluster directory.
func StatISO(ctx context.Context, root string) (ISOInfo, error) {
	return statISOAt(ctx, workspace.ISOPath(root))
}

func statISOAt(ctx context.Context, path string) (ISOInfo, error) {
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
