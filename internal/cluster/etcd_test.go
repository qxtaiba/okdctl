package cluster

import (
	"context"
	"strings"
	"testing"
)

func TestEtcdGate(t *testing.T) {
	cases := []struct {
		fixture string
		ok      bool
		reason  string
	}{
		{"etcd-ok.json", true, ""},
		{"etcd-degraded.json", false, "EtcdMembersDegraded"},
		{"etcd-two.json", false, "2 members are available"},
	}
	for _, tc := range cases {
		t.Run(tc.fixture, func(t *testing.T) {
			s := newShim(t)
			s.fixture(t, tc.fixture)
			ok, reason, err := s.oc.EtcdGate(context.Background())
			if err != nil {
				t.Fatalf("EtcdGate: %v", err)
			}
			if ok != tc.ok || !strings.Contains(reason, tc.reason) || (tc.ok && reason != "") {
				t.Errorf("EtcdGate = %v, %q; want %v with %q", ok, reason, tc.ok, tc.reason)
			}
			s.wantArgv(t, "get etcd cluster -o json")
		})
	}

	t.Run("non-zero exit is wrapped", func(t *testing.T) {
		s := newShim(t)
		s.fail(t, "error: Unauthorized")
		if _, _, err := s.oc.EtcdGate(context.Background()); err == nil || !strings.HasPrefix(err.Error(), "read etcd: ") {
			t.Fatalf("err = %v; want the wrapped exit", err)
		}
	})
}
