package cluster

import (
	"context"
	"fmt"
	"strings"
)

const quorumMessage = "3 members are available"

// EtcdGate reports whether etcd has three available members and none degraded
// or progressing; reason names the failing condition when it does not, the
// degraded or progressing cause before the member count it lowers.
func (c *OC) EtcdGate(ctx context.Context) (ok bool, reason string, err error) {
	var etcd object
	if err := c.GetJSON(ctx, &etcd, "etcd", "cluster"); err != nil {
		return false, "", fmt.Errorf("read etcd: %w", err)
	}
	cs := etcd.Status.Conditions
	checks := []struct {
		typ, status string
		pass        func(condition) bool
	}{
		{"EtcdMembersDegraded", statusFalse, nil},
		{"EtcdMembersProgressing", statusFalse, nil},
		{"EtcdMembersAvailable", statusTrue, func(m condition) bool { return strings.HasPrefix(m.Message, quorumMessage) }},
	}
	for _, chk := range checks {
		cond := cs.find(chk.typ)
		if cond.Status != chk.status || (chk.pass != nil && !chk.pass(cond)) {
			return false, chk.typ + ": " + cond.describe(), nil
		}
	}
	return true, "", nil
}
