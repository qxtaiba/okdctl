package cli

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/qxtaiba/okdctl/internal/config"
	"github.com/qxtaiba/okdctl/internal/engine"
	"github.com/qxtaiba/okdctl/internal/errtypes"
)

var (
	nodeDryRun    bool
	nodeYes       bool
	nodeCount     int
	nodeCPU       int
	nodeMemoryMiB int
	nodeDisks     []string
)

var nodeCmd = &cobra.Command{
	Use:   cmdNameNode,
	Short: "Add, remove and resize nodes",
	Long: `Edit the nodes in okdctl.yaml and reconcile the cluster: each verb changes
the configuration, saves it when it validates and then runs okdctl apply.`,
	Args: cobra.NoArgs,
	RunE: showHelp,
}

var nodeAddCmd = &cobra.Command{
	Use:   "add",
	Short: "Add workers and join them to the cluster",
	Long: `Raise workers.count in okdctl.yaml by --count (default 1), save the file
and run okdctl apply, which creates the VMs and joins them. The file is
saved before apply runs, also with --dry-run. Exit codes are apply's, plus
64 when --count is below 1.`,
	Example: `  okdctl node add
  okdctl node add --count 2 --yes
  okdctl node add --dry-run`,
	Args: cobra.NoArgs,
	RunE: runNodeAdd,
}

var nodeRemoveCmd = &cobra.Command{
	Use:   "remove <name>",
	Short: "Remove a worker from the cluster and okdctl.yaml",
	Long: `Drop the named worker from okdctl.yaml and run okdctl apply --prune=<name>,
which drains the node, deletes it from the cluster and deletes its VM. The
other workers are pinned under nodes so their names and addresses stay; the
count falls by one. The file is edited first, also with --dry-run, so the
dry run shows the prune the edit implies. A master cannot be removed. Exit
codes are apply's.`,
	Example: `  okdctl node remove lab-worker1 --dry-run
  okdctl node remove lab-worker1 --yes`,
	Args: cobra.ExactArgs(1),
	RunE: runNodeRemove,
}

var nodeResizeCmd = &cobra.Command{
	Use:   "resize <name|masters|workers>",
	Short: "Resize a node or a role in okdctl.yaml and apply it",
	Long: `Set --cpu, --memory-mib and --disk n=size_gib (one or more) for the named
node, or for every master or worker through the role defaults, then run
okdctl apply, which reconfigures and power-cycles the nodes and grows the
disks. A named node gets a nodes override; one that receives --disk copies
the role's disk list first. The file is edited first, also with --dry-run.
Exit codes are apply's, plus 64 when no size flag is given.`,
	Example: `  okdctl node resize workers --cpu 8 --memory-mib 32768 --dry-run
  okdctl node resize lab-worker1 --disk 1=600 --yes
  okdctl node resize masters --memory-mib 32768 --yes`,
	Args: cobra.ExactArgs(1),
	RunE: runNodeResize,
}

func init() {
	nodeAddCmd.Flags().IntVar(&nodeCount, flagCount, 1, "workers to add")
	nodeResizeCmd.Flags().IntVar(&nodeCPU, flagCPU, 0, "vCPUs per node")
	nodeResizeCmd.Flags().IntVar(&nodeMemoryMiB, flagMemoryMiB, 0, "memory per node in MiB")
	nodeResizeCmd.Flags().StringArrayVar(&nodeDisks, flagDisk, nil, "disk size as n=size_gib, where n indexes disks; repeatable")
	for _, c := range []*cobra.Command{nodeAddCmd, nodeRemoveCmd, nodeResizeCmd} {
		c.Flags().BoolVar(&nodeDryRun, flagDryRun, false, "save the edit, print the plan and the steps; change nothing else")
		c.Flags().BoolVarP(&nodeYes, flagYes, flagYesShort, false, "run the disruptive steps (power cycles and prunes) without asking")
		nodeCmd.AddCommand(c)
	}
	rootCmd.AddCommand(nodeCmd)
}

func runNodeAdd(cmd *cobra.Command, _ []string) error {
	if nodeCount < 1 {
		return usageError(cmd, fmt.Sprintf("--count %d: the count must be 1 or more", nodeCount))
	}
	return editAndApply(cmd, func(cfg *config.Config) error { return cfg.AddWorkers(nodeCount) }, engine.ApplyOptions{})
}

func runNodeRemove(cmd *cobra.Command, args []string) error {
	name := args[0]
	return editAndApply(cmd, func(cfg *config.Config) error { return cfg.RemoveWorker(name) }, engine.ApplyOptions{Prune: name})
}

func runNodeResize(cmd *cobra.Command, args []string) error {
	r, err := resizeFlags(cmd)
	if err != nil {
		return err
	}
	return editAndApply(cmd, func(cfg *config.Config) error { return cfg.ResizeNodes(args[0], r) }, engine.ApplyOptions{})
}

// resizeFlags reads the three size flags, refusing a run that sets none.
func resizeFlags(cmd *cobra.Command) (config.Resize, error) {
	var r config.Resize
	if cmd.Flags().Changed(flagCPU) {
		r.CPU = &nodeCPU
	}
	if cmd.Flags().Changed(flagMemoryMiB) {
		r.MemoryMiB = &nodeMemoryMiB
	}
	if len(nodeDisks) > 0 {
		r.Disks = make(map[int]int, len(nodeDisks))
	}
	for _, spec := range nodeDisks {
		index, size, err := parseDiskSize(spec)
		if err != nil {
			return r, usageError(cmd, "--disk "+spec+": "+err.Error())
		}
		if _, dup := r.Disks[index]; dup {
			return r, usageError(cmd, fmt.Sprintf("--disk %s: disk %d given twice", spec, index))
		}
		r.Disks[index] = size
	}
	if r.CPU == nil && r.MemoryMiB == nil && len(r.Disks) == 0 {
		return r, usageError(cmd, fmt.Sprintf("resize needs at least one of --%s, --%s or --%s", flagCPU, flagMemoryMiB, flagDisk))
	}
	return r, nil
}

func parseDiskSize(spec string) (index, size int, err error) {
	n, s, ok := strings.Cut(spec, "=")
	if !ok {
		return 0, 0, errors.New("want n=size_gib")
	}
	if index, err = strconv.Atoi(n); err != nil {
		return 0, 0, fmt.Errorf("disk index %q is not a number", n)
	}
	if size, err = strconv.Atoi(s); err != nil {
		return 0, 0, fmt.Errorf("size %q is not a number of GiB", s)
	}
	return index, size, nil
}

func usageError(cmd *cobra.Command, msg string) error {
	return (&errtypes.UsageError{Msg: msg}).WithHint(fmt.Sprintf("see '%s --help'", cmd.CommandPath()))
}

// editAndApply loads the config, applies edit, saves it only when it
// validates and then runs the apply path with opts; a refused edit or an
// invalid result writes nothing.
func editAndApply(cmd *cobra.Command, edit func(*config.Config) error, opts engine.ApplyOptions) error {
	cfg, err := loadConfig(cfgFile)
	if err != nil {
		return err
	}
	if err := edit(cfg); err != nil {
		return err
	}
	root, err := workspaceRoot(cfgFile)
	if err != nil {
		return err
	}
	save := func() error {
		return saveConfig(cfg, cfgFile, cmd.ErrOrStderr(), "edit okdctl.yaml and re-run, or run okdctl config validate")
	}
	if err := withProjectLock(root, cmd.Name(), save); err != nil {
		return err
	}
	return planAndApply(cmd, opts, nodeYes, nodeDryRun)
}
