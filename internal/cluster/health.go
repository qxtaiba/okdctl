package cluster

import (
	"context"
	"fmt"
	"strings"
)

const (
	controllerNamespace = "assisted-installer"
	controllerPrefix    = "assisted-installer-controller"
	statusTrue          = "True"
	statusFalse         = "False"
)

type condition struct {
	Type   string `json:"type"`
	Status string `json:"status"`
}

type conditions []condition

func (cs conditions) status(typ string) string {
	for _, c := range cs {
		if c.Type == typ {
			return c.Status
		}
	}
	return ""
}

func (cs conditions) settled() bool {
	return cs.status("Available") == statusTrue && cs.status("Progressing") == statusFalse &&
		cs.status("Degraded") == statusFalse
}

func (cs conditions) unsettled() bool {
	return cs.status("Available") != statusTrue || cs.status("Degraded") == statusTrue || cs.status("Progressing") == statusTrue
}

// object is the slice of a pod, node, ClusterOperator or ClusterVersion the
// health readers consume.
type object struct {
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Status struct {
		Phase      string     `json:"phase"`
		Conditions conditions `json:"conditions"`
	} `json:"status"`
}

type list struct {
	Items []object `json:"items"`
}

// ControllerRunning reports whether an assisted-installer-controller pod is
// Pending or Running, in which case it still approves CSRs itself.
func (c *OC) ControllerRunning(ctx context.Context) (bool, error) {
	var pods list
	if err := c.GetJSON(ctx, &pods, "pods", "-n", controllerNamespace); err != nil {
		return false, fmt.Errorf("list %s pods: %w", controllerNamespace, err)
	}
	for _, p := range pods.Items {
		if strings.HasPrefix(p.Metadata.Name, controllerPrefix) && (p.Status.Phase == "Pending" || p.Status.Phase == "Running") {
			return true, nil
		}
	}
	return false, nil
}

// BootstrapComplete reports whether kube-system/bootstrap says status complete;
// a missing configmap is not complete.
func (c *OC) BootstrapComplete(ctx context.Context) (bool, error) {
	var cm struct {
		Data struct {
			Status string `json:"status"`
		} `json:"data"`
	}
	if err := c.GetJSON(ctx, &cm, "configmap", "bootstrap", "-n", "kube-system", "--ignore-not-found"); err != nil {
		return false, fmt.Errorf("read bootstrap configmap: %w", err)
	}
	return cm.Data.Status == "complete", nil
}

// ClusterVersionAvailable reports whether clusterversion/version is Available.
func (c *OC) ClusterVersionAvailable(ctx context.Context) (bool, error) {
	var cv object
	if err := c.GetJSON(ctx, &cv, "clusterversion", "version", "--ignore-not-found"); err != nil {
		return false, fmt.Errorf("read clusterversion: %w", err)
	}
	return cv.Status.Conditions.status("Available") == statusTrue, nil
}

// UnsettledOperators names the ClusterOperators that are not Available, or
// are Degraded or Progressing.
func (c *OC) UnsettledOperators(ctx context.Context) ([]string, error) {
	var cos list
	if err := c.GetJSON(ctx, &cos, "clusteroperators"); err != nil {
		return nil, fmt.Errorf("list clusteroperators: %w", err)
	}
	var names []string
	for _, co := range cos.Items {
		if co.Status.Conditions.unsettled() {
			names = append(names, co.Metadata.Name)
		}
	}
	return names, nil
}

// OperatorSettled reports whether the named ClusterOperator is Available and
// neither Progressing nor Degraded; one not created yet is not settled.
func (c *OC) OperatorSettled(ctx context.Context, name string) (bool, error) {
	var co object
	if err := c.GetJSON(ctx, &co, "clusteroperator", name, "--ignore-not-found"); err != nil {
		return false, fmt.Errorf("read clusteroperator %s: %w", name, err)
	}
	return co.Status.Conditions.settled(), nil
}

// NodesNotReady names the nodes whose Ready condition is not True.
func (c *OC) NodesNotReady(ctx context.Context) ([]string, error) {
	var nodes list
	if err := c.GetJSON(ctx, &nodes, "nodes"); err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	var names []string
	for _, n := range nodes.Items {
		if n.Status.Conditions.status("Ready") != statusTrue {
			names = append(names, n.Metadata.Name)
		}
	}
	return names, nil
}
