package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/qxtaiba/okdctl/internal/workspace"
)

const rendezvousTimeout = 10 * time.Second

// HostStatus is one host's row from the rendezvous cluster report.
type HostStatus struct {
	Name, Status, StatusInfo, Stage string
	Percent                         int
	Bootstrap                       bool
	MACs                            []string
}

// ClusterStatus is the installing cluster as the rendezvous host reports it.
type ClusterStatus struct {
	ID, Status, StatusInfo string
	Hosts                  []HostStatus
}

// Rendezvous reads the assisted-service REST API on the rendezvous host.
// The watcher token travels only in the Watcher-Authorization header and is
// never part of an error.
type Rendezvous struct {
	BaseURL string
	token   string
	HTTP    *http.Client
}

type redactedRendezvous struct{ BaseURL string }

// Redacted returns the non-secret fields, which logutil.RedactHandler logs in
// place of r.
func (r Rendezvous) Redacted() any { return redactedRendezvous{BaseURL: r.BaseURL} }

// String masks the token so %v and %s cannot leak it.
func (r Rendezvous) String() string { return fmt.Sprintf("%+v", r.Redacted()) }

// GoString mirrors String so %#v also masks the token.
func (r Rendezvous) GoString() string { return r.String() }

// OpenRendezvous reads rendezvousIP and the watcher token the installer left
// under the cluster directory.
func OpenRendezvous(root string) (*Rendezvous, error) {
	ipPath := filepath.Join(workspace.ClusterDir(root), "rendezvousIP")
	ip, err := os.ReadFile(ipPath)
	if err != nil {
		return nil, fmt.Errorf("read rendezvous ip: %w", err)
	}
	token, err := watcherToken(workspace.StateFilePath(root))
	if err != nil {
		return nil, err
	}
	return &Rendezvous{
		BaseURL: "http://" + strings.TrimSpace(string(ip)) + ":8090/api/assisted-install/v2",
		token:   token,
		HTTP:    &http.Client{Timeout: rendezvousTimeout},
	}, nil
}

func watcherToken(statePath string) (string, error) {
	data, err := os.ReadFile(statePath)
	if err != nil {
		return "", fmt.Errorf("read installer state: %w", err)
	}
	var state struct {
		Auth struct {
			WatcherAuthToken string
		} `json:"*gencrypto.AuthConfig"`
	}
	if err := json.Unmarshal(data, &state); err != nil {
		return "", fmt.Errorf("decode installer state %s: %w", statePath, err)
	}
	if state.Auth.WatcherAuthToken == "" {
		return "", fmt.Errorf("installer state %s: no WatcherAuthToken", statePath)
	}
	return state.Auth.WatcherAuthToken, nil
}

type rendezvousHost struct {
	RequestedHostname string `json:"requested_hostname"`
	Status            string `json:"status"`
	StatusInfo        string `json:"status_info"`
	Bootstrap         bool   `json:"bootstrap"`
	Progress          struct {
		CurrentStage           string `json:"current_stage"`
		InstallationPercentage int    `json:"installation_percentage"`
	} `json:"progress"`
	Inventory string `json:"inventory"`
}

type rendezvousCluster struct {
	ID         string           `json:"id"`
	Status     string           `json:"status"`
	StatusInfo string           `json:"status_info"`
	Hosts      []rendezvousHost `json:"hosts"`
}

// Cluster fetches GET /clusters and maps the single installing cluster.
func (r *Rendezvous) Cluster(ctx context.Context) (ClusterStatus, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.BaseURL+"/clusters", http.NoBody)
	if err != nil {
		return ClusterStatus{}, fmt.Errorf("rendezvous: build request: %w", err)
	}
	req.Header.Set("Watcher-Authorization", r.token)
	resp, err := r.HTTP.Do(req)
	if err != nil {
		return ClusterStatus{}, fmt.Errorf("rendezvous: GET /clusters: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return ClusterStatus{}, fmt.Errorf("rendezvous: GET /clusters: status %d", resp.StatusCode)
	}
	var clusters []rendezvousCluster
	if err := json.NewDecoder(resp.Body).Decode(&clusters); err != nil {
		return ClusterStatus{}, fmt.Errorf("rendezvous: decode clusters: %w", err)
	}
	if len(clusters) != 1 {
		return ClusterStatus{}, fmt.Errorf("rendezvous: GET /clusters: %d clusters, want 1", len(clusters))
	}
	return mapCluster(clusters[0])
}

func mapCluster(c rendezvousCluster) (ClusterStatus, error) {
	out := ClusterStatus{ID: c.ID, Status: c.Status, StatusInfo: c.StatusInfo}
	for _, h := range c.Hosts {
		macs, err := inventoryMACs(h.Inventory)
		if err != nil {
			return ClusterStatus{}, fmt.Errorf("rendezvous: decode inventory of %s: %w", h.RequestedHostname, err)
		}
		out.Hosts = append(out.Hosts, HostStatus{
			Name:       h.RequestedHostname,
			Status:     h.Status,
			StatusInfo: h.StatusInfo,
			Stage:      h.Progress.CurrentStage,
			Percent:    h.Progress.InstallationPercentage,
			Bootstrap:  h.Bootstrap,
			MACs:       macs,
		})
	}
	return out, nil
}

// inventoryMACs decodes the host inventory, which the API carries as a JSON
// string and leaves empty until the agent first reports.
func inventoryMACs(inventory string) ([]string, error) {
	if inventory == "" {
		return nil, nil
	}
	var inv struct {
		Interfaces []struct {
			MACAddress string `json:"mac_address"`
		} `json:"interfaces"`
	}
	if err := json.Unmarshal([]byte(inventory), &inv); err != nil {
		return nil, err
	}
	var macs []string
	for _, iface := range inv.Interfaces {
		if iface.MACAddress != "" {
			macs = append(macs, strings.ToLower(iface.MACAddress))
		}
	}
	return macs, nil
}
