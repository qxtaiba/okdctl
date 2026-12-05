package handoff

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/qxtaiba/okdctl/internal/cluster"
	"github.com/qxtaiba/okdctl/internal/workspace"
)

// EnsureLayout creates handoff/manifests (0755) and handoff/secrets (0700) and
// writes the gitignore that excludes secrets/ unless the operator already has
// one.
func EnsureLayout(root string) error {
	// MkdirAll gives handoff/ itself the first entry's mode: manifests stays first.
	dirs := []struct {
		path string
		mode fs.FileMode
	}{
		{workspace.HandoffManifestsDir(root), 0o755},
		{workspace.HandoffSecretsDir(root), 0o700},
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d.path, d.mode); err != nil {
			return fmt.Errorf("create %s: %w", d.path, err)
		}
	}
	gitignore := filepath.Join(root, workspace.HandoffDirName, ".gitignore")
	if _, err := os.Stat(gitignore); err == nil {
		return nil
	}
	//nolint:gosec // G306: a gitignore template holds no secret
	if err := os.WriteFile(gitignore, []byte("secrets/\n"), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", gitignore, err)
	}
	return nil
}

// Apply server-side applies every *.yaml and *.yml under handoff/secrets then
// handoff/manifests, sorted by name within each, one progress line per file.
// It refuses a secrets directory whose mode is not 0700 before touching the
// cluster.
func Apply(ctx context.Context, oc *cluster.OC, root string, progress func(string)) error {
	secrets := workspace.HandoffSecretsDir(root)
	if info, err := os.Stat(secrets); err == nil && info.Mode().Perm() != 0o700 {
		return fmt.Errorf("handoff/secrets is 0%o; chmod 700 it", info.Mode().Perm())
	}
	for _, dir := range []string{secrets, workspace.HandoffManifestsDir(root)} {
		if err := applyDir(ctx, oc, dir, progress); err != nil {
			return err
		}
	}
	return nil
}

func applyDir(ctx context.Context, oc *cluster.OC, dir string, progress func(string)) error {
	rel := filepath.Join(workspace.HandoffDirName, filepath.Base(dir))
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		progress("no " + rel + " directory")
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", rel, err)
	}
	for _, e := range entries {
		if e.IsDir() || !isManifest(e.Name()) {
			continue
		}
		name := filepath.Join(rel, e.Name())
		progress("apply " + name)
		manifest, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return fmt.Errorf("read %s: %w", name, err)
		}
		if err := oc.Apply(ctx, manifest); err != nil {
			return fmt.Errorf("apply %s: %w", name, err)
		}
	}
	return nil
}

func isManifest(name string) bool {
	ext := filepath.Ext(name)
	return ext == ".yaml" || ext == ".yml"
}
