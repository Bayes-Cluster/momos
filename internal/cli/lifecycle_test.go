package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"crypto/ed25519"
	"crypto/rand"
	"github.com/Bayes-Cluster/momos/internal/config"
	"github.com/Bayes-Cluster/momos/internal/engine"
	"github.com/Bayes-Cluster/momos/internal/osdriver"
	"github.com/Bayes-Cluster/momos/internal/provider"
	"github.com/Bayes-Cluster/momos/internal/transport"
	"github.com/Bayes-Cluster/momos/internal/workflow"
	"golang.org/x/crypto/ssh"
	"gopkg.in/yaml.v3"
)

type guest struct {
	transport.Runner
	name string
}

func (g guest) Close() error { return nil }

type mockInfra struct {
	provider.InfraProvider
	mu     sync.Mutex
	vms    map[string]provider.Machine
	events []string
	next   int
}

func (p *mockInfra) Inspect(context.Context) (*provider.InfraSnapshot, error) {
	return &provider.InfraSnapshot{
		EntryNode: "mock-pve", Nodes: []provider.Host{{Name: "mock-pve", Online: true, CPU: 128, MemoryAvailable: 1 << 40}},
		Storages:      []provider.Storage{{Name: "store", Node: "mock-pve", Available: true, Content: []string{"images"}, Free: 1 << 40}},
		Bridges:       map[string]provider.Bridge{"vmbr0": {CIDR: "192.0.2.0/24", Gateway: "192.0.2.1", Nameservers: []string{"192.0.2.53"}}},
		Images:        []provider.Image{{Volume: "local:import/debian-12.qcow2", Node: "mock-pve"}},
		DiskAvailable: 1 << 40,
	}, nil
}

func (p *mockInfra) CheckIPConflicts(context.Context, []string, string) ([]provider.IPConflict, error) {
	return nil, nil
}
func (p *mockInfra) EnsureTemplate(_ context.Context, s provider.TemplateSpec) (*provider.TemplateInfo, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.events = append(p.events, "template")
	return &provider.TemplateInfo{VMID: s.VMID, Node: "mock-pve", Spec: s}, nil
}
func (p *mockInfra) ListClusterMachines(_ context.Context, name string) ([]provider.Machine, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []provider.Machine
	for _, m := range p.vms {
		if m.Cluster == name {
			out = append(out, m)
		}
	}
	return out, nil
}
func (p *mockInfra) CreateMachine(_ context.Context, s provider.MachineSpec) (*provider.Machine, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.vms[s.Name]; ok {
		return nil, fmt.Errorf("duplicate machine %s", s.Name)
	}
	p.next++
	m := s.Machine
	m.VMID, p.vms[m.Name] = p.next, m
	m.Status = "running"
	p.vms[m.Name] = m
	p.events = append(p.events, "create "+m.Name)
	return &m, nil
}
func (p *mockInfra) DeleteMachine(_ context.Context, m provider.Machine) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if old, ok := p.vms[m.Name]; !ok || old.Cluster != m.Cluster {
		return fmt.Errorf("unmanaged machine %s", m.Name)
	}
	delete(p.vms, m.Name)
	p.events = append(p.events, "delete "+m.Name)
	return nil
}
func (p *mockInfra) DeleteTemplate(_ context.Context, _ int) error {
	p.events = append(p.events, "purge")
	return nil
}
func (p *mockInfra) DialMachine(_ context.Context, m provider.Machine, _ provider.MachineSSHConfig) (transport.Runner, error) {
	return guest{name: m.Name}, nil
}

type mockOS struct{ osdriver.OSDriver }

func (mockOS) Bootstrap(context.Context, transport.Runner, osdriver.BootstrapOptions) error {
	return nil
}

type mockK3s struct {
	engine.ClusterEngine
	mu    sync.Mutex
	nodes map[string]engine.NodeStatus
	p     *mockInfra
}

func (k *mockK3s) add(n engine.NodeSpec, role string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.nodes[n.Name] = engine.NodeStatus{Name: n.Name, Role: role, IP: n.IP, Version: "v1.32.3+k3s1", Ready: true}
}
func (k *mockK3s) InitFirstServer(_ context.Context, _ transport.Runner, s engine.InitSpec) (*engine.JoinInfo, error) {
	k.add(s.NodeSpec, "server")
	return &engine.JoinInfo{ServerURL: "https://" + s.IP + ":6443", Token: "test-token"}, nil
}
func (k *mockK3s) ReadJoinInfo(context.Context, transport.Runner) (*engine.JoinInfo, error) {
	return &engine.JoinInfo{Token: "test-token"}, nil
}
func (k *mockK3s) JoinServer(_ context.Context, _ transport.Runner, s engine.JoinSpec) error {
	k.add(s.NodeSpec, "server")
	return nil
}
func (k *mockK3s) JoinAgent(_ context.Context, _ transport.Runner, s engine.JoinSpec) error {
	k.add(s.NodeSpec, "agent")
	return nil
}
func (k *mockK3s) GetNodeStatuses(_ context.Context, h transport.Runner) ([]engine.NodeStatus, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if n := k.nodes[h.(guest).name]; n.Role != "server" {
		return nil, fmt.Errorf("API unavailable")
	}
	var out []engine.NodeStatus
	for _, n := range k.nodes {
		out = append(out, n)
	}
	return out, nil
}
func (k *mockK3s) DrainAndRemoveNode(_ context.Context, _ transport.Runner, name string, _ bool) error {
	delete(k.nodes, name)
	k.p.events = append(k.p.events, "drain "+name)
	return nil
}
func (k *mockK3s) FetchKubeconfig(_ context.Context, _ transport.Runner, endpoint, name string) ([]byte, error) {
	return []byte("server: " + endpoint + "\ncurrent-context: " + name + "\n"), nil
}

func TestMockLifecycle(t *testing.T) {
	dir := t.TempDir()
	cfgFile := filepath.Join(dir, "cluster.yaml")
	keyPath := filepath.Join(dir, "guest.pub")
	key, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	public, err := ssh.NewPublicKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, ssh.MarshalAuthorizedKey(public), 0600); err != nil {
		t.Fatal(err)
	}
	p := &mockInfra{vms: make(map[string]provider.Machine), next: 199}
	k := &mockK3s{p: p, nodes: make(map[string]engine.NodeStatus)}
	run := func(input string, args ...string) string {
		t.Helper()
		var output bytes.Buffer
		cmd := New("test", func(context.Context, *config.Cluster) (*workflow.Session, error) {
			return &workflow.Session{Infra: p, Engine: k, OS: mockOS{}}, nil
		})
		cmd.SetArgs(args)
		cmd.SetOut(&output)
		cmd.SetErr(&output)
		cmd.SetIn(strings.NewReader(input))
		if err := cmd.ExecuteContext(t.Context()); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, output.String())
		}
		return output.String()
	}
	run("", "init", "--pve-ssh", "root@mock.invalid", "--name", "demo", "--agents", "1", "-o", cfgFile)
	c, err := config.Load(cfgFile)
	if err != nil {
		t.Fatal(err)
	}
	c.Kubernetes.NodeDefaults.SSHAuthorizedKeys = []string{keyPath}
	save := func() {
		t.Helper()
		data, err := yaml.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfgFile, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	save()
	if out := run("", "doctor", "-f", cfgFile); !strings.Contains(out, "PASS") {
		t.Fatal(out)
	}
	if out := run("", "apply", "-f", cfgFile, "--dry-run"); !strings.Contains(out, "+ create") || len(p.events) != 0 {
		t.Fatalf("dry run %s, events %v", out, p.events)
	}
	run("", "apply", "-f", cfgFile)
	c.Nodes = append(c.Nodes, config.Node{Name: "scale", Role: "agent", IP: "192.0.2.220"})
	save()
	run("", "apply", "-f", cfgFile)
	if _, ok := p.vms["scale"]; !ok {
		t.Fatal("scale up did not provision scale")
	}
	c.Nodes = c.Nodes[:2]
	save()
	run("", "apply", "-f", cfgFile, "--yes")
	if _, ok := p.vms["scale"]; ok {
		t.Fatal("scale down did not delete scale")
	}
	if joined := strings.Join(p.events, ","); !strings.Contains(joined, "drain scale,delete scale") {
		t.Fatal(joined)
	}
	if out := run("", "status", "-f", cfgFile, "-o", "json"); !strings.Contains(out, `"ready": true`) || strings.Contains(out, `"name": "scale"`) {
		t.Fatal(out)
	}
	outPath := filepath.Join(dir, "demo.kubeconfig")
	run("", "kubeconfig", "-f", cfgFile, "-o", outPath, "--server", "https://127.0.0.1:16443")
	info, err := os.Stat(outPath)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(outPath)
	if err != nil || info.Mode().Perm() != 0600 || !bytes.Contains(data, []byte("https://127.0.0.1:16443")) {
		t.Fatalf("kubeconfig %s mode %v error %v", data, info.Mode(), err)
	}
	run("demo\n", "destroy", "-f", cfgFile, "--purge-template")
	if len(p.vms) != 0 || len(k.nodes) != 1 || p.events[len(p.events)-1] != "purge" {
		t.Fatalf("unfinished destroy, VMs %v, events %v", p.vms, p.events)
	}
}
