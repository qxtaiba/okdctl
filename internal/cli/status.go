package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"github.com/qxtaiba/okdctl/internal/engine"
	"github.com/qxtaiba/okdctl/internal/tui"
)

var statusOutput string

const unknownText = "unknown"

var statusCmd = &cobra.Command{
	Use:   cmdNameStatus,
	Short: "Show the cluster against okdctl.yaml",
	Long: `Show the cluster: the record, whether the API answers, the cluster version,
every node with its spec against what Proxmox and Kubernetes hold, the
operators not yet settled, the pending CSRs and the gaps an install leaves
(image registry Removed, no default StorageClass). Read-only; the lines the
API feeds read "unknown" while it does not answer.

With --output json the same fields go to stdout as one object. Exits 0 once
the reads ran, 2 when the configuration is invalid, 3 when Proxmox cannot be
reached, 4 when the cluster API answered but a read failed, 5 when the API
token is missing or rejected, 64 on a usage error and 1 on any other
failure.`,
	Example: `  okdctl status
  okdctl status --output json`,
	Args: cobra.NoArgs,
	RunE: runStatusCmd,
}

func init() {
	statusCmd.Flags().StringVarP(&statusOutput, flagOutput, flagOutputShort, tui.FormatText, "output format: text|json")
	_ = statusCmd.RegisterFlagCompletionFunc(flagOutput,
		cobra.FixedCompletions([]string{tui.FormatText, tui.FormatJSON}, cobra.ShellCompDirectiveNoFileComp))
	rootCmd.AddCommand(statusCmd)
}

// runReadStatus is the seam tests replace so status runs without a Proxmox
// server or a cluster.
var runReadStatus = engine.ReadStatus

func runStatusCmd(cmd *cobra.Command, _ []string) error {
	if err := validateOutputFormat(statusOutput); err != nil {
		return err
	}
	deps, err := engineDeps(cmd)
	if err != nil {
		return err
	}
	status, err := runReadStatus(cmd.Context(), deps)
	if err != nil {
		return err
	}
	if statusOutput == tui.FormatJSON {
		data, err := json.MarshalIndent(status, "", "  ")
		if err != nil {
			return fmt.Errorf("encode status: %w", err)
		}
		_, err = fmt.Fprintln(cmd.OutOrStdout(), string(data))
		return err
	}
	return printStatus(cmd.OutOrStdout(), status)
}

func printStatus(w io.Writer, s *engine.Status) error {
	var b strings.Builder
	b.WriteString(statusHeader(s))
	rows := make([][]string, 0, len(s.Rows))
	for i := range s.Rows {
		r := &s.Rows[i]
		rows = append(rows, []string{r.Name, string(r.Role), r.SpecText(), r.ProxmoxText(), r.KubernetesText()})
	}
	if err := printTable(&b, []string{colNode, colRole, "SPEC", "PROXMOX", "KUBERNETES"}, rows); err != nil {
		return err
	}
	operators, csrs, gaps := unknownText, unknownText, unknownText
	if s.APIReachable {
		operators, csrs, gaps = listText(s.UnsettledOperators), listText(s.PendingCSRs), gapsText(s)
	}
	fmt.Fprintf(&b, "operators unsettled: %s\npending csrs: %s\ngaps: %s\n", operators, csrs, gaps)
	_, err := io.WriteString(w, b.String())
	return err
}

func statusHeader(s *engine.Status) string {
	record := "not recorded"
	if s.Recorded {
		record = "infra " + s.InfraID
	}
	api, version := "unreachable", unknownText
	if s.APIReachable {
		api = "reachable"
	}
	if s.ClusterVersion != "" {
		version = s.ClusterVersion + " not available"
		if s.ClusterVersionAvailable {
			version = s.ClusterVersion + " available"
		}
	}
	return fmt.Sprintf("cluster: %s (%s) %s release %s\napi: %s\nclusterversion: %s\n",
		s.Cluster, record, s.Domain, s.Release, api, version)
}

func listText(items []string) string {
	if len(items) == 0 {
		return "none"
	}
	return strings.Join(items, ", ")
}

func gapsText(s *engine.Status) string {
	var gaps []string
	if s.ImageRegistryRemoved {
		gaps = append(gaps, "image registry Removed (no storage)")
	}
	if s.DefaultStorageClass == "" {
		gaps = append(gaps, "no default StorageClass")
	}
	if len(gaps) == 0 {
		return "none"
	}
	return strings.Join(gaps, "; ")
}
