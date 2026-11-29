// Package config loads and validates the declarative cluster configuration.
package config

import (
	"errors"
	"fmt"
	"io"
	"os"

	"gopkg.in/yaml.v3"
)

const (
	APIVersion = "momos.io/v1alpha1"
	Kind       = "Cluster"
)

type Cluster struct {
	APIVersion string     `yaml:"apiVersion"`
	Kind       string     `yaml:"kind"`
	Metadata   Metadata   `yaml:"metadata"`
	Provider   Provider   `yaml:"provider"`
	Network    Network    `yaml:"network"`
	Mirror     Mirror     `yaml:"mirror"`
	Kubernetes Kubernetes `yaml:"kubernetes"`
	Nodes      []Node     `yaml:"nodes"`
}

type Metadata struct {
	Name string `yaml:"name"`
}

type Provider struct {
	Type    string  `yaml:"type"`
	Proxmox Proxmox `yaml:"proxmox"`
}

type Proxmox struct {
	SSH           SSH      `yaml:"ssh"`
	ProxyJump     string   `yaml:"proxyJump"`
	Storage       string   `yaml:"storage,omitempty"`
	ImportStorage string   `yaml:"importStorage"`
	VMIDStart     int      `yaml:"vmidStart"`
	Template      Template `yaml:"template"`
}

type SSH struct {
	Host    string `yaml:"host"`
	Port    int    `yaml:"port"`
	User    string `yaml:"user"`
	KeyPath string `yaml:"keyPath,omitempty"`
}

type Template struct {
	Image    string `yaml:"image"`
	VMID     int    `yaml:"vmid"`
	OSFamily string `yaml:"osFamily"`
}

type Network struct {
	Bridge          string   `yaml:"bridge"`
	VLANTag         int      `yaml:"vlanTag,omitempty"`
	CIDR            string   `yaml:"cidr,omitempty"`
	Gateway         string   `yaml:"gateway,omitempty"`
	Nameservers     []string `yaml:"nameservers,omitempty"`
	SearchDomain    string   `yaml:"searchDomain,omitempty"`
	ControlPlaneVIP string   `yaml:"controlPlaneVIP,omitempty"`
	IPRange         string   `yaml:"ipRange,omitempty"`
}

type Mirror struct {
	Profile         string              `yaml:"profile"`
	TransferMode    string              `yaml:"transferMode"`
	AptMirror       string              `yaml:"aptMirror,omitempty"`
	K3sInstallURL   string              `yaml:"k3sInstallURL,omitempty"`
	K3sDownloadBase string              `yaml:"k3sDownloadBase,omitempty"`
	Registries      map[string]Registry `yaml:"registries,omitempty"`
}

type Registry struct {
	Endpoints []string `yaml:"endpoints"`
}

type Kubernetes struct {
	Engine          string       `yaml:"engine"`
	Version         string       `yaml:"version"`
	Token           string       `yaml:"token,omitempty"`
	Disable         []string     `yaml:"disable,omitempty"`
	ExtraServerArgs []string     `yaml:"extraServerArgs,omitempty"`
	ExtraAgentArgs  []string     `yaml:"extraAgentArgs,omitempty"`
	NodeDefaults    NodeDefaults `yaml:"nodeDefaults"`
}

type NodeDefaults struct {
	User              string   `yaml:"user"`
	SSHAuthorizedKeys []string `yaml:"sshAuthorizedKeys"`
	CPU               int      `yaml:"cpu"`
	MemoryMB          int      `yaml:"memoryMB"`
	DiskGB            int      `yaml:"diskGB"`
	DataDiskGB        int      `yaml:"dataDiskGB,omitempty"`
	DataDiskMountPath string   `yaml:"dataDiskMountPath,omitempty"`
}

type Node struct {
	Name              string            `yaml:"name"`
	Role              string            `yaml:"role"`
	IP                string            `yaml:"ip,omitempty"`
	PVENode           string            `yaml:"pveNode,omitempty"`
	CPU               int               `yaml:"cpu,omitempty"`
	MemoryMB          int               `yaml:"memoryMB,omitempty"`
	DiskGB            int               `yaml:"diskGB,omitempty"`
	DataDiskGB        int               `yaml:"dataDiskGB,omitempty"`
	DataDiskMountPath string            `yaml:"dataDiskMountPath,omitempty"`
	Labels            map[string]string `yaml:"labels,omitempty"`
	Taints            []string          `yaml:"taints,omitempty"`
}

func Load(path string) (*Cluster, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	cluster, err := Decode(file)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return cluster, nil
}

func Decode(reader io.Reader) (*Cluster, error) {
	decoder := yaml.NewDecoder(reader)
	decoder.KnownFields(true)
	var cluster Cluster
	if err := decoder.Decode(&cluster); err != nil {
		return nil, fmt.Errorf("decode Cluster: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("expected a single YAML document")
	}
	cluster.Defaults()
	if err := cluster.ValidateStatic(); err != nil {
		return nil, err
	}
	return &cluster, nil
}

// Defaults leaves API identity and infrastructure discovery fields for the caller.
func (c *Cluster) Defaults() {
	pve := &c.Provider.Proxmox
	setDefault(&c.Provider.Type, "proxmox")
	setDefault(&pve.SSH.Port, 22)
	setDefault(&pve.SSH.User, "root")
	setDefault(&pve.ProxyJump, "auto")
	setDefault(&pve.ImportStorage, "local")
	setDefault(&pve.VMIDStart, 200)
	setDefault(&pve.Template.Image, "debian-12")
	setDefault(&pve.Template.VMID, 9000)
	setDefault(&pve.Template.OSFamily, "debian")
	setDefault(&c.Network.Bridge, "vmbr0")
	setDefault(&c.Mirror.Profile, "cn")
	setDefault(&c.Mirror.TransferMode, "auto")
	setDefault(&c.Kubernetes.Engine, "k3s")
	setDefault(&c.Kubernetes.Version, "v1.32.3+k3s1")
	nodes := &c.Kubernetes.NodeDefaults
	setDefault(&nodes.User, "momos")
	if nodes.SSHAuthorizedKeys == nil {
		nodes.SSHAuthorizedKeys = []string{"~/.ssh/id_ed25519.pub"}
	}
	setDefault(&nodes.CPU, 4)
	setDefault(&nodes.MemoryMB, 8192)
	setDefault(&nodes.DiskGB, 50)
	for i := range c.Nodes {
		node := &c.Nodes[i]
		setDefault(&node.CPU, nodes.CPU)
		setDefault(&node.MemoryMB, nodes.MemoryMB)
		setDefault(&node.DiskGB, nodes.DiskGB)
		setDefault(&node.DataDiskGB, nodes.DataDiskGB)
		setDefault(&node.DataDiskMountPath, nodes.DataDiskMountPath)
		if node.DataDiskGB > 0 {
			setDefault(&node.DataDiskMountPath, "/mnt/data")
		}
	}
}

func setDefault[T comparable](value *T, fallback T) {
	var zero T
	if *value == zero {
		*value = fallback
	}
}
