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
	Type    string `json:"type"`
	Status  string `json:"status"`
	Message string `json:"message"`
}

func (c condition) describe() string {
	switch {
	case c.Message != "":
		return c.Message
	case c.Status == "":
		return "condition missing"
	default:
		return "status " + c.Status
	}
}

type conditions []condition

func (cs conditions) find(typ string) condition {
	for _, c := range cs {
		if c.Type == typ {
			return c
		}
	}
	return condition{}
}

func (cs conditions) status(typ string) string { return cs.find(typ).Status }

func (cs conditions) settled() bool {
	return cs.status("Available") == statusTrue && cs.status("Progressing") == statusFalse &&
		cs.status("Degraded") == statusFalse
}

func (cs conditions) unsettled() bool {
	return cs.status("Available") != statusTrue || cs.status("Degraded") == statusTrue || cs.status("Progressing") == statusTrue
}

// object is the slice of a pod, ClusterOperator or Etcd the health readers
// consume.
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

// ClusterVersion reads clusterversion/version's desired version and whether it
// is Available; one not created yet is empty and unavailable.
func (c *OC) ClusterVersion(ctx context.Context) (version string, available bool, err error) {
	var cv struct {
		Status struct {
			Desired struct {
				Version string `json:"version"`
			} `json:"desired"`
			Conditions conditions `json:"conditions"`
		} `json:"status"`
	}
	if err := c.GetJSON(ctx, &cv, "clusterversion", "version", "--ignore-not-found"); err != nil {
		return "", false, fmt.Errorf("read clusterversion: %w", err)
	}
	return cv.Status.Desired.Version, cv.Status.Conditions.status("Available") == statusTrue, nil
}

// ClusterVersionAvailable reports whether clusterversion/version is Available.
func (c *OC) ClusterVersionAvailable(ctx context.Context) (bool, error) {
	_, available, err := c.ClusterVersion(ctx)
	return available, err
}

// ImageRegistryRemoved reports whether the image registry operator's config
// has managementState Removed.
func (c *OC) ImageRegistryRemoved(ctx context.Context) (bool, error) {
	var cfg struct {
		Spec struct {
			ManagementState string `json:"managementState"`
		} `json:"spec"`
	}
	if err := c.GetJSON(ctx, &cfg, "configs.imageregistry.operator.openshift.io", "cluster"); err != nil {
		return false, fmt.Errorf("read imageregistry config: %w", err)
	}
	return cfg.Spec.ManagementState == "Removed", nil
}

// DefaultStorageClass names the StorageClass annotated as the default, or ""
// when none is.
func (c *OC) DefaultStorageClass(ctx context.Context) (string, error) {
	var scs struct {
		Items []struct {
			Metadata struct {
				Name        string            `json:"name"`
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
		} `json:"items"`
	}
	if err := c.GetJSON(ctx, &scs, "storageclasses"); err != nil {
		return "", fmt.Errorf("list storageclasses: %w", err)
	}
	for _, sc := range scs.Items {
		if sc.Metadata.Annotations["storageclass.kubernetes.io/is-default-class"] == "true" {
			return sc.Metadata.Name, nil
		}
	}
	return "", nil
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
	nodes, err := c.Nodes(ctx)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, n := range nodes {
		if !n.Ready {
			names = append(names, n.Name)
		}
	}
	return names, nil
}
