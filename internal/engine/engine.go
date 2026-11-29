package engine

import (
	"context"

	"github.com/Bayes-Cluster/momos/internal/transport"
)

type ClusterEngine interface {
	Name() string
	InitFirstServer(context.Context, transport.Runner, InitSpec) (*JoinInfo, error)
	ReadJoinInfo(context.Context, transport.Runner) (*JoinInfo, error)
	JoinServer(context.Context, transport.Runner, JoinSpec) error
	JoinAgent(context.Context, transport.Runner, JoinSpec) error
	DrainAndRemoveNode(context.Context, transport.Runner, string, bool) error
	GetNodeStatuses(context.Context, transport.Runner) ([]NodeStatus, error)
	FetchKubeconfig(context.Context, transport.Runner, string, string) ([]byte, error)
}

type NodeSpec struct {
	Name, IP string
	Labels   map[string]string
	Taints   []string
}

type InstallSpec struct {
	Version, Token, Profile, TransferMode, K3sInstallURL, K3sDownloadBase string
	Registries                                                            []byte
	Disable, ExtraServerArgs, ExtraAgentArgs                              []string
}

type InitSpec struct {
	NodeSpec
	InstallSpec
	ServerCount     int
	ControlPlaneVIP string
}

type JoinSpec struct {
	NodeSpec
	InstallSpec
	JoinInfo        JoinInfo
	ControlPlaneVIP string
}

type JoinInfo struct {
	ServerURL, Token string
}

type NodeStatus struct {
	Name    string `json:"name"`
	Role    string `json:"role"`
	Version string `json:"version"`
	IP      string `json:"ip"`
	Ready   bool   `json:"ready"`
}
