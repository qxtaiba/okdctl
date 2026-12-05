package cluster

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"reflect"
	"testing"

	"github.com/qxtaiba/okdctl/internal/model"
)

const bootstrapperUser = "system:serviceaccount:openshift-machine-config-operator:node-bootstrapper"

func nodeCSRPEM(t *testing.T, hostname string) []byte {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: "system:node:" + hostname, Organization: []string{"system:nodes"}},
	}, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})
}

func csrFixture(t *testing.T, request []byte) []byte {
	t.Helper()
	encoded := base64.StdEncoding.EncodeToString(request)
	return bytes.ReplaceAll(readFixture(t, "csr.json"), []byte("REQUEST_PEM_BASE64"), []byte(encoded))
}

func TestPendingCSRs(t *testing.T) {
	t.Run("parses the pending CSRs and skips the approved one", func(t *testing.T) {
		s := newShim(t)
		s.stdout(t, csrFixture(t, nodeCSRPEM(t, "lab-master0")))
		got, err := s.oc.PendingCSRs(context.Background())
		if err != nil {
			t.Fatalf("PendingCSRs: %v", err)
		}
		want := []CSR{
			{Name: "csr-7kq2n", Username: bootstrapperUser, CN: "system:node:lab-master0"},
			{Name: "csr-x9v4p", Username: "system:node:lab-master0", CN: "system:node:lab-master0"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("csrs = %+v; want %+v", got, want)
		}
		s.wantArgv(t, "get csr -o json")
	})

	t.Run("a request that is not a CSR yields an empty CN", func(t *testing.T) {
		s := newShim(t)
		s.stdout(t, csrFixture(t, []byte("not a pem block")))
		got, err := s.oc.PendingCSRs(context.Background())
		if err != nil {
			t.Fatalf("PendingCSRs: %v", err)
		}
		if len(got) != 2 || got[0].CN != "" || got[1].CN != "" {
			t.Errorf("csrs = %+v; want two CSRs with empty CNs", got)
		}
	})

	t.Run("non-zero exit is wrapped", func(t *testing.T) {
		s := newShim(t)
		s.fail(t, "error: Unauthorized")
		_, err := s.oc.PendingCSRs(context.Background())
		if err == nil || err.Error() != "list csrs: oc failed (exit 1): error: Unauthorized" {
			t.Fatalf("err = %v; want the wrapped exit", err)
		}
	})
}

func TestApprove(t *testing.T) {
	t.Run("approves every name in one call", func(t *testing.T) {
		s := newShim(t)
		if err := s.oc.Approve(context.Background(), "csr-7kq2n", "csr-x9v4p"); err != nil {
			t.Fatalf("Approve: %v", err)
		}
		s.wantArgv(t, "adm certificate approve csr-7kq2n csr-x9v4p")
	})

	t.Run("no names runs nothing", func(t *testing.T) {
		s := newShim(t)
		if err := s.oc.Approve(context.Background()); err != nil {
			t.Fatalf("Approve: %v", err)
		}
		if got := s.argv(t); got != nil {
			t.Errorf("argv = %q; want no invocation", got)
		}
	})
}

func TestExpected(t *testing.T) {
	inv := &model.Inventory{Nodes: []model.NodeSpec{{Name: "lab-master0"}, {Name: "lab-worker0"}}}
	cases := []struct {
		name string
		csr  CSR
		want bool
	}{
		{"bootstrapper for a known node", CSR{Username: bootstrapperUser, CN: "system:node:lab-master0"}, true},
		{"node for itself", CSR{Username: "system:node:lab-worker0", CN: "system:node:lab-worker0"}, true},
		{"unknown node", CSR{Username: bootstrapperUser, CN: "system:node:evil"}, false},
		{"node for another node", CSR{Username: "system:node:lab-master0", CN: "system:node:lab-worker0"}, false},
		{"other username", CSR{Username: "system:admin", CN: "system:node:lab-master0"}, false},
		{"non-node CN", CSR{Username: bootstrapperUser, CN: "lab-master0"}, false},
		{"empty CN", CSR{Username: bootstrapperUser}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Expected(inv, &tc.csr); got != tc.want {
				t.Errorf("Expected(%+v) = %v; want %v", tc.csr, got, tc.want)
			}
		})
	}
}
