package agent

import (
	"errors"
	"fmt"
	"net/netip"
	"strconv"

	"sigs.k8s.io/yaml"

	"github.com/qxtaiba/okdctl/internal/config"
	"github.com/qxtaiba/okdctl/internal/model"
)

const nicName = "eth0"

// RenderInput is what Render needs: the config, its built inventory and the
// two secrets the installer embeds verbatim.
type RenderInput struct {
	Cfg        *config.Config
	Inv        *model.Inventory
	PullSecret []byte
	SSHKey     []byte
}

// Rendered holds the two installer input files as YAML.
type Rendered struct {
	InstallConfig []byte
	AgentConfig   []byte
}

type installConfig struct {
	APIVersion   string            `json:"apiVersion"`
	BaseDomain   string            `json:"baseDomain"`
	Metadata     metadata          `json:"metadata"`
	Compute      []machinePool     `json:"compute"`
	ControlPlane machinePool       `json:"controlPlane"`
	Networking   installNetworking `json:"networking"`
	Platform     platform          `json:"platform"`
	PullSecret   string            `json:"pullSecret"`
	SSHKey       string            `json:"sshKey"`
}

type metadata struct {
	Name string `json:"name"`
}

type machinePool struct {
	Name     string `json:"name"`
	Replicas int    `json:"replicas"`
}

type installNetworking struct {
	NetworkType    string           `json:"networkType"`
	ClusterNetwork []clusterNetwork `json:"clusterNetwork"`
	ServiceNetwork []string         `json:"serviceNetwork"`
	MachineNetwork []cidr           `json:"machineNetwork"`
}

type clusterNetwork struct {
	CIDR       string `json:"cidr"`
	HostPrefix int    `json:"hostPrefix"`
}

type cidr struct {
	CIDR string `json:"cidr"`
}

type platform struct {
	Baremetal baremetal `json:"baremetal"`
}

type baremetal struct {
	APIVIPs     []string        `json:"apiVIPs"`
	IngressVIPs []string        `json:"ingressVIPs"`
	Hosts       []baremetalHost `json:"hosts"`
}

type baremetalHost struct {
	Name           string `json:"name"`
	Role           string `json:"role"`
	BootMACAddress string `json:"bootMACAddress"`
}

type agentConfig struct {
	APIVersion           string      `json:"apiVersion"`
	Kind                 string      `json:"kind"`
	Metadata             metadata    `json:"metadata"`
	RendezvousIP         string      `json:"rendezvousIP"`
	AdditionalNTPSources []string    `json:"additionalNTPSources,omitempty"`
	Hosts                []agentHost `json:"hosts"`
}

type agentHost struct {
	Hostname        string          `json:"hostname"`
	Role            string          `json:"role,omitempty"`
	Interfaces      []hostInterface `json:"interfaces"`
	RootDeviceHints rootDeviceHints `json:"rootDeviceHints"`
	NetworkConfig   nmstate         `json:"networkConfig"`
}

type hostInterface struct {
	Name       string `json:"name"`
	MACAddress string `json:"macAddress"`
}

type rootDeviceHints struct {
	SerialNumber string `json:"serialNumber"`
}

type nmstate struct {
	Interfaces  []nmInterface `json:"interfaces"`
	DNSResolver nmDNSResolver `json:"dns-resolver"`
	Routes      nmRoutes      `json:"routes"`
}

type nmInterface struct {
	Name       string  `json:"name"`
	Type       string  `json:"type"`
	State      string  `json:"state"`
	MACAddress string  `json:"mac-address,omitempty"`
	VLAN       *nmVLAN `json:"vlan,omitempty"`
	IPv4       nmIPv4  `json:"ipv4"`
	IPv6       nmIPv6  `json:"ipv6"`
}

type nmVLAN struct {
	BaseIface string `json:"base-iface"`
	ID        int    `json:"id"`
}

// nmIPv4 renders dhcp: false only beside an address; DHCP is a pointer so
// omitempty drops it on the disabled interface instead of the false value.
type nmIPv4 struct {
	Enabled bool        `json:"enabled"`
	DHCP    *bool       `json:"dhcp,omitempty"`
	Address []nmAddress `json:"address,omitempty"`
}

type nmIPv6 struct {
	Enabled bool `json:"enabled"`
}

type nmAddress struct {
	IP           string `json:"ip"`
	PrefixLength int    `json:"prefix-length"`
}

type nmDNSResolver struct {
	Config nmDNSConfig `json:"config"`
}

type nmDNSConfig struct {
	Server []string `json:"server"`
}

type nmRoutes struct {
	Config []nmRoute `json:"config"`
}

type nmRoute struct {
	Destination      string `json:"destination"`
	NextHopAddress   string `json:"next-hop-address"`
	NextHopInterface string `json:"next-hop-interface"`
}

// Render marshals install-config.yaml and agent-config.yaml for the agent
// installer from in; the rendezvous host is master0.
func Render(in *RenderInput) (Rendered, error) {
	masters := in.Inv.Masters()
	if len(masters) == 0 {
		return Rendered{}, errors.New("inventory has no master")
	}
	machine, err := netip.ParsePrefix(in.Cfg.Networking.MachineCIDR)
	if err != nil {
		return Rendered{}, fmt.Errorf("parse machine_cidr: %w", err)
	}
	install, err := yaml.Marshal(installConfigFor(in))
	if err != nil {
		return Rendered{}, fmt.Errorf("marshal install-config: %w", err)
	}
	agent, err := yaml.Marshal(agentConfigFor(in, masters[0].IP, machine.Bits()))
	if err != nil {
		return Rendered{}, fmt.Errorf("marshal agent-config: %w", err)
	}
	return Rendered{InstallConfig: install, AgentConfig: agent}, nil
}

func installConfigFor(in *RenderInput) installConfig {
	net := &in.Cfg.Networking
	hosts := make([]baremetalHost, 0, len(in.Inv.Nodes))
	for i := range in.Inv.Nodes {
		n := &in.Inv.Nodes[i]
		hosts = append(hosts, baremetalHost{Name: n.Name, Role: string(n.Role), BootMACAddress: n.MAC})
	}
	return installConfig{
		APIVersion:   "v1",
		BaseDomain:   in.Cfg.Cluster.Domain,
		Metadata:     metadata{Name: in.Cfg.Cluster.Name},
		Compute:      []machinePool{{Name: "worker", Replicas: len(in.Inv.Workers())}},
		ControlPlane: machinePool{Name: "master", Replicas: len(in.Inv.Masters())},
		Networking: installNetworking{
			NetworkType:    "OVNKubernetes",
			ClusterNetwork: []clusterNetwork{{CIDR: net.PodCIDR, HostPrefix: net.HostPrefix}},
			ServiceNetwork: []string{net.ServiceCIDR},
			MachineNetwork: []cidr{{CIDR: net.MachineCIDR}},
		},
		Platform: platform{Baremetal: baremetal{
			APIVIPs:     []string{in.Inv.APIVIP.String()},
			IngressVIPs: []string{in.Inv.IngressVIP.String()},
			Hosts:       hosts,
		}},
		PullSecret: string(in.PullSecret),
		SSHKey:     string(in.SSHKey),
	}
}

func agentConfigFor(in *RenderInput, rendezvous netip.Addr, prefixLen int) agentConfig {
	hosts := make([]agentHost, 0, len(in.Inv.Nodes))
	for i := range in.Inv.Nodes {
		n := &in.Inv.Nodes[i]
		hosts = append(hosts, agentHost{
			Hostname:        n.Name,
			Role:            string(n.Role),
			Interfaces:      []hostInterface{{Name: nicName, MACAddress: n.MAC}},
			RootDeviceHints: rootDeviceHints{SerialNumber: n.Disks[0].Serial},
			NetworkConfig:   nmstateFor(in.Cfg, n, prefixLen),
		})
	}
	return agentConfig{
		APIVersion:           "v1beta1",
		Kind:                 "AgentConfig",
		Metadata:             metadata{Name: in.Cfg.Cluster.Name},
		RendezvousIP:         rendezvous.String(),
		AdditionalNTPSources: in.Cfg.Networking.NTP,
		Hosts:                hosts,
	}
}

func nmstateFor(cfg *config.Config, n *model.NodeSpec, prefixLen int) nmstate {
	addressed := nmIPv4{
		Enabled: true,
		DHCP:    new(false),
		Address: []nmAddress{{IP: n.IP.String(), PrefixLength: prefixLen}},
	}
	nic := nmInterface{Name: nicName, Type: "ethernet", State: "up", MACAddress: n.MAC, IPv4: addressed}
	ifaces := []nmInterface{nic}
	routeIface := nicName
	if vlan := cfg.Provider.Proxmox.VLAN; vlan != 0 {
		routeIface = nicName + "." + strconv.Itoa(vlan)
		ifaces[0].IPv4 = nmIPv4{}
		ifaces = append(ifaces, nmInterface{
			Name: routeIface, Type: "vlan", State: "up",
			VLAN: &nmVLAN{BaseIface: nicName, ID: vlan},
			IPv4: addressed,
		})
	}
	return nmstate{
		Interfaces:  ifaces,
		DNSResolver: nmDNSResolver{Config: nmDNSConfig{Server: cfg.Networking.DNS}},
		Routes: nmRoutes{Config: []nmRoute{{
			Destination:      "0.0.0.0/0",
			NextHopAddress:   cfg.Networking.Gateway,
			NextHopInterface: routeIface,
		}}},
	}
}
