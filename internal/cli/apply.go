package cli

import (
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/qxtaiba/okdctl/internal/engine"
	"github.com/qxtaiba/okdctl/internal/errtypes"
)

var (
	applyDryRun bool
	applyYes    bool
	applyPrune  string
)

var applyCmd = &cobra.Command{
	Use:   cmdNameApply,
	Short: "Reconcile the cluster with okdctl.yaml",
	Long: `Reconcile the cluster with okdctl.yaml: create and join the workers it adds,
reconfigure, grow and power-cycle the nodes whose shape changed and, with
--prune, remove the VMs it no longer describes. The plan is printed first as
a table of every node with its spec, what Proxmox and Kubernetes hold and
the actions; a change that needs a recreate or breaks a node's identity is
refused and nothing runs.

With --dry-run the table and the step list are printed and nothing runs.
--prune alone removes every unmanaged VM carrying the cluster's tag and
--prune=<name> that one VM (write the = form; a space-separated name is not
read). A power cycle or a prune drains the node first and needs --yes; the
lifecycle.before_next_node hook runs before each disruptive node after the
first, and a hook that fails stops the run and runs again on the resume.

Exits 0 when the cluster matches or the dry run finds nothing to do, 2 when
the configuration is invalid or a row is refused, 3 when Proxmox cannot be
reached, 4 when a step failed in the cluster, 5 when the API token is
missing or rejected, 7 when changes are pending (a dry run with actions, or
a disruptive plan without --yes), 130 when interrupted and 1 on any other
failure.`,
	Example: `  okdctl apply --dry-run
  okdctl apply
  okdctl apply --yes
  okdctl apply --prune=lab-worker3 --yes`,
	Args: cobra.NoArgs,
	RunE: runApplyCmd,
}

func init() {
	applyCmd.Flags().BoolVar(&applyDryRun, flagDryRun, false, "print the plan and the steps; change nothing")
	applyCmd.Flags().BoolVarP(&applyYes, flagYes, flagYesShort, false, "run the disruptive steps (power cycles and prunes) without asking")
	applyCmd.Flags().StringVar(&applyPrune, flagPrune, "", "remove the unmanaged VMs; --prune=<name> removes that one")
	applyCmd.Flags().Lookup(flagPrune).NoOptDefVal = "*"
	rootCmd.AddCommand(applyCmd)
}

// runPlanApply and runApply are the seams tests replace so apply runs
// without a Proxmox server or a cluster.
var (
	runPlanApply = engine.PlanApply
	runApply     = engine.Apply
)

func runApplyCmd(cmd *cobra.Command, _ []string) error {
	return planAndApply(cmd, engine.ApplyOptions{Prune: applyPrune}, applyYes, applyDryRun)
}

// planAndApply is the one path apply and the node verbs share: plan, print
// the table, then stop for a dry run or an empty plan, else gate and run
// under the project lock.
func planAndApply(cmd *cobra.Command, opts engine.ApplyOptions, yes, dryRun bool) error {
	deps, err := engineDeps(cmd)
	if err != nil {
		return err
	}
	plan, err := runPlanApply(cmd.Context(), deps, opts)
	if err != nil {
		return err
	}
	w := cmd.OutOrStdout()
	if err := printApplyPlan(w, plan, dryRun); err != nil {
		return err
	}
	if dryRun {
		return dryRunVerdict(plan)
	}
	if plan.Empty() {
		return nil
	}
	if err := applyGate(plan, yes); err != nil {
		return err
	}
	return withProjectLock(deps.Root, cmd.Name(), func() error {
		result, err := runApply(cmd.Context(), plan, yes)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(w, "applied %d steps\n", len(result.Executed))
		return err
	})
}

// dryRunVerdict exits 2 with a refusal, 7 with any action pending, else 0.
func dryRunVerdict(plan *engine.ApplyPlan) error {
	switch {
	case len(plan.Refusals) > 0:
		return refusalError(plan)
	case !plan.Empty():
		return (&errtypes.PendingError{Msg: "changes pending"}).WithHint("run okdctl apply to make them")
	default:
		return nil
	}
}

// applyGate refuses before the lock what Apply would refuse under it, so a
// refused or unconfirmed plan never touches the workspace.
func applyGate(plan *engine.ApplyPlan, yes bool) error {
	switch {
	case len(plan.Refusals) > 0:
		return refusalError(plan)
	case plan.Disruptive() && !yes:
		pending := &errtypes.PendingError{Msg: "plan has disruptive steps: " + strings.Join(plan.Disruptions, "; ")}
		return pending.WithHint("re-run with --yes to proceed")
	default:
		return nil
	}
}

func refusalError(plan *engine.ApplyPlan) error {
	return (&errtypes.ConfigError{Msg: "plan has refusals: " + strings.Join(plan.Refusals, "; ")}).
		WithHint("review the refused rows listed above")
}

func printApplyPlan(w io.Writer, plan *engine.ApplyPlan, steps bool) error {
	var b strings.Builder
	fmt.Fprintf(&b, "apply cluster %s (infra %s); %s\n", plan.Cluster, plan.InfraID, applySummary(plan))
	rows := make([][]string, 0, len(plan.Rows))
	for i := range plan.Rows {
		rows = append(rows, applyRow(&plan.Rows[i]))
	}
	if err := printTable(&b, []string{colNode, "SPEC", "PROXMOX", "KUBERNETES", "ACTION"}, rows); err != nil {
		return err
	}
	if notes := applyNotes(plan); len(notes) > 0 {
		b.WriteString("\n" + strings.Join(notes, "\n") + "\n")
	}
	if steps {
		b.WriteString("\nSTEPS\n")
		for _, def := range plan.Steps() {
			b.WriteString("  " + string(def.ID) + "\n")
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func applySummary(plan *engine.ApplyPlan) string {
	vms, ready := 0, 0
	for i := range plan.Rows {
		r := &plan.Rows[i]
		if r.VM != nil {
			vms++
		}
		if r.Node != nil && r.Node.Ready {
			ready++
		}
	}
	readiness := "cluster api unreachable"
	if plan.ClusterUp {
		readiness = strconv.Itoa(ready) + " nodes ready"
	}
	return fmt.Sprintf("%d vms observed, %s", vms, readiness)
}

func applyRow(r *engine.PlanRow) []string {
	name, px := r.Name, r.ProxmoxText()
	if r.Spec == nil {
		name, px = "—", fmt.Sprintf("vm %d %s", r.VMID, r.Name)
	}
	return []string{name, r.SpecText(), px, r.KubernetesText(), r.ActionText()}
}

func applyNotes(plan *engine.ApplyPlan) []string {
	if plan.Empty() {
		return []string{"nothing to change"}
	}
	notes := make([]string, 0, len(plan.Disruptions)+len(plan.Refusals))
	for _, d := range plan.Disruptions {
		notes = append(notes, "disruption: "+d)
	}
	for _, r := range plan.Refusals {
		notes = append(notes, "refused: "+r)
	}
	return notes
}
