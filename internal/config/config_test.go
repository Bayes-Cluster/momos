package config

import (
	"crypto/ed25519"
	"crypto/rand"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

const minimalYAML = `apiVersion: momos.io/v1alpha1
kind: Cluster
metadata: {name: local-k3s}
provider:
  proxmox:
    ssh: {host: pve.example.test}
nodes:
  - {name: first, role: server, ip: 198.51.100.2}
`

func loadYAML(t *testing.T, contents string) (*Cluster, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cluster.yaml")
	if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
	return Load(path)
}

func TestLoadDefaults(t *testing.T) {
	cluster, err := loadYAML(t, minimalYAML)
	if err != nil {
		t.Fatal(err)
	}
	pve := cluster.Provider.Proxmox
	if cluster.Provider.Type != "proxmox" || pve.SSH.Port != 22 || pve.SSH.User != "root" ||
		pve.ProxyJump != "auto" || pve.ImportStorage != "local" || pve.VMIDStart != 200 ||
		pve.Template.VMID != 9000 || pve.Template.OSFamily != "debian" {
		t.Fatalf("unexpected PVE defaults: %+v", pve)
	}
	if cluster.Network.Bridge != "vmbr0" || cluster.Mirror.Profile != "cn" ||
		cluster.Mirror.TransferMode != "auto" || cluster.Kubernetes.Engine != "k3s" ||
		cluster.Kubernetes.Version != "v1.32.3+k3s1" || cluster.Kubernetes.NodeDefaults.User != "momos" {
		t.Fatalf("unexpected defaults: %+v", cluster)
	}
	node := cluster.Nodes[0]
	if node.CPU != 4 || node.MemoryMB != 8192 || node.DiskGB != 50 {
		t.Fatalf("unexpected node resources: %+v", node)
	}
	if !reflect.DeepEqual(cluster.Kubernetes.NodeDefaults.SSHAuthorizedKeys, []string{"~/.ssh/id_ed25519.pub"}) {
		t.Fatalf("unexpected default public keys: %v", cluster.Kubernetes.NodeDefaults.SSHAuthorizedKeys)
	}
}

func TestLoadRejectsInvalidConfig(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "missing.yaml")); !os.IsNotExist(err) {
		t.Fatalf("expected file-not-found error, got %v", err)
	}
	cases := map[string]struct {
		contents string
		want     string
	}{
		"unknown field":         {minimalYAML + "extra: true\n", "field extra"},
		"duplicate field":       {minimalYAML + "kind: Cluster\n", "already defined"},
		"extra document":        {minimalYAML + "---\nkind: Cluster\n", "single YAML document"},
		"missing Cluster kind":  {strings.Replace(minimalYAML, "kind: Cluster\n", "", 1), "kind"},
		"version":               {strings.Replace(minimalYAML, "v1alpha1", "v2", 1), "apiVersion"},
		"cluster name":          {strings.Replace(minimalYAML, "local-k3s", "Local-K3s", 1), "metadata.name"},
		"cluster name too long": {strings.Replace(minimalYAML, "local-k3s", strings.Repeat("a", 41), 1), "metadata.name"},
		"unknown provider":      {strings.Replace(minimalYAML, "  proxmox:", "  type: metal\n  proxmox:", 1), "provider.type"},
		"missing host":          {strings.Replace(minimalYAML, "host: pve.example.test", "port: 22", 1), "ssh.host"},
		"bad port":              {strings.Replace(minimalYAML, "host: pve.example.test", "host: pve.example.test, port: -1", 1), "ssh.port"},
		"bad SSH user":          {strings.Replace(minimalYAML, "host: pve.example.test", "host: pve.example.test, user: 'invalid user'", 1), "ssh.user"},
		"bad PVE node name":     {strings.Replace(minimalYAML, "role: server", "role: server, pveNode: '../node'", 1), "pveNode"},
		"invalid role":          {strings.Replace(minimalYAML, "role: server", "role: worker", 1), "role"},
		"missing server":        {strings.Replace(minimalYAML, "role: server", "role: agent", 1), "server"},
		"bad node name":         {strings.Replace(minimalYAML, "name: first", "name: a_b", 1), "name"},
		"duplicate node name":   {minimalYAML + "  - {name: first, role: agent, ip: 198.51.100.3}\n", "duplicate node name"},
		"duplicate node IP":     {minimalYAML + "  - {name: next, role: agent, ip: 198.51.100.2}\n", "duplicate IP"},
		"IPv6 node":             {strings.Replace(minimalYAML, "198.51.100.2", "2001:db8::1", 1), "IPv4"},
		"missing node IP":       {strings.Replace(minimalYAML, ", ip: 198.51.100.2", "", 1), "network.ipRange"},
		"invalid ip range":      {minimalYAML + "network: {ipRange: 198.51.100.5-198.51.100.2}\n", "ipRange"},
		"negative CPU":          {strings.Replace(minimalYAML, "role: server", "role: server, cpu: -1", 1), "cpu"},
		"invalid VLAN":          {minimalYAML + "network: {vlanTag: 4095}\n", "vlanTag"},
		"reserved engine":       {minimalYAML + "kubernetes: {engine: kubeadm}\n", "reserved"},
		"unsupported engine":    {minimalYAML + "kubernetes: {engine: other}\n", "kubernetes.engine"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := loadYAML(t, tc.contents); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected %q error, got %v", tc.want, err)
			}
		})
	}
}

func TestResolveNetworkInheritsAndAllocates(t *testing.T) {
	cluster, err := loadYAML(t, minimalYAML+`  - {name: second, role: agent}
  - {name: third, role: agent}
network:
  controlPlaneVIP: 198.51.100.3
  ipRange: 198.51.100.0-198.51.100.7
  searchDomain: custom.example
`)
	if err != nil {
		t.Fatal(err)
	}
	bridge := BridgeSnapshot{
		CIDR: "198.51.100.4/29", Gateway: "198.51.100.1",
		Nameservers: []string{"203.0.113.5", "2001:db8::53"}, SearchDomain: "inherited.example",
	}
	if err := cluster.ResolveNetwork(bridge); err != nil {
		t.Fatal(err)
	}
	network := cluster.Network
	if network.CIDR != "198.51.100.0/29" || network.Gateway != "198.51.100.1" ||
		network.SearchDomain != "custom.example" || !reflect.DeepEqual(network.Nameservers, bridge.Nameservers) {
		t.Fatalf("unexpected resolved network: %+v", network)
	}
	if cluster.Nodes[0].IP != "198.51.100.2" || cluster.Nodes[1].IP != "198.51.100.4" || cluster.Nodes[2].IP != "198.51.100.5" {
		t.Fatalf("unexpected assigned addresses: %+v", cluster.Nodes)
	}
	bridge.Nameservers[0] = "203.0.113.10"
	if network.Nameservers[0] != "203.0.113.5" {
		t.Fatal("resolved nameservers share storage with snapshot")
	}
}

func TestResolveNetworkRejectsInvalidAddresses(t *testing.T) {
	cases := []struct{ cidr, gw, vip, nodeIP, ipRange, want string }{
		{"", "", "", "198.51.100.2", "", "network.cidr"},
		{"198.51.100.0/29", "198.51.100.9", "", "198.51.100.2", "", "gateway"},
		{"198.51.100.0/29", "198.51.100.1", "", "198.51.100.1", "", "gateway"},
		{"198.51.100.0/29", "198.51.100.1", "", "198.51.100.0", "", "network address"},
		{"198.51.100.0/29", "198.51.100.1", "", "198.51.100.7", "", "broadcast"},
		{"198.51.100.0/29", "198.51.100.1", "198.51.100.2", "198.51.100.2", "", "controlPlaneVIP"},
		{"198.51.100.0/29", "198.51.100.1", "198.51.100.1", "198.51.100.2", "", "gateway"},
		{"198.51.100.0/29", "198.51.100.1", "203.0.113.2", "198.51.100.2", "", "controlPlaneVIP"},
		{"198.51.100.0/29", "198.51.100.1", "", "203.0.113.2", "", "first"},
		{"198.51.100.0/29", "198.51.100.1", "", "", "198.51.100.1-198.51.100.1", "exhausted"},
		{"198.51.100.0/29", "198.51.100.1", "", "", "198.51.100.5-198.51.100.8", "ipRange"},
		{"198.51.100.0/29", "not-an-ip", "", "198.51.100.2", "", "IPv4"},
		{"198.51.100.0/29", "198.51.100.1", "", "2001:db8::1", "", "IPv4"},
	}
	for _, tc := range cases {
		t.Run(tc.want+"/"+tc.nodeIP+"/"+tc.vip+"/"+tc.ipRange, func(t *testing.T) {
			cluster, err := loadYAML(t, minimalYAML)
			if err != nil {
				t.Fatal(err)
			}
			cluster.Network.ControlPlaneVIP, cluster.Network.IPRange, cluster.Nodes[0].IP = tc.vip, tc.ipRange, tc.nodeIP
			if err := cluster.ResolveNetwork(BridgeSnapshot{CIDR: tc.cidr, Gateway: tc.gw}); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected %q error, got %v", tc.want, err)
			}
			if cluster.Network.CIDR != "" || cluster.Nodes[0].IP != tc.nodeIP {
				t.Fatal("failed resolution modified the config")
			}
		})
	}
}

func TestExplicitConfigIsValidatedAndPreserved(t *testing.T) {
	cluster, err := loadYAML(t, `apiVersion: momos.io/v1alpha1
kind: Cluster
metadata: {name: explicit}
provider:
  type: proxmox
  proxmox:
    ssh: {host: "2001:db8::3", user: admin, port: 2222}
    proxyJump: false
    storage: data-zfs
    importStorage: data
    vmidStart: 300
    template: {image: "data:import/debian.qcow2", vmid: 9001, osFamily: debian}
network:
  bridge: vmbr7
  vlanTag: 123
  cidr: 198.51.100.0/24
  gateway: 198.51.100.1
  nameservers: ["8.8.8.8"]
  searchDomain: explicit.example.
  ipRange: 198.51.100.2-198.51.100.10
mirror:
  profile: default
  transferMode: local-upload
  aptMirror: https://apt.example.test/debian
  k3sInstallURL: https://artifacts.example.test/install?ref=stable
  k3sDownloadBase: https://artifacts.example.test/releases
  registries:
    "*": {endpoints: [https://registry.example.test:5000]}
kubernetes:
  engine: k3s
  version: v1.33.2+k3s1
  nodeDefaults: {user: clusteruser, cpu: 2, memoryMB: 4096, diskGB: 20, sshAuthorizedKeys: [team.pub]}
nodes:
  - {name: leader, role: server, pveNode: pve-a, cpu: 8}
  - {name: worker, role: agent, ip: 198.51.100.3}
`)
	if err != nil {
		t.Fatal(err)
	}
	if cluster.Provider.Proxmox.ProxyJump != "false" || cluster.Provider.Proxmox.Template.VMID != 9001 ||
		cluster.Provider.Proxmox.SSH.Port != 2222 || cluster.Nodes[0].CPU != 8 ||
		cluster.Nodes[0].MemoryMB != 4096 || cluster.Nodes[1].DiskGB != 20 ||
		cluster.Nodes[0].IP != "" || cluster.Mirror.Registries["*"].Endpoints[0] != "https://registry.example.test:5000" {
		t.Fatalf("explicit settings were overwritten: %+v", cluster)
	}
	if err := cluster.ResolveNetwork(BridgeSnapshot{
		CIDR: "203.0.113.0/24", Gateway: "203.0.113.1",
		Nameservers: []string{"203.0.113.53"}, SearchDomain: "inherited.example",
	}); err != nil {
		t.Fatal(err)
	}
	if cluster.Nodes[0].IP != "198.51.100.2" || cluster.Network.Nameservers[0] != "8.8.8.8" ||
		cluster.Network.SearchDomain != "explicit.example." {
		t.Fatalf("inherited fields overwrote settings: %+v", cluster)
	}
}

func TestInvalidExplicitSettingsAreRejected(t *testing.T) {
	cases := []struct{ config, want string }{
		{"network: {bridge: bad/bridge}", "network.bridge"},
		{"network: {gateway: 2001:db8::1}", "network.gateway"},
		{"network: {searchDomain: bad/name}", "network.searchDomain"},
		{`network: {searchDomain: "good.example\nbad.example"}`, "network.searchDomain"},
		{"network: {nameservers: [nope]}", "network.nameservers"},
		{"network: {cidr: 203.0.113.0/24}", "outside subnet"},
		{"mirror: {profile: bad}", "mirror.profile"},
		{"mirror: {transferMode: bad}", "mirror.transferMode"},
		{"mirror: {aptMirror: 'https://apt.example.test/repo?release=foo'}", "mirror.aptMirror"},
		{"mirror: {aptMirror: 'https://apt.example.test:99999/repo'}", "mirror.aptMirror"},
		{"mirror: {aptMirror: 'https://bad*host.example.test/repo'}", "mirror.aptMirror"},
		{"mirror: {registries: {'reg/path': {endpoints: ['https://registry.example.test']}}}", "registry name"},
		{"mirror: {registries: {'docker.io': {endpoints: []}}}", "requires at least one endpoint"},
		{"mirror: {registries: {'docker.io': {endpoints: ['file:///tmp/image']}}}", "registry \"docker.io\""},
		{"kubernetes: {version: latest}", "kubernetes.version"},
		{"kubernetes: {nodeDefaults: {user: 'wrong login'}}", "kubernetes.nodeDefaults.user"},
	}
	for _, tc := range cases {
		t.Run(tc.want, func(t *testing.T) {
			if _, err := loadYAML(t, minimalYAML+tc.config+"\n"); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected %q error, got %v", tc.want, err)
			}
		})
	}
}

func TestInvalidProxmoxSettingsAreRejected(t *testing.T) {
	cases := []struct{ value, want string }{
		{"proxyJump: invalid", "proxyJump"},
		{"storage: ../images", ".storage"},
		{"importStorage: ../images", "importStorage"},
		{"vmidStart: 99", "vmidStart"},
		{"template: {vmid: 1000000000}", "template.vmid"},
		{"template: {osFamily: fedora}", "osFamily"},
		{"template: {image: ../cloud.qcow2}", "template.image"},
	}
	for _, tc := range cases {
		t.Run(tc.want, func(t *testing.T) {
			contents := strings.Replace(minimalYAML, "    ssh:", "    "+tc.value+"\n    ssh:", 1)
			if _, err := loadYAML(t, contents); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected %q error, got %v", tc.want, err)
			}
		})
	}
}

func TestPublicKeys(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	publicKey, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(publicKey)
	if err != nil {
		t.Fatal(err)
	}
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))) + " deploy"
	path := filepath.Join(root, "team.pub")
	if err := os.WriteFile(path, []byte("# team key\n\n"+line), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := PublicKeys([]string{"~/team.pub"})
	if err != nil || string(got) != line+"\n" {
		t.Fatalf("expected public key, got %q, %v", got, err)
	}
	if _, err := PublicKeys([]string{"~/missing.pub"}); err == nil {
		t.Fatal("missing public key accepted")
	}
	if err := os.WriteFile(path, []byte("secret data\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := PublicKeys([]string{path}); err == nil {
		t.Fatal("invalid public key accepted")
	}
	if err := os.WriteFile(path, []byte("# empty\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := PublicKeys([]string{path}); err == nil {
		t.Fatal("key file containing only a comment accepted")
	}
	if _, err := PublicKeys(nil); err == nil {
		t.Fatal("empty key list accepted")
	}
	if _, err := PublicKeys([]string{"~other/key.pub"}); err == nil {
		t.Fatal("unsupported tilde expression accepted")
	}
}

func TestExpandHomeRequiresHomeDirectory(t *testing.T) {
	t.Setenv("HOME", "")
	if _, err := ExpandHome("~"); err == nil {
		t.Fatal("expanded home path with no home directory")
	}
}
