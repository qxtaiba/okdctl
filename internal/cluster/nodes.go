package cluster

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/qxtaiba/okdctl/internal/executor"
)

const rolePrefix = "node-role.kubernetes.io/"

// Node is the slice of a Kubernetes Node the engine joins with the model.
type Node struct {
	Name           string
	Ready          bool
	Unschedulable  bool
	Roles          []string // from node-role.kubernetes.io/<role> labels, sorted
	InternalIP     string
	KubeletVersion string
}

type nodeObject struct {
	Metadata struct {
		Name   string            `json:"name"`
		Labels map[string]string `json:"labels"`
	} `json:"metadata"`
	Spec struct {
		Unschedulable bool `json:"unschedulable"`
	} `json:"spec"`
	Status struct {
		Addresses []struct {
			Type, Address string
		} `json:"addresses"`
		Conditions conditions `json:"conditions"`
		NodeInfo   struct {
			KubeletVersion string `json:"kubeletVersion"`
		} `json:"nodeInfo"`
	} `json:"status"`
}

func (o *nodeObject) node() Node {
	n := Node{
		Name:           o.Metadata.Name,
		Ready:          o.Status.Conditions.status("Ready") == statusTrue,
		Unschedulable:  o.Spec.Unschedulable,
		KubeletVersion: o.Status.NodeInfo.KubeletVersion,
	}
	for key := range o.Metadata.Labels {
		if role, ok := strings.CutPrefix(key, rolePrefix); ok {
			n.Roles = append(n.Roles, role)
		}
	}
	slices.Sort(n.Roles)
	for _, a := range o.Status.Addresses {
		if a.Type == "InternalIP" {
			n.InternalIP = a.Address
			break
		}
	}
	return n
}

// Nodes lists the cluster's nodes in API order.
func (c *OC) Nodes(ctx context.Context) ([]Node, error) {
	var nodes struct {
		Items []nodeObject `json:"items"`
	}
	if err := c.GetJSON(ctx, &nodes, "nodes"); err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	out := make([]Node, 0, len(nodes.Items))
	for i := range nodes.Items {
		out = append(out, nodes.Items[i].node())
	}
	return out, nil
}

// Cordon marks the node unschedulable.
func (c *OC) Cordon(ctx context.Context, node string) error {
	if _, err := c.Run(ctx, "adm", "cordon", node); err != nil {
		return fmt.Errorf("cordon %s: %w", node, err)
	}
	return nil
}

// Uncordon marks the node schedulable again.
func (c *OC) Uncordon(ctx context.Context, node string) error {
	if _, err := c.Run(ctx, "adm", "uncordon", node); err != nil {
		return fmt.Errorf("uncordon %s: %w", node, err)
	}
	return nil
}

// Drain evicts the node's pods, streaming every oc line to progress (nil
// discards), and gives up after timeout.
func (c *OC) Drain(ctx context.Context, node string, timeout time.Duration, progress func(string)) error {
	var onLine func(executor.Line)
	if progress != nil {
		onLine = func(l executor.Line) { progress(l.Text) }
	}
	argv := c.argv("adm", "drain", node, "--ignore-daemonsets", "--delete-emptydir-data", "--timeout="+timeout.String())
	proc, err := c.Ex.Start(ctx, onLine, c.Bin, argv...)
	if err != nil {
		return fmt.Errorf("drain %s: %w", node, err)
	}
	if _, err := exitErr(proc.Wait()); err != nil {
		return fmt.Errorf("drain %s: %w", node, err)
	}
	return nil
}

// DeleteNode removes the Node object and succeeds when it is already gone.
func (c *OC) DeleteNode(ctx context.Context, node string) error {
	return c.Delete(ctx, "node", node)
}

// Poweroff shuts the node down through a debug pod; the node dies under the
// command, so a non-zero exit is success and only other failures return.
func (c *OC) Poweroff(ctx context.Context, node string) error {
	_, err := c.Run(ctx, "debug", "node/"+node, "-q", "--", "chroot", "/host", "shutdown", "-h", "now")
	var exitErr *executor.ExitError
	if err == nil || errors.As(err, &exitErr) {
		return nil
	}
	return fmt.Errorf("poweroff %s: %w", node, err)
}
