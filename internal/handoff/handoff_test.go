package handoff

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/qxtaiba/okdctl/internal/cluster"
	"github.com/qxtaiba/okdctl/internal/executor"
	"github.com/qxtaiba/okdctl/internal/workspace"
)

const shimScript = `#!/bin/sh
printf '%s\n' "$*" >> "$OC_DIR/argv"
cat >> "$OC_DIR/stdin"
[ -f "$OC_DIR/exit" ] && exit "$(cat "$OC_DIR/exit")"
exit 0
`

type fixture struct {
	oc       *cluster.OC
	ocDir    string
	root     string
	progress []string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ocDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(ocDir, "oc"), []byte(shimScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", ocDir+":"+os.Getenv("PATH"))
	ex := executor.New(executor.WithEnv([]string{"OC_DIR=" + ocDir}))
	return &fixture{
		oc:    &cluster.OC{Bin: "oc", Kubeconfig: "/ws/auth/kubeconfig", Ex: ex},
		ocDir: ocDir,
		root:  t.TempDir(),
	}
}

func (f *fixture) record(line string) { f.progress = append(f.progress, line) }

func (f *fixture) apply(t *testing.T) error {
	t.Helper()
	return Apply(context.Background(), f.oc, f.root, f.record)
}

func put(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) read(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(f.ocDir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func (f *fixture) applyCalls(t *testing.T) int {
	t.Helper()
	if _, err := os.Stat(filepath.Join(f.ocDir, "argv")); err != nil {
		return 0
	}
	return strings.Count(f.read(t, "argv"), "\n")
}

func mode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode().Perm()
}

func TestEnsureLayout(t *testing.T) {
	t.Run("creates both directories and the gitignore", func(t *testing.T) {
		root := t.TempDir()
		if err := EnsureLayout(root); err != nil {
			t.Fatalf("EnsureLayout: %v", err)
		}
		if got := mode(t, workspace.HandoffManifestsDir(root)); got != 0o755 {
			t.Errorf("manifests mode = %o; want 755", got)
		}
		if got := mode(t, workspace.HandoffSecretsDir(root)); got != 0o700 {
			t.Errorf("secrets mode = %o; want 700", got)
		}
		b, err := os.ReadFile(filepath.Join(root, workspace.HandoffDirName, ".gitignore"))
		if err != nil {
			t.Fatal(err)
		}
		if string(b) != "secrets/\n" {
			t.Errorf("gitignore = %q; want %q", b, "secrets/\n")
		}
	})

	t.Run("keeps an existing gitignore", func(t *testing.T) {
		root := t.TempDir()
		if err := EnsureLayout(root); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(root, workspace.HandoffDirName, ".gitignore")
		if err := os.WriteFile(path, []byte("secrets/\n*.bak\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := EnsureLayout(root); err != nil {
			t.Fatalf("second EnsureLayout: %v", err)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(b) != "secrets/\n*.bak\n" {
			t.Errorf("gitignore = %q; want the operator's version kept", b)
		}
	})
}

func TestApply(t *testing.T) {
	t.Run("secrets before manifests, alphabetical within", func(t *testing.T) {
		f := newFixture(t)
		if err := EnsureLayout(f.root); err != nil {
			t.Fatal(err)
		}
		secrets, manifests := workspace.HandoffSecretsDir(f.root), workspace.HandoffManifestsDir(f.root)
		put(t, manifests, "10-ns.yaml", "m1\n")
		put(t, manifests, "00-crd.yml", "m0\n")
		put(t, manifests, "README.md", "not a manifest\n")
		put(t, secrets, "b.yaml", "s1\n")
		put(t, secrets, "a.yaml", "s0\n")
		if err := f.apply(t); err != nil {
			t.Fatalf("Apply: %v", err)
		}
		if got := f.read(t, "stdin"); got != "s0\ns1\nm0\nm1\n" {
			t.Errorf("stdin = %q; want secrets a, b then manifests 00, 10", got)
		}
		wantArgv := strings.Repeat("--kubeconfig /ws/auth/kubeconfig apply --server-side -f -\n", 4)
		if got := f.read(t, "argv"); got != wantArgv {
			t.Errorf("argv = %q; want four server-side applies", got)
		}
		wantProgress := []string{
			"apply handoff/secrets/a.yaml",
			"apply handoff/secrets/b.yaml",
			"apply handoff/manifests/00-crd.yml",
			"apply handoff/manifests/10-ns.yaml",
		}
		if !slices.Equal(f.progress, wantProgress) {
			t.Errorf("progress = %q; want %q", f.progress, wantProgress)
		}
	})

	t.Run("missing directories are one progress line each", func(t *testing.T) {
		f := newFixture(t)
		if err := f.apply(t); err != nil {
			t.Fatalf("Apply: %v", err)
		}
		want := []string{"no handoff/secrets directory", "no handoff/manifests directory"}
		if !slices.Equal(f.progress, want) {
			t.Errorf("progress = %q; want %q", f.progress, want)
		}
		if f.applyCalls(t) != 0 {
			t.Error("oc was invoked for missing directories")
		}
	})

	t.Run("refuses a loose secrets directory", func(t *testing.T) {
		f := newFixture(t)
		if err := EnsureLayout(f.root); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(workspace.HandoffSecretsDir(f.root), 0o755); err != nil {
			t.Fatal(err)
		}
		put(t, workspace.HandoffManifestsDir(f.root), "a.yaml", "m\n")
		err := f.apply(t)
		if err == nil || err.Error() != "handoff/secrets is 0755; chmod 700 it" {
			t.Fatalf("err = %v; want the chmod refusal", err)
		}
		if f.applyCalls(t) != 0 {
			t.Error("oc was invoked despite the refusal")
		}
	})

	t.Run("a failing file stops the run and is named", func(t *testing.T) {
		f := newFixture(t)
		if err := EnsureLayout(f.root); err != nil {
			t.Fatal(err)
		}
		put(t, workspace.HandoffSecretsDir(f.root), "a.yaml", "s\n")
		put(t, workspace.HandoffManifestsDir(f.root), "a.yaml", "m\n")
		put(t, f.ocDir, "exit", "1")
		err := f.apply(t)
		if err == nil || !strings.HasPrefix(err.Error(), "apply handoff/secrets/a.yaml: ") {
			t.Fatalf("err = %v; want the secrets file named", err)
		}
		if n := f.applyCalls(t); n != 1 {
			t.Errorf("oc calls = %d; want 1", n)
		}
	})
}
