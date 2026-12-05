package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/qxtaiba/okdctl/internal/executor"
)

// OC runs Bin with --kubeconfig Kubeconfig as the first arguments of every
// invocation; the credential never reaches the child's environment.
type OC struct {
	Bin, Kubeconfig string
	Ex              *executor.Executor
}

func (c *OC) argv(args ...string) []string {
	return append([]string{"--kubeconfig", c.Kubeconfig}, args...)
}

// Run executes oc with the given arguments; a non-zero exit returns an
// *executor.ExitError.
func (c *OC) Run(ctx context.Context, args ...string) (*executor.Result, error) {
	return exitErr(c.Ex.Run(ctx, c.Bin, c.argv(args...)...))
}

func exitErr(res *executor.Result, err error) (*executor.Result, error) {
	if err == nil && res.ExitCode != 0 {
		err = &executor.ExitError{Command: "oc", ExitCode: res.ExitCode, Stderr: res.Stderr}
	}
	return res, err
}

// GetJSON decodes oc get <args> -o json into out; an empty reply, as
// --ignore-not-found gives for a missing object, leaves out untouched.
func (c *OC) GetJSON(ctx context.Context, out any, args ...string) error {
	// Start, not Run: Result.Stdout keeps a 200-line tail and a -o json reply
	// runs far longer, so the full document is gathered from the line stream.
	var stdout strings.Builder
	onLine := func(l executor.Line) {
		if !l.Stderr {
			stdout.WriteString(l.Text)
			stdout.WriteByte('\n')
		}
	}
	proc, err := c.Ex.Start(ctx, onLine, c.Bin, c.argv(append(append([]string{"get"}, args...), "-o", "json")...)...)
	if err != nil {
		return err
	}
	if _, err := exitErr(proc.Wait()); err != nil {
		return err
	}
	if strings.TrimSpace(stdout.String()) == "" {
		return nil
	}
	if err := json.Unmarshal([]byte(stdout.String()), out); err != nil {
		return fmt.Errorf("decode %s: %w", strings.Join(args, " "), err)
	}
	return nil
}

// Apply server-side applies manifest from stdin.
func (c *OC) Apply(ctx context.Context, manifest []byte) error {
	argv := c.argv("apply", "--server-side", "-f", "-")
	if _, err := exitErr(c.Ex.RunWithStdin(ctx, string(manifest), c.Bin, argv...)); err != nil {
		return fmt.Errorf("apply manifest: %w", err)
	}
	return nil
}

// Patch merge-patches kind/name with the JSON patch.
func (c *OC) Patch(ctx context.Context, kind, name, patch string) error {
	if _, err := c.Run(ctx, "patch", kind, name, "--type", "merge", "-p", patch); err != nil {
		return fmt.Errorf("patch %s/%s: %w", kind, name, err)
	}
	return nil
}

// Delete removes kind/name and succeeds when it is already gone.
func (c *OC) Delete(ctx context.Context, kind, name string) error {
	if _, err := c.Run(ctx, "delete", kind, name, "--ignore-not-found"); err != nil {
		return fmt.Errorf("delete %s/%s: %w", kind, name, err)
	}
	return nil
}
