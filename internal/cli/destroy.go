package cli

import (
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"github.com/qxtaiba/okdctl/internal/engine"
	"github.com/qxtaiba/okdctl/internal/errtypes"
)

var (
	destroyDryRun  bool
	destroyYes     bool
	destroyConfirm string
)

var destroyCmd = &cobra.Command{
	Use:   cmdNameDestroy,
	Short: "Remove the cluster, its VMs, its ISOs and cluster/",
	Long: `Remove the cluster: stop and delete every VM carrying its tag, delete its
ISO volumes and remove cluster/ from the workspace, the record last and only
once Proxmox shows no tagged VM. handoff/, backups/, bin/ and okdctl.log
stay. Both --yes and --confirm-cluster <name> are required and the name must
match cluster.name. Without a record the tag is read from the VMs; two
candidate tags are refused.

With --dry-run what would go is listed and nothing is deleted. Exits 0 when
the cluster is gone or there was nothing to destroy, 2 when the
configuration is invalid or the name does not match, 3 when Proxmox cannot
be reached, 5 when the API token is missing or rejected, 64 when a flag is
missing, 130 when interrupted and 1 on any other failure.`,
	Example: `  okdctl destroy --yes --confirm-cluster lab --dry-run
  okdctl destroy --yes --confirm-cluster lab`,
	Args: cobra.NoArgs,
	RunE: runDestroyCmd,
}

func init() {
	destroyCmd.Flags().BoolVar(&destroyDryRun, flagDryRun, false, "list what would go; delete nothing")
	destroyCmd.Flags().BoolVarP(&destroyYes, flagYes, flagYesShort, false, "confirm the deletion (required)")
	destroyCmd.Flags().StringVar(&destroyConfirm, flagConfirmCluster, "", "the cluster.name to destroy (required)")
	rootCmd.AddCommand(destroyCmd)
}

// runPlanDestroy and runDestroy are the seams tests replace so destroy runs
// without a Proxmox server.
var (
	runPlanDestroy = engine.PlanDestroy
	runDestroy     = engine.Destroy
)

func runDestroyCmd(cmd *cobra.Command, _ []string) error {
	if !destroyYes || destroyConfirm == "" {
		return (&errtypes.UsageError{Msg: "destroy needs --yes and --confirm-cluster <name>"}).
			WithHint(fmt.Sprintf("see '%s --help'", cmd.CommandPath()))
	}
	deps, err := engineDeps(cmd)
	if err != nil {
		return err
	}
	if name := deps.Cfg.Cluster.Name; destroyConfirm != name {
		return &errtypes.ConfigError{Msg: fmt.Sprintf("--confirm-cluster %s does not match cluster.name %s", destroyConfirm, name)}
	}
	plan, err := runPlanDestroy(cmd.Context(), deps)
	if err != nil {
		return err
	}
	if err := printDestroyPlan(cmd.OutOrStdout(), plan); err != nil {
		return err
	}
	if destroyDryRun || plan.Empty() {
		return nil
	}
	return withProjectLock(deps.Root, cmdNameDestroy, func() error {
		return runDestroy(cmd.Context(), plan)
	})
}

func printDestroyPlan(w io.Writer, plan *engine.DestroyPlan) error {
	if plan.Empty() {
		_, err := io.WriteString(w, "nothing to destroy\n")
		return err
	}
	var b strings.Builder
	tag := "no tag"
	if plan.InfraID != "" {
		tag = "infra " + plan.InfraID
	}
	counts := []string{fmt.Sprintf("%d vms", len(plan.VMs)), fmt.Sprintf("%d iso volumes", len(plan.Volumes))}
	if len(plan.Paths) > 0 {
		counts = append(counts, "cluster/")
	}
	fmt.Fprintf(&b, "destroy cluster %s (%s): %s\n", plan.Cluster, tag, strings.Join(counts, ", "))
	for i := range plan.VMs {
		vm := &plan.VMs[i]
		fmt.Fprintf(&b, "  vm %d %s (%s) on %s\n", vm.VMID, vm.Name, vm.Status, vm.Node)
	}
	for _, vol := range plan.Volumes {
		b.WriteString("  iso " + vol + "\n")
	}
	for _, path := range plan.Paths {
		b.WriteString("  " + path + "\n")
	}
	_, err := io.WriteString(w, b.String())
	return err
}
