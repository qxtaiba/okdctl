package cli

import (
	"fmt"
	"io"
	"log/slog"
	"strconv"

	"github.com/spf13/cobra"

	"github.com/qxtaiba/okdctl/internal/engine"
	"github.com/qxtaiba/okdctl/internal/errtypes"
	"github.com/qxtaiba/okdctl/internal/executor"
	"github.com/qxtaiba/okdctl/internal/proxmox"
	"github.com/qxtaiba/okdctl/internal/steps"
	"github.com/qxtaiba/okdctl/internal/tui"
)

var upDryRun bool

var upCmd = &cobra.Command{
	Use:   cmdNameUp,
	Short: "Install the cluster described by okdctl.yaml",
	Long: `Install the cluster okdctl.yaml describes in fourteen steps. The first seven
check Proxmox and this host, write cluster/record.json, pin the installer
tools, render the installer inputs, build the agent ISO, upload it and create
the VMs; the remaining seven start them, wait for bootstrap and the install,
settle the cluster, detach and delete the ISO, apply the handoff directories
and hand over the kubeconfig, the kubeadmin password and the DNS records to
keep. Re-running after an interruption resumes at the first step not yet
done.

With --dry-run the node table, the preflight findings and the step list are
printed and nothing is written under cluster/ (the run log is still
appended). Exits 0 when the cluster is installed or the
dry run passes, 2 when the configuration is invalid or a preflight check
failed, 3 when Proxmox cannot be reached, 4 when the cluster or the installer
failed, 5 when the API token is missing or rejected, 130 when interrupted and
1 on any other failure.`,
	Example: `  okdctl up
  okdctl up --dry-run`,
	Args: cobra.NoArgs,
	RunE: runUpCmd,
}

func init() {
	upCmd.Flags().BoolVar(&upDryRun, flagDryRun, false, "print the node table, the preflight findings and the steps; write nothing under cluster/")
	rootCmd.AddCommand(upCmd)
}

// runUp and runUpPlan are the seams tests replace so up runs without a
// Proxmox server or an installer.
var (
	runUp     = engine.Up
	runUpPlan = engine.UpPlan
)

func runUpCmd(cmd *cobra.Command, _ []string) error {
	deps, err := engineDeps(cmd)
	if err != nil {
		return err
	}
	if upDryRun {
		plan, err := runUpPlan(cmd.Context(), deps)
		if err != nil {
			return err
		}
		return printPlan(cmd.OutOrStdout(), &plan)
	}
	return withProjectLock(deps.Root, cmdNameUp, func() error {
		result, err := runUp(cmd.Context(), deps)
		if err != nil {
			return err
		}
		return printResult(cmd.OutOrStdout(), result)
	})
}

func engineDeps(cmd *cobra.Command) (*engine.Deps, error) {
	cfg, err := loadConfig(cfgFile)
	if err != nil {
		return nil, err
	}
	if result := validateConfig(cfg, cmd.ErrOrStderr()); !result.IsValid() {
		return nil, errConfigInvalid(result)
	}
	root, err := workspaceRoot(cfgFile)
	if err != nil {
		return nil, err
	}
	creds, err := loadCredentials(cfg, cfgFile)
	if err != nil {
		return nil, err
	}
	driver, err := openDriver(creds)
	if err != nil {
		return nil, err
	}
	return &engine.Deps{
		Root: root, Cfg: cfg, Driver: driver, Probe: proxmox.NetProbe(executor.New()),
		Reporter: steps.LogReporter(slog.Default()),
	}, nil
}

func printPlan(w io.Writer, plan *engine.Plan) error {
	rows := make([][]string, 0, len(plan.Inventory.Nodes))
	for i := range plan.Inventory.Nodes {
		n := &plan.Inventory.Nodes[i]
		rows = append(rows, []string{
			n.Name, string(n.Role), strconv.Itoa(n.VMID), n.MAC, n.IP.String(), n.Host,
			strconv.Itoa(n.CPU), strconv.Itoa(n.MemoryMiB) + " MiB",
		})
	}
	if err := printTable(w, []string{colNode, colRole, "VMID", "MAC", "ADDRESS", "HOST", "CPU", "MEMORY"}, rows); err != nil {
		return err
	}
	if _, err := fmt.Fprintln(w, "\nSTEPS"); err != nil {
		return err
	}
	for _, id := range plan.Steps {
		if _, err := fmt.Fprintln(w, "  "+id); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintln(w); err != nil {
		return err
	}
	if err := printFindings(w, tui.FormatText, plan.Findings); err != nil {
		return err
	}
	if err := findingsError(plan.Findings); err != nil {
		return (&errtypes.ConfigError{Msg: err.Error(), Err: err}).WithHint("review the failing checks listed above")
	}
	return nil
}

func printResult(w io.Writer, result *engine.Result) error {
	if _, err := fmt.Fprintf(w, "kubeconfig: %s\nkubeadmin password: %s\ndns records to keep:\n",
		result.KubeconfigPath, result.PasswordPath); err != nil {
		return err
	}
	for _, record := range result.DNSRecords {
		if _, err := fmt.Fprintln(w, "  "+record); err != nil {
			return err
		}
	}
	return nil
}
