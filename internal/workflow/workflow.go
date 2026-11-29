package workflow

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Bayes-Cluster/momos/internal/config"
	"github.com/Bayes-Cluster/momos/internal/engine"
	"github.com/Bayes-Cluster/momos/internal/mirror"
	"github.com/Bayes-Cluster/momos/internal/osdriver"
	"github.com/Bayes-Cluster/momos/internal/provider"
	"github.com/Bayes-Cluster/momos/internal/transport"
)

type Session struct {
	Infra   provider.InfraProvider
	Engine  engine.ClusterEngine
	OS      osdriver.OSDriver
	PVE     transport.Runner
	Profile mirror.Profile
}

func (s *Session) Close() error {
	if s.PVE != nil {
		return s.PVE.Close()
	}
	return nil
}

type PhaseRunner struct {
	Out  io.Writer
	step int
}

func (p *PhaseRunner) Run(name string, fn func() error) error {
	p.step++
	fmt.Fprintf(p.Out, "[%d/7] %s\n", p.step, name)
	if err := fn(); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

type Options struct {
	Out     io.Writer
	Confirm func(string) error
}

type Plan struct {
	Create, Keep []config.Node
	Delete       []provider.Machine
	Actual       map[string]provider.Machine
}

func diff(c *config.Cluster, machines []provider.Machine) (Plan, error) {
	p := Plan{Actual: make(map[string]provider.Machine)}
	assigned := make(map[string]string, len(machines))
	for _, m := range machines {
		if _, exists := p.Actual[m.Name]; exists {
			return p, fmt.Errorf("multiple managed VMs have node name %q", m.Name)
		}
		p.Actual[m.Name] = m
		if name, exists := assigned[m.IP]; exists {
			return p, fmt.Errorf("managed VMs %s and %s both claim IP %s", name, m.Name, m.IP)
		}
		assigned[m.IP] = m.Name
	}
	wanted := make(map[string]bool)
	for _, n := range c.Nodes {
		wanted[n.Name] = true
		if m, exists := p.Actual[n.Name]; exists {
			if m.IP != n.IP || m.Role != n.Role || n.PVENode != "" && m.PVENode != n.PVENode {
				return p, fmt.Errorf("node %s changes its IP, role, or PVE node; use a new node name to replace it", n.Name)
			}
			p.Keep = append(p.Keep, n)
		} else {
			if name, exists := assigned[n.IP]; exists {
				return p, fmt.Errorf("IP %s for %s is already assigned to managed VM %s", n.IP, n.Name, name)
			}
			p.Create = append(p.Create, n)
		}
	}
	for _, m := range machines {
		if !wanted[m.Name] {
			p.Delete = append(p.Delete, m)
		}
	}
	orderForDeletion(p.Delete)
	return p, nil
}

func orderForDeletion(ms []provider.Machine) {
	slices.SortFunc(ms, func(a, b provider.Machine) int {
		if a.Role != b.Role {
			return strings.Compare(a.Role, b.Role)
		}
		return b.VMID - a.VMID
	})
}

func (p Plan) print(out io.Writer) {
	for _, n := range p.Create {
		fmt.Fprintf(out, "+ create %s %s %s on %s\n", n.Role, n.Name, n.IP, n.PVENode)
	}
	for _, m := range p.Delete {
		fmt.Fprintf(out, "- delete %s %s %s (VMID %d)\n", m.Role, m.Name, m.IP, m.VMID)
	}
	for _, n := range p.Keep {
		fmt.Fprintf(out, "= keep   %s %s %s\n", n.Role, n.Name, n.IP)
	}
}

func servers(c *config.Cluster) int {
	count := 0
	for _, n := range c.Nodes {
		if n.Role == "server" {
			count++
		}
	}
	return count
}

func templateSpec(c *config.Cluster) provider.TemplateSpec {
	prox := c.Provider.Proxmox
	return provider.TemplateSpec{VMID: prox.Template.VMID, Image: prox.Template.Image, OSFamily: prox.Template.OSFamily,
		Storage: prox.Storage, ImportStorage: prox.ImportStorage, Bridge: c.Network.Bridge}
}

func sshConfig(c *config.Cluster) provider.MachineSSHConfig {
	return provider.MachineSSHConfig{User: c.Kubernetes.NodeDefaults.User, KeyPath: c.Provider.Proxmox.SSH.KeyPath, ProxyJump: c.Provider.Proxmox.ProxyJump}
}

func endpoint(ip string) string { return "https://" + net.JoinHostPort(ip, "6443") }

func chooseEndpoint(c *config.Cluster, m provider.Machine) string {
	if c.Network.ControlPlaneVIP != "" {
		return c.Network.ControlPlaneVIP
	}
	return m.IP
}

func resolveNetwork(c *config.Cluster, snap *provider.InfraSnapshot) error {
	b, found := snap.Bridges[c.Network.Bridge]
	if !found {
		return fmt.Errorf("PVE bridge %q was not found", c.Network.Bridge)
	}
	return c.ResolveNetwork(config.BridgeSnapshot{CIDR: b.CIDR, Gateway: b.Gateway, Nameservers: b.Nameservers, SearchDomain: b.SearchDomain})
}

func (s *Session) healthy(ctx context.Context, c *config.Cluster, ms []provider.Machine, exclude string) (provider.Machine, transport.Runner, []engine.NodeStatus, error) {
	ms = slices.Clone(ms)
	slices.SortFunc(ms, func(a, b provider.Machine) int { return a.VMID - b.VMID })
	var failures []error
	for _, m := range ms {
		if m.Role != "server" || m.Name == exclude || m.Status != "running" {
			continue
		}
		attempt, cancel := context.WithTimeout(ctx, 12*time.Second)
		r, err := s.Infra.DialMachine(attempt, m, sshConfig(c))
		if err == nil {
			statuses, err := s.Engine.GetNodeStatuses(attempt, r)
			cancel()
			if err == nil {
				return m, r, statuses, nil
			}
			r.Close()
			failures = append(failures, fmt.Errorf("%s: %w", m.Name, err))
		} else {
			cancel()
			failures = append(failures, fmt.Errorf("%s: %w", m.Name, err))
		}
	}
	return provider.Machine{}, nil, nil, fmt.Errorf("no reachable K3s server: %w", errors.Join(append(failures, errors.New("API unavailable"))...))
}

func (s *Session) waitSSH(ctx context.Context, c *config.Cluster, m provider.Machine) (transport.Runner, error) {
	ctx, cancel := context.WithTimeout(ctx, 180*time.Second)
	defer cancel()
	var result transport.Runner
	err := retry(ctx, 2*time.Second, func() error {
		attempt, end := context.WithTimeout(ctx, 10*time.Second)
		defer end()
		var err error
		result, err = s.Infra.DialMachine(attempt, m, sshConfig(c))
		return err
	})
	return result, err
}

func retry(ctx context.Context, delay time.Duration, fn func() error) error {
	for {
		err := fn()
		if err == nil {
			return nil
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return errors.Join(ctx.Err(), err)
		case <-timer.C:
		}
	}
}

func parallel(ctx context.Context, nodes []config.Node, work func(context.Context, config.Node) error) error {
	var group sync.WaitGroup
	var mu sync.Mutex
	var failures []error
	queue := make(chan config.Node, len(nodes))
	for _, n := range nodes {
		queue <- n
	}
	close(queue)
	for range min(4, len(nodes)) {
		group.Go(func() {
			for n := range queue {
				if ctx.Err() != nil {
					return
				}
				if err := work(ctx, n); err != nil {
					mu.Lock()
					failures = append(failures, fmt.Errorf("%s: %w", n.Name, err))
					mu.Unlock()
				}
			}
		})
	}
	group.Wait()
	return errors.Join(errors.Join(failures...), ctx.Err())
}

func machines(p Plan) []provider.Machine { return slices.Collect(maps.Values(p.Actual)) }
