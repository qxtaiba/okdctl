package cluster

import (
	"bytes"
	"context"
	"slices"
	"testing"
)

func TestControllerRunning(t *testing.T) {
	t.Run("running controller pod", func(t *testing.T) {
		s := newShim(t)
		s.fixture(t, "pods.json")
		got, err := s.oc.ControllerRunning(context.Background())
		if err != nil || !got {
			t.Fatalf("ControllerRunning = %v, %v; want true", got, err)
		}
		s.wantArgv(t, "get pods -n assisted-installer -o json")
	})

	t.Run("pending controller pod", func(t *testing.T) {
		s := newShim(t)
		s.stdout(t, bytes.ReplaceAll(readFixture(t, "pods.json"), []byte(`"phase": "Running"`), []byte(`"phase": "Pending"`)))
		if got, err := s.oc.ControllerRunning(context.Background()); err != nil || !got {
			t.Fatalf("ControllerRunning = %v, %v; want true", got, err)
		}
	})

	t.Run("succeeded controller pod", func(t *testing.T) {
		s := newShim(t)
		s.stdout(t, bytes.ReplaceAll(readFixture(t, "pods.json"), []byte(`"phase": "Running"`), []byte(`"phase": "Succeeded"`)))
		if got, err := s.oc.ControllerRunning(context.Background()); err != nil || got {
			t.Fatalf("ControllerRunning = %v, %v; want false", got, err)
		}
	})

	t.Run("other pod running", func(t *testing.T) {
		s := newShim(t)
		s.stdout(t, bytes.ReplaceAll(readFixture(t, "pods.json"), []byte(`"name": "assisted-installer-controller-h7x2q"`), []byte(`"name": "assisted-installer-agent-h7x2q"`)))
		if got, err := s.oc.ControllerRunning(context.Background()); err != nil || got {
			t.Fatalf("ControllerRunning = %v, %v; want false", got, err)
		}
	})

	t.Run("namespace gone", func(t *testing.T) {
		s := newShim(t)
		s.stdout(t, []byte(`{"apiVersion":"v1","kind":"List","items":[]}`))
		if got, err := s.oc.ControllerRunning(context.Background()); err != nil || got {
			t.Fatalf("ControllerRunning = %v, %v; want false", got, err)
		}
	})
}

func TestBootstrapComplete(t *testing.T) {
	cm := func(status string) []byte {
		return []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"bootstrap","namespace":"kube-system"},"data":{"status":"` + status + `"}}`)
	}

	t.Run("complete", func(t *testing.T) {
		s := newShim(t)
		s.stdout(t, cm("complete"))
		if got, err := s.oc.BootstrapComplete(context.Background()); err != nil || !got {
			t.Fatalf("BootstrapComplete = %v, %v; want true", got, err)
		}
		s.wantArgv(t, "get configmap bootstrap -n kube-system --ignore-not-found -o json")
	})

	t.Run("progressing", func(t *testing.T) {
		s := newShim(t)
		s.stdout(t, cm("progressing"))
		if got, err := s.oc.BootstrapComplete(context.Background()); err != nil || got {
			t.Fatalf("BootstrapComplete = %v, %v; want false", got, err)
		}
	})

	t.Run("configmap missing", func(t *testing.T) {
		s := newShim(t)
		if got, err := s.oc.BootstrapComplete(context.Background()); err != nil || got {
			t.Fatalf("BootstrapComplete = %v, %v; want false", got, err)
		}
	})
}

func TestClusterVersionAvailable(t *testing.T) {
	t.Run("available", func(t *testing.T) {
		s := newShim(t)
		s.fixture(t, "cv.json")
		if got, err := s.oc.ClusterVersionAvailable(context.Background()); err != nil || !got {
			t.Fatalf("ClusterVersionAvailable = %v, %v; want true", got, err)
		}
		s.wantArgv(t, "get clusterversion version --ignore-not-found -o json")
	})

	t.Run("not yet available", func(t *testing.T) {
		s := newShim(t)
		s.stdout(t, bytes.ReplaceAll(readFixture(t, "cv.json"),
			[]byte(`"status": "True",
        "type": "Available"`), []byte(`"status": "False",
        "type": "Available"`)))
		if got, err := s.oc.ClusterVersionAvailable(context.Background()); err != nil || got {
			t.Fatalf("ClusterVersionAvailable = %v, %v; want false", got, err)
		}
	})
}

func TestUnsettledOperators(t *testing.T) {
	s := newShim(t)
	s.fixture(t, "co.json")
	got, err := s.oc.UnsettledOperators(context.Background())
	if err != nil {
		t.Fatalf("UnsettledOperators: %v", err)
	}
	if want := []string{"console", "ingress", "monitoring"}; !slices.Equal(got, want) {
		t.Errorf("unsettled = %q; want %q", got, want)
	}
	s.wantArgv(t, "get clusteroperators -o json")
}

func TestOperatorSettled(t *testing.T) {
	t.Run("settled", func(t *testing.T) {
		s := newShim(t)
		s.stdout(t, listItem(t, readFixture(t, "co.json"), 0))
		if got, err := s.oc.OperatorSettled(context.Background(), "authentication"); err != nil || !got {
			t.Fatalf("OperatorSettled = %v, %v; want true", got, err)
		}
		s.wantArgv(t, "get clusteroperator authentication --ignore-not-found -o json")
	})

	t.Run("progressing", func(t *testing.T) {
		s := newShim(t)
		s.stdout(t, listItem(t, readFixture(t, "co.json"), 1))
		if got, err := s.oc.OperatorSettled(context.Background(), "console"); err != nil || got {
			t.Fatalf("OperatorSettled = %v, %v; want false", got, err)
		}
	})

	t.Run("degraded", func(t *testing.T) {
		s := newShim(t)
		s.stdout(t, listItem(t, readFixture(t, "co.json"), 3))
		if got, err := s.oc.OperatorSettled(context.Background(), "monitoring"); err != nil || got {
			t.Fatalf("OperatorSettled = %v, %v; want false", got, err)
		}
	})

	t.Run("not created yet", func(t *testing.T) {
		s := newShim(t)
		if got, err := s.oc.OperatorSettled(context.Background(), "console"); err != nil || got {
			t.Fatalf("OperatorSettled = %v, %v; want false", got, err)
		}
	})
}

func TestNodesNotReady(t *testing.T) {
	s := newShim(t)
	s.fixture(t, "nodes.json")
	got, err := s.oc.NodesNotReady(context.Background())
	if err != nil {
		t.Fatalf("NodesNotReady: %v", err)
	}
	if want := []string{"lab-worker1"}; !slices.Equal(got, want) {
		t.Errorf("not ready = %q; want %q", got, want)
	}
	s.wantArgv(t, "get nodes -o json")
}

func TestClusterVersion(t *testing.T) {
	t.Run("available", func(t *testing.T) {
		s := newShim(t)
		s.fixture(t, "cv.json")
		version, available, err := s.oc.ClusterVersion(context.Background())
		if err != nil || version != "4.21.0-okd-scos.1" || !available {
			t.Fatalf("ClusterVersion = %q, %v, %v; want 4.21.0-okd-scos.1 available", version, available, err)
		}
		s.wantArgv(t, "get clusterversion version --ignore-not-found -o json")
	})

	t.Run("not yet available", func(t *testing.T) {
		s := newShim(t)
		s.stdout(t, bytes.ReplaceAll(readFixture(t, "cv.json"),
			[]byte(`"status": "True",
        "type": "Available"`), []byte(`"status": "False",
        "type": "Available"`)))
		version, available, err := s.oc.ClusterVersion(context.Background())
		if err != nil || version != "4.21.0-okd-scos.1" || available {
			t.Fatalf("ClusterVersion = %q, %v, %v; want 4.21.0-okd-scos.1 unavailable", version, available, err)
		}
	})

	t.Run("not created yet", func(t *testing.T) {
		s := newShim(t)
		version, available, err := s.oc.ClusterVersion(context.Background())
		if err != nil || version != "" || available {
			t.Fatalf("ClusterVersion = %q, %v, %v; want empty", version, available, err)
		}
	})
}

func TestImageRegistryRemoved(t *testing.T) {
	config := func(state string) []byte {
		return []byte(`{"apiVersion":"imageregistry.operator.openshift.io/v1","kind":"Config","metadata":{"name":"cluster"},"spec":{"managementState":"` + state + `","replicas":1}}`)
	}

	t.Run("removed", func(t *testing.T) {
		s := newShim(t)
		s.stdout(t, config("Removed"))
		if got, err := s.oc.ImageRegistryRemoved(context.Background()); err != nil || !got {
			t.Fatalf("ImageRegistryRemoved = %v, %v; want true", got, err)
		}
		s.wantArgv(t, "get configs.imageregistry.operator.openshift.io cluster -o json")
	})

	t.Run("managed", func(t *testing.T) {
		s := newShim(t)
		s.stdout(t, config("Managed"))
		if got, err := s.oc.ImageRegistryRemoved(context.Background()); err != nil || got {
			t.Fatalf("ImageRegistryRemoved = %v, %v; want false", got, err)
		}
	})
}

func TestDefaultStorageClass(t *testing.T) {
	t.Run("one annotated class", func(t *testing.T) {
		s := newShim(t)
		s.fixture(t, "storageclasses.json")
		if got, err := s.oc.DefaultStorageClass(context.Background()); err != nil || got != "nfs-csi" {
			t.Fatalf("DefaultStorageClass = %q, %v; want nfs-csi", got, err)
		}
		s.wantArgv(t, "get storageclasses -o json")
	})

	t.Run("none annotated", func(t *testing.T) {
		s := newShim(t)
		s.stdout(t, bytes.ReplaceAll(readFixture(t, "storageclasses.json"), []byte(`is-default-class": "true"`), []byte(`is-default-class": "false"`)))
		if got, err := s.oc.DefaultStorageClass(context.Background()); err != nil || got != "" {
			t.Fatalf("DefaultStorageClass = %q, %v; want empty", got, err)
		}
	})
}
