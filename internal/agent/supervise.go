package agent

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/qxtaiba/okdctl/internal/errtypes"
	"github.com/qxtaiba/okdctl/internal/executor"
	"github.com/qxtaiba/okdctl/internal/logutil"
	"github.com/qxtaiba/okdctl/internal/model"
	"github.com/qxtaiba/okdctl/internal/workspace"
)

// Phase is a wait-for target of openshift-install agent.
type Phase string

// The two wait-for targets, in install order.
const (
	PhaseBootstrap Phase = "bootstrap-complete"
	PhaseInstall   Phase = "install-complete"
)

const (
	maxAttempts    = 3
	defaultPoll    = 10 * time.Second
	timedOutMarker = "bootstrap process timed out"
)

// SuperviseDeps is what Supervise needs from the engine; Reset and ApproveCSRs
// are callbacks so the driver and the cluster client stay out of this package.
type SuperviseDeps struct {
	Root       string
	Tools      *Tools
	Rendezvous *Rendezvous
	Inv        *model.Inventory

	Reset       func(ctx context.Context, name string) error
	ApproveCSRs func(ctx context.Context) error // nil until the kubeconfig exists
	Progress    func(string)
	Poll        time.Duration // 10s when zero
	Now         func() time.Time
}

type hostTrack struct {
	last       HostStatus
	stageSince time.Time
	reset      bool
}

type supervisor struct {
	d     *SuperviseDeps
	phase Phase
	mu    sync.Mutex // Progress is reached from the child's line callback and the poll loop
	hosts map[string]*hostTrack

	readErr, csrErr string // last reported failure; repeats stay silent until it changes or clears
	baselined       bool   // the first successful read only seeds hosts; later arrivals are progress
	changed         bool   // a host joined or moved Stage or Percent during this attempt
}

// Supervise runs openshift-install agent wait-for phase up to three times,
// polling the rendezvous host between the child's lines to reset a stalled
// node once, and returns ctx's error when ctx ends first.
func Supervise(ctx context.Context, d *SuperviseDeps, phase Phase) error {
	s := &supervisor{d: d, phase: phase, hosts: map[string]*hostTrack{}}
	for attempt := 1; ; attempt++ {
		s.changed = false
		res, err := s.runAttempt(ctx)
		if err != nil {
			return err
		}
		if res.ExitCode == 0 {
			return nil
		}
		if attempt < maxAttempts && s.changed && res.ExitCode == 5 && strings.Contains(res.Stderr, timedOutMarker) {
			s.progress(fmt.Sprintf("wait-for %s timed out while hosts progressed; attempt %d of %d", phase, attempt+1, maxAttempts))
			continue
		}
		return &errtypes.ClusterError{
			Msg: fmt.Sprintf("wait-for %s failed (exit %d): %s", phase, res.ExitCode, lastLine(res.Stderr)),
			Err: &executor.ExitError{Command: installer, ExitCode: res.ExitCode, Stderr: res.Stderr},
		}
	}
}

type waitResult struct {
	res *executor.Result
	err error
}

func (s *supervisor) runAttempt(ctx context.Context) (*executor.Result, error) {
	proc, err := s.d.Tools.Ex.Start(ctx, func(l executor.Line) { s.progress(l.Text) }, s.d.Tools.Path(installer),
		"agent", "wait-for", string(s.phase), "--dir", workspace.ClusterDir(s.d.Root), "--log-level", "info")
	if err != nil {
		return nil, fmt.Errorf("start wait-for %s: %w", s.phase, err)
	}
	// The goroutine ends with the child, which ctx terminates through the
	// executor's SIGTERM-then-SIGKILL cancel.
	done := make(chan waitResult, 1)
	go func() {
		res, err := proc.Wait()
		done <- waitResult{res, err}
	}()
	ticker := time.NewTicker(s.poll())
	defer ticker.Stop()
	for {
		select {
		case w := <-done:
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if w.err != nil {
				return nil, fmt.Errorf("wait-for %s: %w", s.phase, w.err)
			}
			return w.res, nil
		case <-ticker.C:
			s.tick(ctx)
		}
	}
}

func (s *supervisor) tick(ctx context.Context) {
	if s.d.ApproveCSRs != nil {
		s.reportOnce(ctx, &s.csrErr, "approve csrs: ", s.d.ApproveCSRs(ctx))
	}
	cs, err := s.d.Rendezvous.Cluster(ctx)
	s.reportOnce(ctx, &s.readErr, "", err)
	if err != nil {
		return
	}
	now := s.now()
	for i := range cs.Hosts {
		s.observe(ctx, &cs.Hosts[i], now)
	}
	s.baselined = true
}

// reportOnce emits prefix+err once per distinct message and re-arms on nil;
// a failure caused by ctx ending is not reported.
func (s *supervisor) reportOnce(ctx context.Context, last *string, prefix string, err error) {
	// Not a logutil.DedupWarner: the sink is progress, not slog.
	if err == nil {
		*last = ""
		return
	}
	if ctx.Err() != nil {
		return
	}
	if msg := prefix + err.Error(); msg != *last {
		*last = msg
		s.progress(msg)
	}
}

func (s *supervisor) observe(ctx context.Context, h *HostStatus, now time.Time) {
	t, seen := s.hosts[h.Name]
	if !seen {
		t = &hostTrack{stageSince: now}
		s.hosts[h.Name] = t
	}
	moved := s.baselined
	if seen {
		moved = t.last.Stage != h.Stage || t.last.Percent != h.Percent
	}
	if moved {
		s.changed = true
	}
	if t.last.Stage != h.Stage {
		t.stageSince = now
	}
	if !seen || moved || t.last.Status != h.Status || t.last.StatusInfo != h.StatusInfo {
		s.progress(fmt.Sprintf("host %s: %s %s %d%% %s", h.Name, h.Status, h.Stage, h.Percent, h.StatusInfo))
	}
	t.last = *h
	if !t.reset && stalled(h, t.stageSince, now) {
		s.resetHost(ctx, h, t)
	}
}

// resetHost resets a stalled host at most once, never the rendezvous host
// while bootstrap still runs on it, and only a host the inventory names.
func (s *supervisor) resetHost(ctx context.Context, h *HostStatus, t *hostTrack) {
	if h.Bootstrap && s.phase == PhaseBootstrap {
		return
	}
	if _, ok := s.d.Inv.ByName(h.Name); !ok {
		return
	}
	t.reset = true
	if err := s.d.Reset(ctx, h.Name); err != nil {
		s.progress(fmt.Sprintf("host %s: stalled in %s; reset failed: %v", h.Name, h.Stage, err))
		return
	}
	s.progress(fmt.Sprintf("host %s: stalled in %s; reset once", h.Name, h.Stage))
}

func (s *supervisor) progress(line string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.d.Progress(line)
}

func (s *supervisor) poll() time.Duration {
	if s.d.Poll > 0 {
		return s.d.Poll
	}
	return defaultPoll
}

func (s *supervisor) now() time.Time {
	if s.d.Now != nil {
		return s.d.Now()
	}
	return time.Now()
}

// lastLine returns the final stderr line, scrubbed like ExitError does.
func lastLine(stderr string) string {
	stderr = strings.TrimSpace(stderr)
	if i := strings.LastIndexByte(stderr, '\n'); i >= 0 {
		stderr = strings.TrimSpace(stderr[i+1:])
	}
	if stderr == "" {
		return "no output"
	}
	return fmt.Sprint(logutil.RedactableStderr(stderr).Redacted())
}
