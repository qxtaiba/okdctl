package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/qxtaiba/okdctl/internal/errtypes"
	"github.com/qxtaiba/okdctl/internal/executor"
	"github.com/qxtaiba/okdctl/internal/model"
	"github.com/qxtaiba/okdctl/internal/workspace"
)

type fakeRendezvous struct {
	mu          sync.Mutex
	hosts       []rendezvousHost
	reads       int
	bumpPercent bool
	fail500     int
	appendAt    int // read number after which appendHost joins the list
	appendHost  rendezvousHost
}

func (f *fakeRendezvous) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	if f.reads <= f.fail500 {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if f.appendAt > 0 && f.reads == f.appendAt {
		f.hosts = append(f.hosts, f.appendHost)
	}
	if f.bumpPercent && len(f.hosts) > 0 {
		f.hosts[0].Progress.InstallationPercentage = f.reads
	}
	_ = json.NewEncoder(w).Encode([]rendezvousCluster{{ID: "c1", Status: "installing", Hosts: f.hosts}})
}

func installingHost(stage string, bootstrap bool) rendezvousHost {
	return namedHost("okd-master-0", stage, bootstrap)
}

func namedHost(name, stage string, bootstrap bool) rendezvousHost {
	h := rendezvousHost{RequestedHostname: name, Status: "installing-in-progress", StatusInfo: stage, Bootstrap: bootstrap}
	h.Progress.CurrentStage = stage
	h.Progress.InstallationPercentage = 50
	return h
}

type superviseHarness struct {
	deps   *SuperviseDeps
	rv     *fakeRendezvous
	offset atomic.Int64
	resets atomic.Int32
	csrs   atomic.Int32
	mu     sync.Mutex
	lines  []string
	onLine func(string)
}

// newSuperviseHarness writes an openshift-install shim that plays one line of
// the control script per attempt and echoes "attempt N: <argv>" first.
func newSuperviseHarness(t *testing.T, control ...string) *superviseHarness {
	t.Helper()
	root := newClusterRoot(t)
	dir := t.TempDir()
	ctl := filepath.Join(dir, "control")
	if err := os.WriteFile(ctl, []byte(strings.Join(control, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	body := `#!/bin/sh
n=$(cat "` + ctl + `.n" 2>/dev/null || echo 0); n=$((n+1)); echo "$n" > "` + ctl + `.n"
echo "attempt $n: $*"
case "$(sed -n "${n}p" "` + ctl + `")" in
  "exit 0") echo "level=info msg=Install complete!" >&2; exit 0 ;;
  timeout) sleep 0.3; echo "level=error msg=bootstrap process timed out" >&2; exit 5 ;;
  fail) echo "level=error msg=cluster installation was cancelled" >&2; exit 5 ;;
  linger) sleep 0.3; exit 0 ;;
  sleep) exec sleep 60 ;;
  *) echo "no script for attempt $n" >&2; exit 99 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "openshift-install"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	h := &superviseHarness{rv: &fakeRendezvous{}}
	srv := httptest.NewServer(h.rv)
	t.Cleanup(srv.Close)
	base := time.Now()
	h.deps = &SuperviseDeps{
		Root:       root,
		Tools:      &Tools{Dir: dir, Ex: executor.New()},
		Rendezvous: &Rendezvous{BaseURL: srv.URL, HTTP: srv.Client()},
		Inv:        &model.Inventory{Nodes: []model.NodeSpec{{Name: "okd-master-0"}, {Name: "okd-master-1"}}},
		Reset:      func(context.Context, string) error { h.resets.Add(1); return nil },
		Poll:       20 * time.Millisecond,
		Now:        func() time.Time { return base.Add(time.Duration(h.offset.Load())) },
	}
	h.deps.Progress = func(line string) {
		h.mu.Lock()
		h.lines = append(h.lines, line)
		h.mu.Unlock()
		if h.onLine != nil {
			h.onLine(line)
		}
	}
	return h
}

func (h *superviseHarness) count(prefix string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, l := range h.lines {
		if strings.HasPrefix(l, prefix) {
			n++
		}
	}
	return n
}

func (h *superviseHarness) has(line string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, l := range h.lines {
		if l == line {
			return true
		}
	}
	return false
}

// jumpOnFirstHostLine moves the clock forward once the first host status line
// has been reported, so the stage timer started before the jump.
func (h *superviseHarness) jumpOnFirstHostLine(d time.Duration) {
	var once sync.Once
	h.onLine = func(line string) {
		if strings.HasPrefix(line, "host ") {
			once.Do(func() { h.offset.Store(int64(d)) })
		}
	}
}

func TestSupervise_Completes(t *testing.T) {
	h := newSuperviseHarness(t, "exit 0")
	if err := Supervise(context.Background(), h.deps, PhaseBootstrap); err != nil {
		t.Fatalf("Supervise: %v", err)
	}
	argv := "attempt 1: agent wait-for bootstrap-complete --dir " + workspace.ClusterDir(h.deps.Root) + " --log-level info"
	for _, want := range []string{argv, "level=info msg=Install complete!"} {
		if !h.has(want) {
			t.Errorf("progress = %q; want it to contain %q", h.lines, want)
		}
	}
}

func TestSupervise_RerunsWaitForOnProgress(t *testing.T) {
	h := newSuperviseHarness(t, "timeout", "timeout", "exit 0")
	h.rv.hosts = []rendezvousHost{installingHost("Installing", false)}
	h.rv.bumpPercent = true
	if err := Supervise(context.Background(), h.deps, PhaseBootstrap); err != nil {
		t.Fatalf("Supervise: %v", err)
	}
	if got := h.count("attempt "); got != 3 {
		t.Errorf("attempts = %d; want 3\n%s", got, strings.Join(h.lines, "\n"))
	}
	if got := h.count("host okd-master-0: installing-in-progress Installing "); got < 2 {
		t.Errorf("host lines = %d; want one per percent change\n%s", got, strings.Join(h.lines, "\n"))
	}
}

func TestSupervise_RerunsWaitForWhenAHostAppears(t *testing.T) {
	h := newSuperviseHarness(t, "timeout", "exit 0")
	h.rv.hosts = []rendezvousHost{installingHost("Installing", false)}
	h.rv.appendAt = 3
	h.rv.appendHost = namedHost("okd-master-1", "Starting installation", false)
	if err := Supervise(context.Background(), h.deps, PhaseBootstrap); err != nil {
		t.Fatalf("Supervise: %v", err)
	}
	if got := h.count("attempt "); got != 2 {
		t.Errorf("attempts = %d; want 2\n%s", got, strings.Join(h.lines, "\n"))
	}
	if !h.has("host okd-master-1: installing-in-progress Starting installation 50% Starting installation") {
		t.Errorf("progress = %q; want the new host's line", h.lines)
	}
}

func TestSupervise_FailsWithoutProgress(t *testing.T) {
	cases := map[string]struct{ script, msg string }{
		"timeout": {"timeout", "wait-for bootstrap-complete failed (exit 5): level=error msg=bootstrap process timed out"},
		"fail":    {"fail", "wait-for bootstrap-complete failed (exit 5): level=error msg=cluster installation was cancelled"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := newSuperviseHarness(t, tc.script, "exit 0")
			h.rv.hosts = []rendezvousHost{installingHost("Installing", false)}
			err := Supervise(context.Background(), h.deps, PhaseBootstrap)
			var cerr *errtypes.ClusterError
			if !errors.As(err, &cerr) || cerr.Msg != tc.msg {
				t.Fatalf("err = %#v; want ClusterError{Msg: %q}", err, tc.msg)
			}
			var exitErr *executor.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode != 5 {
				t.Errorf("err = %v; want it to wrap an ExitError with code 5", err)
			}
			if got := h.count("attempt "); got != 1 {
				t.Errorf("attempts = %d; want 1", got)
			}
		})
	}
}

func TestSupervise_ResetsStalledHostOnce(t *testing.T) {
	h := newSuperviseHarness(t, "linger")
	h.rv.hosts = []rendezvousHost{installingHost("Rebooting", false)}
	h.jumpOnFirstHostLine(46 * time.Minute)
	if err := Supervise(context.Background(), h.deps, PhaseBootstrap); err != nil {
		t.Fatalf("Supervise: %v", err)
	}
	if h.rv.reads < 5 {
		t.Fatalf("reads = %d; the poll loop did not tick enough to prove once", h.rv.reads)
	}
	if got := h.resets.Load(); got != 1 {
		t.Errorf("resets = %d; want 1", got)
	}
	if want := "host okd-master-0: stalled in Rebooting; reset once"; h.count(want) != 1 {
		t.Errorf("progress = %q; want exactly one %q", h.lines, want)
	}
}

func TestSupervise_NeverResetsRendezvousDuringBootstrap(t *testing.T) {
	for phase, want := range map[Phase]int32{PhaseBootstrap: 0, PhaseInstall: 1} {
		t.Run(string(phase), func(t *testing.T) {
			h := newSuperviseHarness(t, "linger")
			h.rv.hosts = []rendezvousHost{installingHost("Rebooting", true)}
			h.jumpOnFirstHostLine(46 * time.Minute)
			if err := Supervise(context.Background(), h.deps, phase); err != nil {
				t.Fatalf("Supervise: %v", err)
			}
			if got := h.resets.Load(); got != want {
				t.Errorf("resets = %d; want %d", got, want)
			}
		})
	}
}

func TestSupervise_CallsApproveCSRs(t *testing.T) {
	h := newSuperviseHarness(t, "linger")
	h.deps.ApproveCSRs = func(context.Context) error { h.csrs.Add(1); return nil }
	if err := Supervise(context.Background(), h.deps, PhaseInstall); err != nil {
		t.Fatalf("Supervise: %v", err)
	}
	if h.csrs.Load() < 2 {
		t.Errorf("ApproveCSRs calls = %d; want one per tick", h.csrs.Load())
	}
}

func TestSupervise_ReportsReadFailureOnce(t *testing.T) {
	h := newSuperviseHarness(t, "linger")
	h.rv.hosts = []rendezvousHost{installingHost("Installing", false)}
	h.rv.fail500 = 4
	if err := Supervise(context.Background(), h.deps, PhaseBootstrap); err != nil {
		t.Fatalf("Supervise: %v", err)
	}
	if got := h.count("rendezvous: GET /clusters: status 500"); got != 1 {
		t.Errorf("read failure lines = %d; want 1\n%s", got, strings.Join(h.lines, "\n"))
	}
	if !h.has("host okd-master-0: installing-in-progress Installing 50% Installing") {
		t.Errorf("progress = %q; want the host line once the read recovered", h.lines)
	}
}

func TestSupervise_CancelStopsChild(t *testing.T) {
	h := newSuperviseHarness(t, "sleep")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.onLine = func(line string) {
		if strings.HasPrefix(line, "attempt 1:") {
			cancel()
		}
	}
	start := time.Now()
	err := Supervise(ctx, h.deps, PhaseBootstrap)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v; want context.Canceled", err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("Supervise took %v after cancel; want under 2s", took)
	}
}
