package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/qxtaiba/okdctl/internal/config"
	"github.com/qxtaiba/okdctl/internal/credentials"
	"github.com/qxtaiba/okdctl/internal/engine"
	"github.com/qxtaiba/okdctl/internal/errtypes"
	"github.com/qxtaiba/okdctl/internal/model"
	"github.com/qxtaiba/okdctl/internal/proxmox"
	"github.com/qxtaiba/okdctl/internal/runlock"
	"github.com/qxtaiba/okdctl/internal/tui"
	"github.com/qxtaiba/okdctl/internal/workspace"
)

var upColumns = []string{"NODE", "ROLE", "VMID", "MAC", "ADDRESS", "HOST", "CPU", "MEMORY"}

var upResultFixture = engine.Result{
	KubeconfigPath: "/ws/cluster/auth/kubeconfig",
	PasswordPath:   "/ws/cluster/auth/kubeadmin-password",
	DNSRecords: []string{
		"api.minimal.k8s.local      A 192.168.1.158",
		"api-int.minimal.k8s.local  A 192.168.1.158",
		"*.apps.minimal.k8s.local   A 192.168.1.159",
	},
}

type upHarness struct {
	errOut bytes.Buffer
	deps   *engine.Deps
}

func newUpHarness(t *testing.T) *upHarness {
	t.Helper()
	resetLoggingState(t)
	tui.SetColorProfileFor(&bytes.Buffer{})
	t.Chdir(t.TempDir())
	if err := config.NewLoader().Save(config.MinimalConfig(), "okdctl.yaml"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PROXMOX_VE_API_TOKEN", doctorToken)
	origUp, origPlan, origOpen := runUp, runUpPlan, openDriver
	prevQuiet, prevVerbose, prevNoColor, prevNoMotion := logQuiet, logVerbose, noColor, noMotion
	openDriver = func(*credentials.ProxmoxCredentials) (proxmox.Driver, error) { return nil, nil }
	t.Cleanup(func() {
		runUp, runUpPlan, openDriver = origUp, origPlan, origOpen
		rootCmd.SetOut(nil)
		rootCmd.SetErr(nil)
		rootCmd.SetArgs(nil)
		cfgFile = "okdctl.yaml"
		upDryRun = false
		// up --quiet runs configureLogging and the bookends for real; undo
		// what resetLoggingState does not cover so later tests see defaults.
		logQuiet, logVerbose, noColor, noMotion = prevQuiet, prevVerbose, prevNoColor, prevNoMotion
		loggingConfigured, startLogged, startBookendMutates = false, false, false
		runLogSink = nil
		tui.SetColorProfileFor(&bytes.Buffer{})
	})
	h := &upHarness{}
	runUp = func(_ context.Context, d *engine.Deps) (*engine.Result, error) {
		h.deps = d
		return &upResultFixture, nil
	}
	runUpPlan = func(_ context.Context, d *engine.Deps) (engine.Plan, error) {
		h.deps = d
		return upPlan(t, nil), nil
	}
	return h
}

func upPlan(t *testing.T, findings []proxmox.Finding) engine.Plan {
	t.Helper()
	inv, err := model.Build(config.MinimalConfig(), model.PreviewInfraID)
	if err != nil {
		t.Fatal(err)
	}
	return engine.Plan{Inventory: inv, Findings: findings, Steps: []string{"preflight", "write-record", "hand-over"}}
}

func (h *upHarness) run(t *testing.T, args ...string) (string, error) {
	t.Helper()
	h.errOut.Reset()
	var out bytes.Buffer
	rootCmd.SetOut(&out)
	rootCmd.SetErr(&h.errOut)
	rootCmd.SetArgs(append([]string{"up", "--config", "okdctl.yaml", "--quiet"}, args...))
	err := rootCmd.Execute()
	return out.String(), err
}

func (h *upHarness) assertDeps(t *testing.T) {
	t.Helper()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if h.deps == nil {
		t.Fatal("engine seam not reached")
	}
	if h.deps.Root != cwd || h.deps.Cfg == nil || h.deps.Cfg.Cluster.Name != "minimal" {
		t.Fatalf("deps root=%q cfg=%+v, want the workspace holding okdctl.yaml and its config", h.deps.Root, h.deps.Cfg)
	}
	if h.deps.Reporter == nil || h.deps.Probe == nil {
		t.Fatalf("deps missing the reporter or probe: %+v", h.deps)
	}
}

func TestUpDryRun(t *testing.T) {
	t.Run("prints the node table and the steps and passes", func(t *testing.T) {
		h := newUpHarness(t)
		out, err := h.run(t, "--dry-run")
		if err != nil {
			t.Fatalf("err = %v, want nil", err)
		}
		h.assertDeps(t)
		lines := strings.Split(strings.TrimSpace(out), "\n")
		if got := strings.Fields(lines[0]); !reflect.DeepEqual(got, upColumns) {
			t.Fatalf("header = %v, want %v", got, upColumns)
		}
		for _, want := range []string{"minimal-master0", "master", "6012", "192.168.1.150", "pve", "16384", "STEPS", "preflight", "write-record", "hand-over", doctorPassed} {
			if !strings.Contains(out, want) {
				t.Errorf("stdout missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("failing finding is a config error after the table", func(t *testing.T) {
		h := newUpHarness(t)
		runUpPlan = func(context.Context, *engine.Deps) (engine.Plan, error) {
			return upPlan(t, doctorFixture[:1]), nil
		}
		out, err := h.run(t, "--dry-run")
		var configErr *errtypes.ConfigError
		if !errors.As(err, &configErr) || exitCodeFor(err) != 2 || !strings.Contains(err.Error(), "preflight: 1 failing check") {
			t.Fatalf("err = %T %v (exit %d), want *errtypes.ConfigError naming the failing check and exiting 2", err, err, exitCodeFor(err))
		}
		for _, want := range []string{"NODE", "STEPS", "proxmox 7.4 unsupported"} {
			if !strings.Contains(out, want) {
				t.Errorf("stdout missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("plan error passes through typed", func(t *testing.T) {
		h := newUpHarness(t)
		runUpPlan = func(context.Context, *engine.Deps) (engine.Plan, error) {
			return engine.Plan{}, &errtypes.NetworkError{Msg: "preflight: dial tcp: connection refused"}
		}
		out, err := h.run(t, "--dry-run")
		if exitCodeFor(err) != 3 || out != "" {
			t.Fatalf("err = %v (exit %d) stdout = %q, want exit 3 and nothing printed", err, exitCodeFor(err), out)
		}
	})
}

func TestUp(t *testing.T) {
	t.Run("prints the result and holds the lock", func(t *testing.T) {
		h := newUpHarness(t)
		var lockErr error
		runUp = func(_ context.Context, d *engine.Deps) (*engine.Result, error) {
			h.deps = d
			var l *runlock.Lock
			if l, lockErr = runlock.Acquire(d.Root, "probe"); lockErr == nil {
				l.Release()
			}
			return &upResultFixture, nil
		}
		out, err := h.run(t)
		if err != nil {
			t.Fatalf("err = %v, want nil", err)
		}
		h.assertDeps(t)
		want := "kubeconfig: /ws/cluster/auth/kubeconfig\n" +
			"kubeadmin password: /ws/cluster/auth/kubeadmin-password\n" +
			"dns records to keep:\n" +
			"  api.minimal.k8s.local      A 192.168.1.158\n" +
			"  api-int.minimal.k8s.local  A 192.168.1.158\n" +
			"  *.apps.minimal.k8s.local   A 192.168.1.159\n"
		if out != want {
			t.Fatalf("stdout = %q\nwant %q", out, want)
		}
		if lockErr == nil {
			t.Fatal("a second lock acquire succeeded while up ran")
		}
		if _, err := os.Stat(workspace.LogPath(h.deps.Root)); err != nil {
			t.Fatalf("okdctl.log not written under the workspace: %v", err)
		}
	})

	t.Run("engine error passes through typed", func(t *testing.T) {
		h := newUpHarness(t)
		runUp = func(context.Context, *engine.Deps) (*engine.Result, error) {
			return nil, &errtypes.ClusterError{Msg: "step supervise-install failed: installer exited 1"}
		}
		out, err := h.run(t)
		var ce *errtypes.ClusterError
		if !errors.As(err, &ce) || exitCodeFor(err) != 4 || out != "" {
			t.Fatalf("err = %T %v stdout = %q, want *errtypes.ClusterError exiting 4 and nothing printed", err, err, out)
		}
	})

	t.Run("missing token stops before the engine", func(t *testing.T) {
		h := newUpHarness(t)
		t.Setenv("PROXMOX_VE_API_TOKEN", "")
		_, err := h.run(t)
		var ae *errtypes.AuthError
		if !errors.As(err, &ae) || h.deps != nil {
			t.Fatalf("err = %T %v deps = %v, want *errtypes.AuthError and no engine call", err, err, h.deps)
		}
	})

	t.Run("invalid config stops before the engine", func(t *testing.T) {
		h := newUpHarness(t)
		if err := os.WriteFile("okdctl.yaml", []byte("schemaVersion: v3\ncluster:\n  name: Bad_Name\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := h.run(t)
		var ce *errtypes.ConfigError
		if !errors.As(err, &ce) || h.deps != nil || !strings.Contains(h.errOut.String(), "cluster.name") {
			t.Fatalf("err = %T %v deps = %v stderr = %q, want a config error, the findings and no engine call", err, err, h.deps, h.errOut.String())
		}
	})
}

func TestUpIsADefaultLogSinkCommand(t *testing.T) {
	if !wantsDefaultLogSink(upCmd) {
		t.Fatal("up does not tee to okdctl.log by default")
	}
}
