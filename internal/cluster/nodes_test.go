package cluster

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/qxtaiba/okdctl/internal/executor"
)

func TestNodes_ParsesReadyRolesAndIP(t *testing.T) {
	s := newShim(t)
	s.fixture(t, "nodes.json")
	got, err := s.oc.Nodes(context.Background())
	if err != nil {
		t.Fatalf("Nodes: %v", err)
	}
	want := []Node{
		{Name: "lab-master0", Ready: true, Roles: []string{"control-plane", "master"}, InternalIP: "192.168.227.101", KubeletVersion: "v1.34.1"},
		{Name: "lab-worker1", Unschedulable: true, Roles: []string{"worker"}, InternalIP: "192.168.227.111", KubeletVersion: "v1.34.1"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("nodes = %+v; want %+v", got, want)
	}
	s.wantArgv(t, "get nodes -o json")
}

func TestCordonUncordon(t *testing.T) {
	s := newShim(t)
	if err := s.oc.Cordon(context.Background(), "lab-worker1"); err != nil {
		t.Fatalf("Cordon: %v", err)
	}
	if err := s.oc.Uncordon(context.Background(), "lab-worker1"); err != nil {
		t.Fatalf("Uncordon: %v", err)
	}
	s.wantArgv(t, "adm cordon lab-worker1", "adm uncordon lab-worker1")
}

func TestDrain_StreamsLinesAndTimeoutFlag(t *testing.T) {
	t.Run("streams the lines", func(t *testing.T) {
		s := newShim(t)
		s.stdout(t, []byte("evicting pod openshift-ingress/router-default-5d7f\nnode/lab-worker1 drained\n"))
		var lines []string
		err := s.oc.Drain(context.Background(), "lab-worker1", 10*time.Minute, func(l string) { lines = append(lines, l) })
		if err != nil {
			t.Fatalf("Drain: %v", err)
		}
		want := []string{"evicting pod openshift-ingress/router-default-5d7f", "node/lab-worker1 drained"}
		if !slices.Equal(lines, want) {
			t.Errorf("progress = %q; want %q", lines, want)
		}
		s.wantArgv(t, "adm drain lab-worker1 --ignore-daemonsets --delete-emptydir-data --timeout=10m0s")
	})

	t.Run("wraps a non-zero exit", func(t *testing.T) {
		s := newShim(t)
		s.fail(t, "error: unable to drain node")
		err := s.oc.Drain(context.Background(), "lab-worker1", time.Minute, nil)
		var exitErr *executor.ExitError
		if !errors.As(err, &exitErr) || err.Error() != "drain lab-worker1: oc failed (exit 1): error: unable to drain node" {
			t.Fatalf("err = %v; want the wrapped exit", err)
		}
	})
}

func TestDeleteNode_IgnoreNotFound(t *testing.T) {
	s := newShim(t)
	if err := s.oc.DeleteNode(context.Background(), "lab-worker1"); err != nil {
		t.Fatalf("DeleteNode: %v", err)
	}
	s.wantArgv(t, "delete node lab-worker1 --ignore-not-found")
}

func TestPoweroff_IgnoresExitCode(t *testing.T) {
	t.Run("the node dies under the command", func(t *testing.T) {
		s := newShim(t)
		s.stdout(t, []byte("Starting pod/lab-worker1-debug ...\n"))
		s.fail(t, "error: non-zero exit code from debug container")
		if err := s.oc.Poweroff(context.Background(), "lab-worker1"); err != nil {
			t.Fatalf("Poweroff: %v", err)
		}
		s.wantArgv(t, "debug node/lab-worker1 -q -- chroot /host shutdown -h now")
	})

	t.Run("a cancelled context is returned", func(t *testing.T) {
		s := newShim(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := s.oc.Poweroff(ctx, "lab-worker1"); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v; want context.Canceled", err)
		}
	})
}
