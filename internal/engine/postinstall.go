package engine

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/qxtaiba/okdctl/internal/agent"
	"github.com/qxtaiba/okdctl/internal/steps"
)

// pollTimings are the poll intervals and budgets of up's post-install and of
// apply's join and power cycle; tests shorten them.
type pollTimings struct {
	settleEvery, settleBudget, healthEvery, healthBudget time.Duration
	csrEvery, joinBudget                                 time.Duration
	stopEvery, stopBudget, readyEvery, readyBudget       time.Duration
}

var defaultPoll = pollTimings{
	settleEvery: 10 * time.Second, settleBudget: 10 * time.Minute,
	healthEvery: 15 * time.Second, healthBudget: 15 * time.Minute,
	csrEvery: 30 * time.Second, joinBudget: 90 * time.Minute,
	stopEvery: 5 * time.Second, stopBudget: 10 * time.Minute,
	readyEvery: 15 * time.Second, readyBudget: 20 * time.Minute,
}

// operatorHubPatch disables the catalogue sources that need a Red Hat
// subscription OKD lacks (okd-project/okd#2058).
const operatorHubPatch = `{"spec":{"sources":[{"name":"redhat-operators","disabled":true},` +
	`{"name":"certified-operators","disabled":true},{"name":"redhat-marketplace","disabled":true}]}}`

// insightsConfig silences the permanent InsightsDisabled alert: OKD has no
// console.redhat.com token for the Insights operator (okd-project/okd#2058).
const insightsConfig = `apiVersion: v1
kind: ConfigMap
metadata:
  name: insights-config
  namespace: openshift-insights
data:
  config.yaml: |
    alerting:
      disabled: true
`

// postInstall starts by locking cluster/ down again: a resume that finds
// install-complete skips supervise-install and its LockDown.
func (st *upState) postInstall(ctx context.Context, progress steps.Progress) error {
	if err := agent.LockDown(st.root); err != nil {
		return err
	}
	progress("delete provisioning/provisioning-configuration")
	if err := st.oc.Delete(ctx, "provisioning", "provisioning-configuration"); err != nil {
		return err
	}
	settle := func(ctx context.Context) (string, error) {
		settled, err := st.oc.OperatorSettled(ctx, "baremetal")
		if err != nil || settled {
			return "", err
		}
		return "clusteroperator baremetal still settling", nil
	}
	if err := poll(ctx, st.poll.settleEvery, st.poll.settleBudget, progress, "clusteroperator baremetal", settle); err != nil {
		return err
	}
	if st.cfg.Defaults.DisableRedHatCatalogs {
		progress("disable the red hat catalogue sources")
		if err := st.oc.Patch(ctx, "operatorhub", "cluster", operatorHubPatch); err != nil {
			return err
		}
		progress("silence the insights alert")
		if err := st.oc.Apply(ctx, []byte(insightsConfig)); err != nil {
			return err
		}
	}
	return poll(ctx, st.poll.healthEvery, st.poll.healthBudget, progress, "cluster health", st.pendingHealth)
}

func (st *upState) pendingHealth(ctx context.Context) (string, error) {
	operators, err := st.oc.UnsettledOperators(ctx)
	if err != nil {
		return "", err
	}
	nodes, err := st.oc.NodesNotReady(ctx)
	if err != nil {
		return "", err
	}
	var pending []string
	if len(operators) > 0 {
		pending = append(pending, "operators unsettled: "+strings.Join(operators, ", "))
	}
	if len(nodes) > 0 {
		pending = append(pending, "nodes not ready: "+strings.Join(nodes, ", "))
	}
	return strings.Join(pending, "; "), nil
}

// poll runs check now and every tick until nothing is pending or the budget
// ends, reporting each pending state and a read failure once until it changes.
// Not a DedupWarner: the sink is progress, not slog.
func poll(ctx context.Context, every, budget time.Duration, progress steps.Progress, what string,
	check func(context.Context) (pending string, err error),
) error {
	deadline := time.NewTimer(budget)
	defer deadline.Stop()
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	var lastErr, lastPending string
	for {
		pending, err := check(ctx)
		switch {
		case err != nil && ctx.Err() != nil:
			return ctx.Err()
		case err != nil:
			if msg := "read " + what + ": " + err.Error(); msg != lastErr {
				lastErr = msg
				progress(msg)
			}
		case pending == "":
			return nil
		default:
			lastErr, lastPending = "", pending
			progress(pending)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("%s not settled after %s: %s", what, budget, lastState(lastPending, lastErr))
		case <-ticker.C:
		}
	}
}

func lastState(pending, readErr string) string {
	if readErr != "" {
		return readErr
	}
	return pending
}
