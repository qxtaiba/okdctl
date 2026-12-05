package cluster

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"strings"

	"github.com/qxtaiba/okdctl/internal/model"
)

// bootstrapper requests a kubelet's first (client) CSR; the node itself
// requests the second (serving) one.
const bootstrapper = "system:serviceaccount:openshift-machine-config-operator:node-bootstrapper"

const nodeUserPrefix = "system:node:"

// CSR is a pending CertificateSigningRequest with the CN of its request.
type CSR struct {
	Name, Username, CN string
}

// PendingCSRs lists the CSRs no condition has settled yet; a request that is
// not a parsable PEM CSR yields an empty CN so Expected rejects it without
// blocking the rest of the list.
func (c *OC) PendingCSRs(ctx context.Context) ([]CSR, error) {
	var csrs struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Spec struct {
				Username string `json:"username"`
				Request  []byte `json:"request"`
			} `json:"spec"`
			Status struct {
				Conditions conditions `json:"conditions"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := c.GetJSON(ctx, &csrs, "csr"); err != nil {
		return nil, fmt.Errorf("list csrs: %w", err)
	}
	var pending []CSR
	for _, item := range csrs.Items {
		if len(item.Status.Conditions) > 0 {
			continue
		}
		pending = append(pending, CSR{Name: item.Metadata.Name, Username: item.Spec.Username, CN: commonName(item.Spec.Request)})
	}
	return pending, nil
}

func commonName(request []byte) string {
	block, _ := pem.Decode(request)
	if block == nil {
		return ""
	}
	req, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return ""
	}
	return req.Subject.CommonName
}

// Approve approves the named CSRs in one oc call; no names is a no-op.
func (c *OC) Approve(ctx context.Context, names ...string) error {
	if len(names) == 0 {
		return nil
	}
	if _, err := c.Run(ctx, append([]string{"adm", "certificate", "approve"}, names...)...); err != nil {
		return fmt.Errorf("approve csr: %w", err)
	}
	return nil
}

// Expected reports whether csr is one of the two kubelet CSRs of a node in
// inv: CN system:node:<name> requested by the bootstrapper or by that node.
func Expected(inv *model.Inventory, csr *CSR) bool {
	name, ok := strings.CutPrefix(csr.CN, nodeUserPrefix)
	if !ok {
		return false
	}
	if _, ok := inv.ByName(name); !ok {
		return false
	}
	return csr.Username == bootstrapper || csr.Username == csr.CN
}
