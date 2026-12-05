package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/qxtaiba/okdctl/internal/executor"
)

const kubeconfig = "/ws/auth/kubeconfig"

const shimScript = `#!/bin/sh
printf '%s\n' "$*" >> "$OC_DIR/argv"
cat > "$OC_DIR/stdin"
[ -f "$OC_DIR/stdout" ] && cat "$OC_DIR/stdout"
[ -f "$OC_DIR/stderr" ] && cat "$OC_DIR/stderr" >&2
[ -f "$OC_DIR/exit" ] && exit "$(cat "$OC_DIR/exit")"
exit 0
`

type shim struct {
	oc  *OC
	dir string
}

func newShim(t *testing.T) *shim {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "oc"), []byte(shimScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	ex := executor.New(executor.WithEnv([]string{"OC_DIR=" + dir}))
	return &shim{dir: dir, oc: &OC{Bin: "oc", Kubeconfig: kubeconfig, Ex: ex}}
}

func (s *shim) write(t *testing.T, name string, content []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(s.dir, name), content, 0o600); err != nil {
		t.Fatal(err)
	}
}

func (s *shim) stdout(t *testing.T, content []byte) { s.write(t, "stdout", content) }

func (s *shim) fixture(t *testing.T, name string) { s.stdout(t, readFixture(t, name)) }

func (s *shim) fail(t *testing.T, stderr string) {
	t.Helper()
	s.write(t, "exit", []byte("1"))
	s.write(t, "stderr", []byte(stderr+"\n"))
}

func (s *shim) read(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(s.dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func (s *shim) argv(t *testing.T) []string {
	t.Helper()
	if _, err := os.Stat(filepath.Join(s.dir, "argv")); err != nil {
		return nil
	}
	return strings.Split(strings.TrimSuffix(s.read(t, "argv"), "\n"), "\n")
}

func (s *shim) wantArgv(t *testing.T, want ...string) {
	t.Helper()
	for i := range want {
		want[i] = "--kubeconfig " + kubeconfig + " " + want[i]
	}
	if got := s.argv(t); !slices.Equal(got, want) {
		t.Errorf("argv = %q; want %q", got, want)
	}
}

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func listItem(t *testing.T, list []byte, i int) []byte {
	t.Helper()
	var l struct{ Items []json.RawMessage }
	if err := json.Unmarshal(list, &l); err != nil {
		t.Fatal(err)
	}
	return l.Items[i]
}

func TestOC_Run(t *testing.T) {
	t.Run("prepends the kubeconfig", func(t *testing.T) {
		s := newShim(t)
		s.stdout(t, []byte("system:admin\n"))
		res, err := s.oc.Run(context.Background(), "whoami")
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.Stdout != "system:admin" {
			t.Errorf("Stdout = %q; want system:admin", res.Stdout)
		}
		s.wantArgv(t, "whoami")
	})

	t.Run("non-zero exit is an ExitError", func(t *testing.T) {
		s := newShim(t)
		s.fail(t, "error: You must be logged in to the server (Unauthorized)")
		_, err := s.oc.Run(context.Background(), "whoami")
		var exitErr *executor.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatalf("err = %v; want *executor.ExitError", err)
		}
		if exitErr.Command != "oc" || exitErr.ExitCode != 1 || !strings.Contains(exitErr.Stderr, "Unauthorized") {
			t.Errorf("ExitError = %+v; want oc exit 1 with the stderr", exitErr)
		}
	})
}

func TestOC_GetJSON(t *testing.T) {
	t.Run("decodes get -o json", func(t *testing.T) {
		s := newShim(t)
		s.fixture(t, "nodes.json")
		var nodes list
		if err := s.oc.GetJSON(context.Background(), &nodes, "nodes"); err != nil {
			t.Fatalf("GetJSON: %v", err)
		}
		if len(nodes.Items) != 2 || nodes.Items[1].Metadata.Name != "lab-master1" {
			t.Errorf("items = %+v; want the two fixture nodes", nodes.Items)
		}
		s.wantArgv(t, "get nodes -o json")
	})

	t.Run("reads past the executor's 200-line tail", func(t *testing.T) {
		s := newShim(t)
		s.stdout(t, []byte(`{"kind":"List","items":[`+strings.Repeat("\n", 300)+`{"metadata":{"name":"a"}}]}`))
		var got list
		if err := s.oc.GetJSON(context.Background(), &got, "nodes"); err != nil {
			t.Fatalf("GetJSON: %v", err)
		}
		if len(got.Items) != 1 || got.Items[0].Metadata.Name != "a" {
			t.Errorf("items = %+v; want the one item after the padding", got.Items)
		}
	})

	t.Run("empty reply leaves out untouched", func(t *testing.T) {
		s := newShim(t)
		var cm struct{ Data map[string]string }
		if err := s.oc.GetJSON(context.Background(), &cm, "configmap", "bootstrap", "-n", "kube-system", "--ignore-not-found"); err != nil {
			t.Fatalf("GetJSON: %v", err)
		}
		if cm.Data != nil {
			t.Errorf("Data = %v; want nil", cm.Data)
		}
		s.wantArgv(t, "get configmap bootstrap -n kube-system --ignore-not-found -o json")
	})

	t.Run("non-zero exit is an ExitError", func(t *testing.T) {
		s := newShim(t)
		s.fail(t, `error: the server doesn't have a resource type "nodez"`)
		var out any
		err := s.oc.GetJSON(context.Background(), &out, "nodez")
		var exitErr *executor.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode != 1 {
			t.Fatalf("err = %v; want *executor.ExitError exit 1", err)
		}
	})

	t.Run("malformed reply is a decode error", func(t *testing.T) {
		s := newShim(t)
		s.stdout(t, []byte("not json"))
		var out any
		err := s.oc.GetJSON(context.Background(), &out, "nodes")
		if err == nil || !strings.HasPrefix(err.Error(), "decode nodes: ") {
			t.Fatalf("err = %v; want a decode error", err)
		}
	})
}

func TestOC_Apply(t *testing.T) {
	s := newShim(t)
	manifest := []byte("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: okdctl\n")
	if err := s.oc.Apply(context.Background(), manifest); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	s.wantArgv(t, "apply --server-side -f -")
	if got := s.read(t, "stdin"); got != string(manifest) {
		t.Errorf("stdin = %q; want the manifest", got)
	}
}

func TestOC_Patch(t *testing.T) {
	s := newShim(t)
	if err := s.oc.Patch(context.Background(), "clusterversion", "version", `{"spec":{"channel":"stable-4"}}`); err != nil {
		t.Fatalf("Patch: %v", err)
	}
	s.wantArgv(t, `patch clusterversion version --type merge -p {"spec":{"channel":"stable-4"}}`)
}

func TestOC_Delete(t *testing.T) {
	t.Run("ignores a missing object", func(t *testing.T) {
		s := newShim(t)
		if err := s.oc.Delete(context.Background(), "namespace", "assisted-installer"); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		s.wantArgv(t, "delete namespace assisted-installer --ignore-not-found")
	})

	t.Run("wraps a non-zero exit", func(t *testing.T) {
		s := newShim(t)
		s.fail(t, "error: forbidden")
		err := s.oc.Delete(context.Background(), "namespace", "assisted-installer")
		var exitErr *executor.ExitError
		if !errors.As(err, &exitErr) || !strings.HasPrefix(err.Error(), "delete namespace/assisted-installer: ") {
			t.Fatalf("err = %v; want a wrapped *executor.ExitError", err)
		}
	})
}
