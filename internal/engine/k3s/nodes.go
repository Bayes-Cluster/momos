package k3s

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/Bayes-Cluster/momos/internal/engine"
	"github.com/Bayes-Cluster/momos/internal/transport"
	"gopkg.in/yaml.v3"
)

const (
	kubectl          = "sudo -n k3s kubectl"
	etcdRole         = "node-role.kubernetes.io/etcd"
	controlPlaneRole = "node-role.kubernetes.io/control-plane"
	etcdName         = "etcd.k3s.cattle.io/node-name"
	etcdRemovedName  = "etcd.k3s.cattle.io/removed-node-name"
)

type k8sNode struct {
	Metadata struct {
		Name        string
		Labels      map[string]string
		Annotations map[string]string
	}
	Status struct {
		Conditions []struct{ Type, Status string }
		Addresses  []struct{ Type, Address string }
		NodeInfo   struct{ KubeletVersion string }
	}
}

func (n k8sNode) ready() bool {
	for _, condition := range n.Status.Conditions {
		if condition.Type == "Ready" {
			return condition.Status == "True"
		}
	}
	return false
}

func (n k8sNode) isEtcd() bool {
	_, ok := n.Metadata.Labels[etcdRole]
	return ok
}

func (n k8sNode) server() bool {
	labels := n.Metadata.Labels
	_, controlPlane := labels[controlPlaneRole]
	_, master := labels["node-role.kubernetes.io/master"]
	return controlPlane || master || n.isEtcd()
}

func listNodes(ctx context.Context, host transport.Runner) ([]k8sNode, error) {
	result, err := checked(ctx, host, "list Kubernetes nodes", kubectl+" get nodes -o json")
	if err != nil {
		return nil, err
	}
	var list struct{ Items []k8sNode }
	if err := json.Unmarshal([]byte(result.Stdout), &list); err != nil {
		return nil, fmt.Errorf("decode Kubernetes nodes: %w", err)
	}
	if list.Items == nil {
		return nil, fmt.Errorf("invalid Kubernetes node list: items is missing")
	}
	return list.Items, nil
}

func (*Engine) GetNodeStatuses(ctx context.Context, host transport.Runner) ([]engine.NodeStatus, error) {
	nodes, err := listNodes(ctx, host)
	if err != nil {
		return nil, err
	}
	statuses := make([]engine.NodeStatus, 0, len(nodes))
	for _, node := range nodes {
		status := engine.NodeStatus{Name: node.Metadata.Name, Role: "agent", Version: node.Status.NodeInfo.KubeletVersion, Ready: node.ready()}
		if node.server() {
			status.Role = "server"
		}
		for _, address := range node.Status.Addresses {
			if address.Type == "InternalIP" {
				status.IP = address.Address
				break
			}
		}
		statuses = append(statuses, status)
	}
	sort.Slice(statuses, func(i, j int) bool { return statuses[i].Name < statuses[j].Name })
	return statuses, nil
}

func (*Engine) DrainAndRemoveNode(ctx context.Context, host transport.Runner, nodeName string, isServer bool) error {
	nodes, err := listNodes(ctx, host)
	if err != nil {
		return err
	}
	var target *k8sNode
	var healthyServers, healthyMembers int
	for i := range nodes {
		node := &nodes[i]
		if node.Metadata.Name == nodeName {
			target = node
			continue
		}
		if node.ready() && node.server() && node.Metadata.Annotations[etcdRemovedName] == "" {
			healthyServers++
			if node.isEtcd() {
				healthyMembers++
			}
		}
	}
	if isServer && healthyServers == 0 {
		return fmt.Errorf("cannot remove server %q without a surviving ready server", nodeName)
	}
	if target == nil {
		return nil
	}
	if !isServer && target.server() {
		return fmt.Errorf("node %q is a server in Kubernetes; refusing agent removal", nodeName)
	}
	if target.isEtcd() && healthyMembers == 0 {
		return fmt.Errorf("cannot remove etcd member %q without a surviving ready member", nodeName)
	}
	name := quote(nodeName)
	if _, err := checked(ctx, host, "drain "+nodeName, kubectl+" drain --ignore-daemonsets --delete-emptydir-data --timeout=180s -- "+name); err != nil {
		return err
	}
	if target.isEtcd() && target.Metadata.Annotations[etcdRemovedName] == "" {
		member := target.Metadata.Annotations[etcdName]
		if member == "" {
			return fmt.Errorf("cannot verify etcd member removal for %q without its etcd node name", nodeName)
		}
		if _, err := checked(ctx, host, "request etcd member removal", kubectl+" annotate node --overwrite "+name+" etcd.k3s.cattle.io/remove=true"); err != nil {
			return err
		}
		// The managed etcd controller sets this annotation after the removal commits.
		condition := `--for=jsonpath={.metadata.annotations.etcd\.k3s\.cattle\.io/removed-node-name}=` + member
		if _, err := checked(ctx, host, "wait for etcd member removal", kubectl+" wait --timeout=120s "+quote(condition)+" node/"+name); err != nil {
			return err
		}
	}
	_, err = checked(ctx, host, "delete Kubernetes node "+nodeName, kubectl+" delete node --ignore-not-found -- "+name)
	return err
}

func (*Engine) FetchKubeconfig(ctx context.Context, host transport.Runner, serverEndpoint, clusterName string) ([]byte, error) {
	endpoint, err := normalizeEndpoint(serverEndpoint)
	if err != nil {
		return nil, err
	}
	if clusterName == "" {
		return nil, fmt.Errorf("kubeconfig cluster name is required")
	}
	result, err := checked(ctx, host, "read kubeconfig", "sudo -n cat /etc/rancher/k3s/k3s.yaml")
	if err != nil {
		return nil, err
	}
	var cfg struct {
		Current  string           `yaml:"current-context"`
		Clusters []map[string]any `yaml:"clusters"`
		Contexts []map[string]any `yaml:"contexts"`
		Other    map[string]any   `yaml:",inline"`
	}
	if err := yaml.Unmarshal([]byte(result.Stdout), &cfg); err != nil {
		return nil, fmt.Errorf("decode kubeconfig: %w", err)
	}
	var current map[string]any
	for _, entry := range cfg.Contexts {
		if entry["name"] == cfg.Current {
			current, _ = entry["context"].(map[string]any)
			entry["name"] = clusterName
		} else if entry["name"] == clusterName {
			return nil, fmt.Errorf("kubeconfig already contains context %q", clusterName)
		}
	}
	originalCluster, _ := current["cluster"].(string)
	if strings.TrimSpace(originalCluster) == "" {
		return nil, fmt.Errorf("kubeconfig current context %q does not reference a cluster", cfg.Current)
	}
	var found bool
	for _, entry := range cfg.Clusters {
		if entry["name"] == originalCluster {
			details, ok := entry["cluster"].(map[string]any)
			if !ok {
				return nil, fmt.Errorf("invalid kubeconfig cluster %q", originalCluster)
			}
			details["server"] = endpoint
			entry["name"] = clusterName
			found = true
		} else if entry["name"] == clusterName {
			return nil, fmt.Errorf("kubeconfig already contains cluster %q", clusterName)
		}
	}
	if !found {
		return nil, fmt.Errorf("kubeconfig cluster %q was not found", originalCluster)
	}
	for _, entry := range cfg.Contexts {
		if details, ok := entry["context"].(map[string]any); ok && details["cluster"] == originalCluster {
			details["cluster"] = clusterName
		}
	}
	cfg.Current = clusterName
	return yaml.Marshal(cfg)
}
