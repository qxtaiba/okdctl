package cli

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/qxtaiba/okdctl/internal/cluster"
	"github.com/qxtaiba/okdctl/internal/engine"
	"github.com/qxtaiba/okdctl/internal/errtypes"
	"github.com/qxtaiba/okdctl/internal/proxmox"
)

var statusColumns = []string{"NODE", "ROLE", "SPEC", "PROXMOX", "KUBERNETES"}

func statusFixture(t *testing.T, up bool) *engine.Status {
	t.Helper()
	inv := inventory(t)
	s := &engine.Status{
		Cluster: "minimal", Domain: "k8s.local", InfraID: testInfraID, Release: "4.19.0-okd-scos.1",
		Recorded: true, APIReachable: up,
	}
	for i := range inv.Nodes {
		n := &inv.Nodes[i]
		r := engine.PlanRow{
			Name: n.Name, Role: n.Role, VMID: n.VMID, Spec: n,
			VM: &proxmox.VMSummary{VMRef: proxmox.VMRef{Node: n.Host, VMID: n.VMID}, Name: n.Name, Status: "running"},
		}
		if up {
			r.Node = &cluster.Node{Name: n.Name, Ready: i != 2}
		}
		s.Rows = append(s.Rows, r)
	}
	if up {
		s.ClusterVersion, s.ClusterVersionAvailable = "4.19.0-okd-scos.1", true
		s.UnsettledOperators = []string{"image-registry", "monitoring"}
		s.PendingCSRs = []string{"csr-abc12"}
		s.ImageRegistryRemoved = true
	}
	return s
}

func TestStatus_TextAndJSON(t *testing.T) {
	t.Run("text", func(t *testing.T) {
		h := newCmdHarness(t)
		out, err := h.run(t, "status")
		if err != nil {
			t.Fatalf("err = %v, want nil", err)
		}
		if h.deps == nil {
			t.Fatal("status seam not reached")
		}
		lines := strings.Split(out, "\n")
		want := []string{
			"cluster: minimal (infra " + testInfraID + ") k8s.local release 4.19.0-okd-scos.1",
			"api: reachable",
			"clusterversion: 4.19.0-okd-scos.1 available",
		}
		for i, w := range want {
			if lines[i] != w {
				t.Errorf("line %d = %q, want %q", i, lines[i], w)
			}
		}
		if got := strings.Fields(lines[3]); !reflect.DeepEqual(got, statusColumns) {
			t.Errorf("header = %v, want %v", got, statusColumns)
		}
		assertContains(t, out, "minimal-master0", "master", "Ready", "NotReady",
			"\noperators unsettled: image-registry, monitoring\n",
			"\npending csrs: csr-abc12\n",
			"\ngaps: image registry Removed (no storage); no default StorageClass\n")
	})

	t.Run("text with nothing outstanding", func(t *testing.T) {
		h := newCmdHarness(t)
		runReadStatus = func(context.Context, *engine.Deps) (*engine.Status, error) {
			s := statusFixture(t, true)
			s.UnsettledOperators, s.PendingCSRs = nil, nil
			s.ImageRegistryRemoved, s.DefaultStorageClass = false, "nfs"
			return s, nil
		}
		out, err := h.run(t, "status")
		if err != nil {
			t.Fatalf("err = %v, want nil", err)
		}
		if !strings.HasSuffix(out, "\noperators unsettled: none\npending csrs: none\ngaps: none\n") {
			t.Errorf("stdout = %q, want the three none lines last", out)
		}
	})

	t.Run("json", func(t *testing.T) {
		h := newCmdHarness(t)
		out, err := h.run(t, "status", "-o", "json")
		if err != nil {
			t.Fatalf("err = %v, want nil", err)
		}
		var got struct {
			Cluster      string `json:"cluster"`
			InfraID      string `json:"infra_id"`
			APIReachable bool   `json:"api_reachable"`
			Nodes        []map[string]any
			Unsettled    []string `json:"unsettled_operators"`
			Gap          bool     `json:"image_registry_removed"`
		}
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatalf("stdout is not json: %v\n%s", err, out)
		}
		if got.Cluster != "minimal" || got.InfraID != testInfraID || !got.APIReachable || !got.Gap || len(got.Unsettled) != 2 || len(got.Nodes) != 3 {
			t.Fatalf("json = %+v", got)
		}
		if got.Nodes[0]["name"] != "minimal-master0" || got.Nodes[0]["kubernetes"] != "Ready" || got.Nodes[0]["role"] != "master" {
			t.Fatalf("nodes[0] = %v", got.Nodes[0])
		}
		if !strings.HasPrefix(out, "{\n  \"cluster\"") {
			t.Errorf("stdout is not indented: %q", out[:min(len(out), 40)])
		}
	})

	t.Run("invalid output format is a usage error", func(t *testing.T) {
		h := newCmdHarness(t)
		_, err := h.run(t, "status", "-o", "yaml")
		assertExit(t, err, 64)
		if h.deps != nil {
			t.Fatal("status ran with an invalid format")
		}
	})
}

func TestStatus_ClusterDownStillPrints(t *testing.T) {
	h := newCmdHarness(t)
	runReadStatus = func(context.Context, *engine.Deps) (*engine.Status, error) { return statusFixture(t, false), nil }
	out, err := h.run(t, "status")
	if err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	assertContains(t, out, "\napi: unreachable\n", "\nclusterversion: unknown\n", "minimal-master2",
		"\noperators unsettled: unknown\npending csrs: unknown\ngaps: unknown\n")
	if strings.Contains(out, "Ready") {
		t.Errorf("stdout claims a node state without the api:\n%s", out)
	}
}

func TestStatusReadErrorPassesThroughTyped(t *testing.T) {
	h := newCmdHarness(t)
	runReadStatus = func(context.Context, *engine.Deps) (*engine.Status, error) {
		return nil, &errtypes.ClusterError{Msg: "read clusterversion: oc exited 1"}
	}
	out, err := h.run(t, "status")
	if exitCodeFor(err) != 4 || out != "" {
		t.Fatalf("err = %v (exit %d) stdout = %q, want exit 4 and nothing printed", err, exitCodeFor(err), out)
	}
}
