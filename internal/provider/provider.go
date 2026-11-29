package provider

import (
	"context"

	"github.com/Bayes-Cluster/momos/internal/transport"
)

type InfraProvider interface {
	Name() string
	Inspect(context.Context) (*InfraSnapshot, error)
	CheckIPConflicts(context.Context, []string, string) ([]IPConflict, error)
	EnsureTemplate(context.Context, TemplateSpec) (*TemplateInfo, error)
	ListClusterMachines(context.Context, string) ([]Machine, error)
	CreateMachine(context.Context, MachineSpec) (*Machine, error)
	DeleteMachine(context.Context, Machine) error
	DeleteTemplate(context.Context, int) error
	DialMachine(context.Context, Machine, MachineSSHConfig) (transport.Runner, error)
}

type InfraSnapshot struct {
	EntryNode     string
	Nodes         []Host
	Storages      []Storage
	Bridges       map[string]Bridge
	Images        []Image
	VMIDs         map[int]bool
	DiskAvailable uint64
}

type Host struct {
	Name, Arch      string
	Online          bool
	CPU             int
	MemoryAvailable uint64
}

type Bridge struct {
	CIDR, Gateway, SearchDomain string
	Nameservers                 []string
}

type Storage struct {
	Name, Node, Type, Path, Pool string
	ImportPath                   string
	Content                      []string
	Shared, Available            bool
	Free                         uint64
}

type Image struct{ Volume, Node string }

type IPConflict struct {
	IP, Source string
	VMID       int
}

type TemplateSpec struct {
	VMID                                            int
	Image, OSFamily, Storage, ImportStorage, Bridge string
}

type TemplateInfo struct {
	VMID      int
	Node      string
	DiskBytes uint64
	Shared    bool
	Spec      TemplateSpec
}

type Machine struct {
	VMID       int    `json:"vmid"`
	PVENode    string `json:"pveNode"`
	Cluster    string `json:"cluster"`
	Name       string `json:"name"`
	Role       string `json:"role"`
	IP         string `json:"ip"`
	Status     string `json:"vmStatus"`
	CPU        int    `json:"cpu"`
	MemoryMB   int    `json:"memoryMB"`
	DiskGB     int    `json:"diskGB"`
	DataDiskGB int    `json:"dataDiskGB,omitempty"`
}

type MachineSpec struct {
	Machine
	Template                   TemplateInfo
	VMIDStart, Prefix, VLANTag int
	Bridge, Gateway, User      string
	SearchDomain               string
	Nameservers                []string
	PublicKeys                 []byte
}

type MachineSSHConfig struct {
	User, KeyPath, ProxyJump string
}
