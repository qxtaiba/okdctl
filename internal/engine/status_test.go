package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/qxtaiba/okdctl/internal/errtypes"
	"github.com/qxtaiba/okdctl/internal/model"
	"github.com/qxtaiba/okdctl/internal/workspace"
)

const (
	cvDesired  = `{"status":{"desired":{"version":"4.21.0-okd-scos.1"},"conditions":[{"type":"Available","status":"True"}]}}`
	degradedCO = `{"metadata":{"name":"authentication"},"status":{"conditions":[` +
		`{"type":"Available","status":"True"},{"type":"Progressing","status":"False"},{"type":"Degraded","status":"True"}]}}`
	registryRemoved = `{"spec":{"managementState":"Removed"}}`
)

func readStatus(t *testing.T, h *harness) *Status {
	t.Helper()
	s, err := ReadStatus(context.Background(), h.deps())
	if err != nil {
		t.Fatalf("ReadStatus: %v", err)
	}
	return s
}

func rowTexts(rows []PlanRow) (names, proxmox, kubernetes []string) {
	for i := range rows {
		r := &rows[i]
		names = append(names, r.Name)
		proxmox = append(proxmox, r.ProxmoxText())
		kubernetes = append(kubernetes, r.KubernetesText())
	}
	return names, proxmox, kubernetes
}

func TestReadStatus_ClusterUp(t *testing.T) {
	h := newHarness(t)
	infraID := h.installed(t)
	h.fixture(t, "clusterversion", cvDesired)
	h.fixture(t, "clusteroperators", `{"items":[`+settledCO+`,`+degradedCO+`]}`)
	h.fixture(t, "csr", csrList(t, csrFirst, nodeUser+worker0, worker0))
	h.fixture(t, "configs.imageregistry.operator.openshift.io", registryRemoved)
	h.fixture(t, "storageclasses", emptyList)
	h.fixture(t, "nodes", nodeList(masterNames...))

	s := readStatus(t, h)
	if !s.Recorded || s.InfraID != infraID || s.Cluster != "minimal" || s.Domain != "k8s.local" || s.Release != h.cfg.Distribution.Version {
		t.Errorf("record fields = %+v; want the record's", s)
	}
	if !s.APIReachable || s.ClusterVersion != "4.21.0-okd-scos.1" || !s.ClusterVersionAvailable {
		t.Errorf("cluster version = %q available=%v reachable=%v; want 4.21.0-okd-scos.1, true, true", s.ClusterVersion, s.ClusterVersionAvailable, s.APIReachable)
	}
	if !slices.Equal(s.UnsettledOperators, []string{"authentication"}) {
		t.Errorf("UnsettledOperators = %v; want [authentication]", s.UnsettledOperators)
	}
	if !slices.Equal(s.PendingCSRs, []string{csrFirst}) {
		t.Errorf("PendingCSRs = %v; want [%s]", s.PendingCSRs, csrFirst)
	}
	if !s.ImageRegistryRemoved || s.DefaultStorageClass != "" {
		t.Errorf("registry removed=%v storage class=%q; want true, none", s.ImageRegistryRemoved, s.DefaultStorageClass)
	}
	names, px, k8s := rowTexts(s.Rows)
	if !slices.Equal(names, masterNames) {
		t.Fatalf("rows = %v; want %v", names, masterNames)
	}
	for i := range px {
		if px[i] != "4c 16Gi 120G pve" || k8s[i] != "Ready" {
			t.Errorf("row %s = proxmox %q kubernetes %q; want 4c 16Gi 120G pve, Ready", names[i], px[i], k8s[i])
		}
		if s.Rows[i].Actions != nil {
			t.Errorf("row %s carries actions %v", names[i], s.Rows[i].Actions)
		}
	}
}

func TestReadStatus_FailedReadIsClusterError(t *testing.T) {
	h := newHarness(t)
	h.installed(t)
	h.fixture(t, "nodes", nodeList(masterNames...))
	h.fixture(t, "storageclasses", "not json")

	_, err := ReadStatus(context.Background(), h.deps())
	var clusterErr *errtypes.ClusterError
	if !errors.As(err, &clusterErr) || !strings.HasPrefix(clusterErr.Msg, "read default storageclass: list storageclasses: decode storageclasses") {
		t.Fatalf("ReadStatus = %v; want a ClusterError naming the read", err)
	}
	if clusterErr.Err == nil {
		t.Error("ClusterError.Err = nil; want the oc read's error kept")
	}
}

func TestReadStatus_ClusterDown(t *testing.T) {
	h := newHarness(t)
	h.installed(t)
	if err := os.Remove(workspace.KubeconfigPath(h.root)); err != nil {
		t.Fatal(err)
	}

	s := readStatus(t, h)
	if s.APIReachable || s.ClusterVersion != "" || s.ClusterVersionAvailable || s.UnsettledOperators != nil || s.PendingCSRs != nil {
		t.Errorf("cluster fields = %+v; want zero with the api down", s)
	}
	if !s.Recorded {
		t.Error("Recorded = false; want true")
	}
	_, px, k8s := rowTexts(s.Rows)
	for i := range px {
		if px[i] != "4c 16Gi 120G pve" || k8s[i] != noneText {
			t.Errorf("row %d = proxmox %q kubernetes %q; want 4c 16Gi 120G pve, %s", i, px[i], k8s[i], noneText)
		}
	}
	if argv := h.ocFile(t, "argv"); argv != "" {
		t.Errorf("oc ran with the api down: %s", argv)
	}
}

func TestReadStatus_NoRecord(t *testing.T) {
	h := newHarness(t)

	s := readStatus(t, h)
	if s.Recorded || s.APIReachable || s.InfraID != "" {
		t.Errorf("status = %+v; want unrecorded, api down, no infra-id", s)
	}
	if s.Cluster != "minimal" || s.Domain != "k8s.local" || s.Release != h.cfg.Distribution.Version {
		t.Errorf("config fields = %q %q %q; want minimal k8s.local %s", s.Cluster, s.Domain, s.Release, h.cfg.Distribution.Version)
	}
	names, px, k8s := rowTexts(s.Rows)
	if !slices.Equal(names, masterNames) {
		t.Fatalf("rows = %v; want %v", names, masterNames)
	}
	for i := range s.Rows {
		if px[i] != noneText || k8s[i] != noneText || s.Rows[i].SpecText() != "4c 16Gi 120G pve" {
			t.Errorf("row %s = spec %q proxmox %q kubernetes %q; want 4c 16Gi 120G pve, —, —", names[i], s.Rows[i].SpecText(), px[i], k8s[i])
		}
	}
	if len(h.fake.Calls) != 0 {
		t.Errorf("proxmox calls = %v; want none without a record", h.fake.Calls)
	}
}

func TestStatus_JSONKeys(t *testing.T) {
	inv, err := model.Build(newHarness(t).cfg, model.PreviewInfraID)
	if err != nil {
		t.Fatal(err)
	}
	s := Status{Cluster: "minimal", Rows: []PlanRow{{Name: inv.Nodes[0].Name, Role: inv.Nodes[0].Role, VMID: inv.Nodes[0].VMID, Spec: &inv.Nodes[0]}}}
	b, err := json.Marshal(&s)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{
		"cluster", "domain", "infra_id", "release", "recorded", "api_reachable", "cluster_version",
		"cluster_version_available", "nodes", "unsettled_operators", "pending_csrs", "image_registry_removed", "default_storage_class",
	} {
		if _, ok := got[key]; !ok {
			t.Errorf("status json lacks %q: %s", key, b)
		}
	}
	var rows []map[string]json.RawMessage
	if err := json.Unmarshal(got["nodes"], &rows); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"name": `"minimal-master0"`, "role": `"master"`, "vmid": itoa(inv.Nodes[0].VMID),
		"spec": `"4c 16Gi 120G pve"`, "proxmox": `"—"`, "kubernetes": `"—"`,
	}
	if len(rows) != 1 || len(rows[0]) != len(want) {
		t.Fatalf("nodes = %s; want one row with %d keys", got["nodes"], len(want))
	}
	for key, val := range want {
		if string(rows[0][key]) != val {
			t.Errorf("nodes[0].%s = %s; want %s", key, rows[0][key], val)
		}
	}
}
