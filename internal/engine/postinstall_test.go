package engine

import (
	"context"
	"strings"
	"testing"
	"time"
)

const (
	wantOperatorHubPatch = `{"spec":{"sources":[{"name":"redhat-operators","disabled":true},` +
		`{"name":"certified-operators","disabled":true},{"name":"redhat-marketplace","disabled":true}]}}`
	progressingCO = `{"metadata":{"name":"baremetal"},"status":{"conditions":[` +
		`{"type":"Available","status":"True"},{"type":"Progressing","status":"True"},{"type":"Degraded","status":"False"}]}}`
	notReadyNodes = `{"items":[{"metadata":{"name":"minimal-master2"},"status":{"conditions":[{"type":"Ready","status":"False"}]}}]}`
)

func (h *harness) state(t *testing.T) (st *upState, lines *[]string) {
	t.Helper()
	st, err := newUpState(context.Background(), h.deps())
	if err != nil {
		t.Fatal(err)
	}
	st.poll = pollTimings{
		settleEvery: 5 * time.Millisecond, settleBudget: 60 * time.Millisecond,
		healthEvery: 5 * time.Millisecond, healthBudget: 60 * time.Millisecond,
	}
	return st, new([]string)
}

func collect(lines *[]string) func(string) {
	return func(l string) { *lines = append(*lines, l) }
}

func TestPostInstall_DisablesCatalogsAndSilencesInsights(t *testing.T) {
	h := newHarness(t)
	st, lines := h.state(t)
	if err := st.postInstall(context.Background(), collect(lines)); err != nil {
		t.Fatalf("postInstall: %v", err)
	}
	argv := h.ocFile(t, "argv")
	wantArgv := []string{
		"delete provisioning provisioning-configuration --ignore-not-found",
		"patch operatorhub cluster --type merge -p " + wantOperatorHubPatch,
		"apply --server-side -f -",
	}
	for _, want := range wantArgv {
		if !strings.Contains(argv, want+"\n") {
			t.Errorf("argv lacks %q:\n%s", want, argv)
		}
	}
	stdin := h.ocFile(t, "stdin")
	for _, want := range []string{"kind: ConfigMap", "name: insights-config", "namespace: openshift-insights", "alerting:\n      disabled: true"} {
		if !strings.Contains(stdin, want) {
			t.Errorf("stdin lacks %q:\n%s", want, stdin)
		}
	}
}

func TestPostInstall_KeepsCatalogsWhenConfigured(t *testing.T) {
	h := newHarness(t)
	h.cfg.Defaults.DisableRedHatCatalogs = false
	st, lines := h.state(t)
	if err := st.postInstall(context.Background(), collect(lines)); err != nil {
		t.Fatalf("postInstall: %v", err)
	}
	if argv := h.ocFile(t, "argv"); strings.Contains(argv, "patch operatorhub") || strings.Contains(argv, "apply") {
		t.Errorf("argv touched the catalogs:\n%s", argv)
	}
}

func TestPostInstall_GivesUpOnBaremetal(t *testing.T) {
	h := newHarness(t)
	h.fixture(t, "clusteroperator", progressingCO)
	st, lines := h.state(t)
	err := st.postInstall(context.Background(), collect(lines))
	if err == nil || !strings.Contains(err.Error(), "clusteroperator baremetal") {
		t.Fatalf("postInstall = %v; want the baremetal budget error", err)
	}
	if argv := h.ocFile(t, "argv"); strings.Contains(argv, "patch operatorhub") {
		t.Errorf("catalogs were patched before baremetal settled:\n%s", argv)
	}
}

func TestPostInstall_NamesWhatIsPending(t *testing.T) {
	h := newHarness(t)
	h.fixture(t, "nodes", notReadyNodes)
	st, lines := h.state(t)
	err := st.postInstall(context.Background(), collect(lines))
	if err == nil || !strings.Contains(err.Error(), "minimal-master2") {
		t.Fatalf("postInstall = %v; want the pending node named", err)
	}
	n := 0
	for _, l := range *lines {
		if l == "nodes not ready: minimal-master2" {
			n++
		}
	}
	if n < 2 {
		t.Errorf("progress = %q; want the pending node on every poll", *lines)
	}
}

func TestPostInstall_ReportsAReadFailureOnce(t *testing.T) {
	h := newHarness(t)
	h.fixture(t, "nodes", "not json")
	st, lines := h.state(t)
	if err := st.postInstall(context.Background(), collect(lines)); err == nil {
		t.Fatal("postInstall succeeded with an unreadable node list")
	}
	n := 0
	for _, l := range *lines {
		if strings.HasPrefix(l, "read cluster health: ") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("progress = %q; want the read failure once", *lines)
	}
}
