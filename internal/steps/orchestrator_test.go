package steps_test

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/qxtaiba/okdctl/internal/errtypes"
	"github.com/qxtaiba/okdctl/internal/steps"
)

func buildOrchestrator(defs []steps.StepDef) *steps.Orchestrator {
	return steps.NewOrchestrator(nil, steps.BuildSteps(defs)...)
}

func TestOrchestratorRun_FatalStepStopsRun(t *testing.T) {
	t.Parallel()
	var ran []string
	defs := []steps.StepDef{
		{
			ID: "a", Name: "a",
			Exec: func(context.Context, steps.Progress) error { ran = append(ran, "a"); return nil },
		},
		{
			ID: "b", Name: "b",
			Exec: func(context.Context, steps.Progress) error { ran = append(ran, "b"); return errors.New("boom") },
		},
		{
			ID: "c", Name: "c",
			Exec: func(context.Context, steps.Progress) error { ran = append(ran, "c"); return nil },
		},
	}
	o := buildOrchestrator(defs)
	if err := o.Run(context.Background()); err == nil {
		t.Fatal("expected error from fatal step")
	}
	if want := []string{"a", "b"}; !slices.Equal(ran, want) {
		t.Fatalf("ran = %v, want %v (step c must not run after fatal failure)", ran, want)
	}
	results := o.Results()
	if len(results) != 2 {
		t.Fatalf("len(results) = %d, want 2", len(results))
	}
	if results[1].Success {
		t.Error("step b result.Success = true, want false")
	}
}

func TestOrchestratorRun_NonFatalStepContinues(t *testing.T) {
	t.Parallel()
	var ran []string
	defs := []steps.StepDef{
		{
			ID: "a", Name: "a", NonFatal: true,
			Exec: func(context.Context, steps.Progress) error { ran = append(ran, "a"); return errors.New("warn") },
		},
		{
			ID: "b", Name: "b",
			Exec: func(context.Context, steps.Progress) error { ran = append(ran, "b"); return nil },
		},
	}
	o := buildOrchestrator(defs)
	if err := o.Run(context.Background()); err != nil {
		t.Fatalf("Run() = %v, want nil (non-fatal step must not stop run)", err)
	}
	if want := []string{"a", "b"}; !slices.Equal(ran, want) {
		t.Fatalf("ran = %v, want %v", ran, want)
	}
}

func TestOrchestratorRun_SkipWhen(t *testing.T) {
	t.Parallel()
	var ran bool
	defs := []steps.StepDef{
		{
			ID: "a", Name: "a",
			SkipWhen: func() bool { return true }, SkipReason: "not needed",
			Exec: func(context.Context, steps.Progress) error { ran = true; return nil },
		},
	}
	o := buildOrchestrator(defs)
	if err := o.Run(context.Background()); err != nil {
		t.Fatalf("Run() = %v, want nil", err)
	}
	if ran {
		t.Error("step executed despite SkipWhen returning true")
	}
	results := o.Results()
	if len(results) != 1 || !results[0].Skipped || results[0].SkipReason != "not needed" {
		t.Fatalf("results = %+v, want single skipped result with reason %q", results, "not needed")
	}
}

func TestOrchestratorRun_SkipReasonFuncResolvesFiredCause(t *testing.T) {
	t.Parallel()
	reason := "unresolved"
	defs := []steps.StepDef{
		{
			ID: "a", Name: "a",
			SkipWhen:       func() bool { reason = "cause that fired"; return true },
			SkipReason:     "static or-list",
			SkipReasonFunc: func() string { return reason },
			Exec:           func(context.Context, steps.Progress) error { return nil },
		},
	}
	o := buildOrchestrator(defs)
	if err := o.Run(context.Background()); err != nil {
		t.Fatalf("Run() = %v, want nil", err)
	}
	results := o.Results()
	if len(results) != 1 || !results[0].Skipped {
		t.Fatalf("results = %+v, want single skipped result", results)
	}
	if results[0].SkipReason != "cause that fired" {
		t.Errorf("SkipReason = %q, want the resolved cause, not the static string", results[0].SkipReason)
	}
}

func TestOrchestratorRun_AlreadyDoneSkipsExecute(t *testing.T) {
	t.Parallel()
	var ran bool
	defs := []steps.StepDef{
		{
			ID: "a", Name: "a",
			AlreadyDone: func(_ context.Context) (bool, error) { return true, nil },
			Exec:        func(context.Context, steps.Progress) error { ran = true; return nil },
		},
	}
	o := buildOrchestrator(defs)
	if err := o.Run(context.Background()); err != nil {
		t.Fatalf("Run() = %v, want nil", err)
	}
	if ran {
		t.Error("step executed despite AlreadyDone returning true")
	}
	results := o.Results()
	if len(results) != 1 || !results[0].Skipped || results[0].SkipReason != "already done" {
		t.Fatalf("results = %+v, want single skipped result with reason %q", results, "already done")
	}
}

func TestOrchestratorRun_AlreadyDoneErrorProceedsToExecute(t *testing.T) {
	t.Parallel()
	var ran bool
	defs := []steps.StepDef{
		{
			ID: "a", Name: "a",
			AlreadyDone: func(_ context.Context) (bool, error) { return false, errors.New("probe failed") },
			Exec:        func(context.Context, steps.Progress) error { ran = true; return nil },
		},
	}
	o := buildOrchestrator(defs)
	if err := o.Run(context.Background()); err != nil {
		t.Fatalf("Run() = %v, want nil", err)
	}
	if !ran {
		t.Error("step did not execute after AlreadyDone returned an error")
	}
}

func TestOrchestratorRun_ClassifiesByErrorChain(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		err  error
		want errtypes.Kind
	}{
		{"transport failure is network", &url.Error{Op: "Get", URL: "https://pve:8006", Err: errors.New("connection refused")}, errtypes.KindNetwork},
		{"anything else is cluster", errors.New("task UPID:pve:1 failed: unable to start"), errtypes.KindCluster},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			o := buildOrchestrator([]steps.StepDef{{
				ID: "create-vms", Name: "create VMs",
				Exec: func(context.Context, steps.Progress) error { return tc.err },
			}})
			err := o.Run(context.Background())
			d, ok := errtypes.Describe(err)
			if !ok || d.Kind != tc.want {
				t.Fatalf("Describe(%v) = %+v ok=%v, want kind %v", err, d, ok, tc.want)
			}
			if !strings.HasPrefix(d.Message, "step create-vms failed: ") {
				t.Errorf("Message = %q, want the step id named", d.Message)
			}
			if res := o.Results(); !errors.Is(err, tc.err) || len(res) != 1 || !errors.Is(res[0].Error, tc.err) {
				t.Errorf("chain broken: Run err %v, results %+v", err, res)
			}
		})
	}
}

func TestOrchestratorRun_ScrubsCredentialInClassifiedMsg(t *testing.T) {
	t.Parallel()
	root := errors.New("provider auth failed: password=hunter2")
	defs := []steps.StepDef{
		{
			ID: "a", Name: "a",
			Exec: func(context.Context, steps.Progress) error { return root },
		},
	}
	o := buildOrchestrator(defs)
	err := o.Run(context.Background())

	var ce *errtypes.ClusterError
	if !errors.As(err, &ce) {
		t.Fatalf("Run() err = %T, want *errtypes.ClusterError", err)
	}
	if strings.Contains(ce.Msg, "hunter2") {
		t.Errorf("Msg leaked credential past RedactHandler: %q", ce.Msg)
	}
	if !strings.Contains(ce.Msg, "step a failed") {
		t.Errorf("Msg = %q; want it to keep the laundered root cause", ce.Msg)
	}
	if !errors.Is(err, root) {
		t.Error("Err chain broken; errors.Is must still reach the root cause")
	}
}

func TestOrchestratorRun_PreservesErrorIdentity(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		err  error
	}{
		{"typed errtypes error", &errtypes.ConfigError{Msg: "bad config"}},
		{"context cancellation", context.Canceled},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			o := buildOrchestrator([]steps.StepDef{
				{
					ID: "a", Name: "a",
					Exec: func(context.Context, steps.Progress) error { return tc.err },
				},
			})
			if err := o.Run(context.Background()); !errors.Is(err, tc.err) {
				t.Fatalf("Run() err = %v, want %v preserved unwrapped", err, tc.err)
			}
		})
	}
}

func TestOrchestratorRun_CtxDoneBeforeStepStopsRun(t *testing.T) {
	t.Parallel()
	var ran bool
	defs := []steps.StepDef{
		{
			ID: "a", Name: "a",
			Exec: func(context.Context, steps.Progress) error { ran = true; return nil },
		},
	}
	o := buildOrchestrator(defs)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := o.Run(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() err = %v, want context.Canceled", err)
	}
	if ran {
		t.Error("step executed despite pre-cancelled context")
	}
}

func TestOrchestratorRun_ExecProgressReachesReporter(t *testing.T) {
	t.Parallel()
	rep := &recordingReporter{}
	o := steps.NewOrchestrator(rep, steps.BuildSteps([]steps.StepDef{{
		ID: "a", Name: "build iso",
		Exec: func(_ context.Context, progress steps.Progress) error {
			done := make(chan struct{})
			go func() { defer close(done); progress("two") }()
			progress("one")
			<-done
			return nil
		},
	}})...)
	if err := o.Run(context.Background()); err != nil {
		t.Fatalf("Run() = %v, want nil", err)
	}
	started := slices.Index(rep.events, "started a build iso")
	if started < 0 {
		t.Fatalf("events = %v, want StepStarted for a", rep.events)
	}
	for _, line := range []string{"progress a one", "progress a two"} {
		if i := slices.Index(rep.events, line); i < started {
			t.Errorf("events = %v, want %q after StepStarted", rep.events, line)
		}
	}
}
