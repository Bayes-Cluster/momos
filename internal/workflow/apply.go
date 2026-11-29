package workflow

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/Bayes-Cluster/momos/internal/config"
	"github.com/Bayes-Cluster/momos/internal/engine"
	"github.com/Bayes-Cluster/momos/internal/osdriver"
	"github.com/Bayes-Cluster/momos/internal/provider"
	"github.com/Bayes-Cluster/momos/internal/transport"
)

func (s *Session) Apply(ctx context.Context, c *config.Cluster, opts Options, dryRun, yes bool) error {
	ph := PhaseRunner{Out: opts.Out}
	var plan Plan
	var findings checks
	err := ph.Run("Inspect & Validate", func() error {
		snap, p, err := s.inspect(ctx, c, &findings)
		plan = p
		if err == nil {
			findings = s.preflight(ctx, c, snap, &plan, findings, false)
		}
		return errors.Join(err, findings.print(opts.Out))
	})
	if err != nil && (!dryRun || plan.Actual == nil) {
		return err
	}
	checkErr := err
	if err := ph.Run("Diff Plan", func() error {
		plan.print(opts.Out)
		if len(plan.Delete) > 0 && !dryRun && !yes {
			return opts.Confirm(c.Metadata.Name)
		}
		return nil
	}); err != nil {
		return err
	}
	if dryRun {
		return checkErr
	}
	var tpl *provider.TemplateInfo
	if err := ph.Run("Ensure Template", func() error {
		if len(plan.Create) == 0 {
			return nil
		}
		var err error
		tpl, err = s.Infra.EnsureTemplate(ctx, templateSpec(c))
		return err
	}); err != nil {
		return err
	}
	if err := ph.Run("Provision VMs", func() error {
		return s.provision(ctx, c, &plan, tpl)
	}); err != nil {
		return err
	}
	hosts := make(map[string]transport.Runner)
	defer func() {
		for _, h := range hosts {
			h.Close()
		}
	}()
	if err := ph.Run("OS Bootstrap", func() error {
		var mu sync.Mutex
		_, healthy, known, _ := s.healthy(ctx, c, machines(plan), "")
		if healthy != nil {
			healthy.Close()
		}
		return parallel(ctx, c.Nodes, func(ctx context.Context, n config.Node) error {
			m := plan.Actual[n.Name]
			if slices.ContainsFunc(known, func(a engine.NodeStatus) bool { return a.Name == n.Name && a.Ready && a.IP == n.IP }) {
				return nil
			}
			r, err := s.waitSSH(ctx, c, m)
			if err != nil {
				return err
			}
			mu.Lock()
			hosts[n.Name] = r
			mu.Unlock()
			return s.OS.Bootstrap(ctx, r, osdriver.BootstrapOptions{Profile: s.Profile.Name, APTMirror: s.Profile.AptMirror, DataDiskMountPath: n.DataDiskMountPath})
		})
	}); err != nil {
		return err
	}
	if err := ph.Run("K3s Reconcile", func() error {
		return s.reconcile(ctx, c, plan, hosts)
	}); err != nil {
		return err
	}
	return ph.Run("Verify & Summary", func() error {
		timeout, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		var status []StatusRow
		err := retry(timeout, 3*time.Second, func() error {
			var err error
			status, err = s.Status(timeout, c)
			if err != nil {
				return err
			}
			for _, n := range c.Nodes {
				if !slices.ContainsFunc(status, func(row StatusRow) bool { return row.Name == n.Name && row.Ready }) {
					return fmt.Errorf("waiting for %s to be Ready", n.Name)
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		if err := PrintStatus(opts.Out, status, "table"); err != nil {
			return err
		}
		fmt.Fprintln(opts.Out, "Use momos kubeconfig to export credentials and momos proxy to tunnel the API.")
		return nil
	})
}

func (s *Session) provision(ctx context.Context, c *config.Cluster, p *Plan, tpl *provider.TemplateInfo) error {
	var keys []byte
	if len(p.Create) > 0 {
		var err error
		keys, err = config.PublicKeys(c.Kubernetes.NodeDefaults.SSHAuthorizedKeys)
		if err != nil {
			return err
		}
	}
	prefix := netip.MustParsePrefix(c.Network.CIDR).Bits()
	var mu sync.Mutex
	for _, n := range p.Keep {
		m := p.Actual[n.Name]
		if update, ok := s.Infra.(interface {
			ResizeMachine(context.Context, provider.Machine, int, int, int) error
		}); ok &&
			(m.CPU != n.CPU || m.MemoryMB != n.MemoryMB || m.DiskGB < n.DiskGB) {
			if err := update.ResizeMachine(ctx, m, n.CPU, n.MemoryMB, n.DiskGB); err != nil {
				return fmt.Errorf("resize %s: %w", m.Name, err)
			}
		}
		if m.Status != "running" {
			starter, ok := s.Infra.(interface {
				StartMachine(context.Context, provider.Machine) error
			})
			if !ok {
				return fmt.Errorf("VM %s is %s", m.Name, m.Status)
			}
			if err := starter.StartMachine(ctx, m); err != nil {
				return err
			}
			m.Status = "running"
			p.Actual[n.Name] = m
		}
	}
	return parallel(ctx, p.Create, func(ctx context.Context, n config.Node) error {
		m := provider.Machine{Cluster: c.Metadata.Name, Name: n.Name, Role: n.Role, IP: n.IP, PVENode: n.PVENode,
			CPU: n.CPU, MemoryMB: n.MemoryMB, DiskGB: n.DiskGB, DataDiskGB: n.DataDiskGB}
		result, err := s.Infra.CreateMachine(ctx, provider.MachineSpec{Machine: m, Template: *tpl,
			VMIDStart: c.Provider.Proxmox.VMIDStart, Prefix: prefix, VLANTag: c.Network.VLANTag, Bridge: c.Network.Bridge,
			Gateway: c.Network.Gateway, User: c.Kubernetes.NodeDefaults.User, SearchDomain: c.Network.SearchDomain,
			Nameservers: c.Network.Nameservers, PublicKeys: keys})
		if err == nil {
			mu.Lock()
			p.Actual[n.Name] = *result
			mu.Unlock()
		}
		return err
	})
}

func nodeSpec(n config.Node) engine.NodeSpec {
	return engine.NodeSpec{Name: n.Name, IP: n.IP, Labels: n.Labels, Taints: n.Taints}
}

func (s *Session) reconcile(ctx context.Context, c *config.Cluster, p Plan, hosts map[string]transport.Runner) error {
	registries, err := s.Profile.RenderRegistries()
	if err != nil {
		return err
	}
	k := c.Kubernetes
	install := engine.InstallSpec{Version: k.Version, Token: k.Token, Profile: s.Profile.Name,
		TransferMode: s.Profile.TransferMode, K3sInstallURL: c.Mirror.K3sInstallURL, K3sDownloadBase: c.Mirror.K3sDownloadBase,
		Registries: registries, Disable: k.Disable, ExtraServerArgs: k.ExtraServerArgs, ExtraAgentArgs: k.ExtraAgentArgs}
	server, source, known, healthyErr := s.healthy(ctx, c, machines(p), "")
	defer func() {
		if source != nil {
			source.Close()
		}
	}()
	var join *engine.JoinInfo
	vip := c.Network.ControlPlaneVIP
	serverCount := servers(c)
	if healthyErr == nil {
		join, err = s.Engine.ReadJoinInfo(ctx, source)
		if err != nil {
			return err
		}
		join.ServerURL = endpoint(server.IP)
	} else {
		first, err := s.bootstrapCandidate(ctx, c, p, hosts)
		if err != nil {
			return errors.Join(healthyErr, err)
		}
		join, err = s.Engine.InitFirstServer(ctx, hosts[first.Name], engine.InitSpec{NodeSpec: nodeSpec(first), InstallSpec: install,
			ServerCount: serverCount, ControlPlaneVIP: vip})
		if err != nil {
			return err
		}
		server = p.Actual[first.Name]
		known = []engine.NodeStatus{{Name: first.Name, IP: first.IP, Role: "server", Ready: true}}
	}
	present := make(map[string]bool, len(known))
	for _, n := range known {
		if m, owned := p.Actual[n.Name]; owned && n.IP != m.IP {
			return fmt.Errorf("Kubernetes node %s reports IP %s, PVE metadata says %s", n.Name, n.IP, m.IP)
		}
		present[n.Name] = true
	}
	var serverJoins, agentJoins []config.Node
	for _, n := range c.Nodes {
		if present[n.Name] && hosts[n.Name] == nil || n.Name == server.Name {
			continue
		}
		if n.Role == "server" {
			serverJoins = append(serverJoins, n)
		} else {
			agentJoins = append(agentJoins, n)
		}
	}
	joinNodes := func(nodes []config.Node, fn func(context.Context, transport.Runner, engine.JoinSpec) error) error {
		return parallel(ctx, nodes, func(ctx context.Context, n config.Node) error {
			h := hosts[n.Name]
			if h == nil {
				return fmt.Errorf("no SSH session for node %s", n.Name)
			}
			return fn(ctx, h, engine.JoinSpec{NodeSpec: nodeSpec(n), InstallSpec: install, JoinInfo: *join, ControlPlaneVIP: vip})
		})
	}
	if err := joinNodes(serverJoins, s.Engine.JoinServer); err != nil {
		return err
	}
	if err := joinNodes(agentJoins, s.Engine.JoinAgent); err != nil {
		return err
	}
	// Hold off on etcd membership changes until the new members report Ready.
	if len(p.Delete) > 0 || vip != "" || len(serverJoins) > 0 || len(agentJoins) > 0 {
		if err := s.waitForNodes(ctx, c, p); err != nil {
			return err
		}
	}
	if err := s.alignK3s(ctx, c, p, hosts, serverCount); err != nil {
		return err
	}
	for _, m := range p.Delete {
		_, r, status, err := s.healthy(ctx, c, machines(p), m.Name)
		if err != nil {
			return err
		}
		if err := checkNodeIdentity(m, status); err != nil {
			r.Close()
			return err
		}
		err = s.Engine.DrainAndRemoveNode(ctx, r, m.Name, m.Role == "server")
		r.Close()
		if err != nil {
			return fmt.Errorf("remove %s: %w", m.Name, err)
		}
		if err := s.Infra.DeleteMachine(ctx, m); err != nil {
			return err
		}
		delete(p.Actual, m.Name)
	}
	return nil
}

func (s *Session) bootstrapCandidate(ctx context.Context, c *config.Cluster, p Plan, hosts map[string]transport.Runner) (config.Node, error) {
	var first config.Node
	for _, n := range c.Nodes {
		if n.Role != "server" || hosts[n.Name] == nil {
			continue
		}
		if first.Name == "" || p.Actual[n.Name].VMID < p.Actual[first.Name].VMID {
			first = n
		}
	}
	if first.Name == "" {
		return first, errors.New("no server available for bootstrap")
	}
	// A formerly provisioned server with an unavailable API may still hold etcd
	// state. Only resume the first server if the engine can establish its origin.
	if checker, ok := s.Engine.(interface {
		CanInitialize(context.Context, transport.Runner) (bool, error)
	}); ok {
		for _, m := range p.Actual {
			if m.Role != "server" {
				continue
			}
			host := hosts[m.Name]
			if host == nil {
				return first, fmt.Errorf("cannot establish etcd state on %s", m.Name)
			}
			can, err := checker.CanInitialize(ctx, host)
			if err != nil {
				return first, err
			}
			if !can {
				return first, fmt.Errorf("server %s has existing K3s state and is unavailable", m.Name)
			}
		}
	}
	return first, nil
}

func (s *Session) waitForNodes(ctx context.Context, c *config.Cluster, p Plan) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	return retry(ctx, 3*time.Second, func() error {
		_, r, status, err := s.healthy(ctx, c, machines(p), "")
		if err != nil {
			return err
		}
		r.Close()
		for _, n := range c.Nodes {
			if !slices.ContainsFunc(status, func(a engine.NodeStatus) bool { return a.Name == n.Name && a.Ready && a.IP == n.IP }) {
				return fmt.Errorf("waiting for %s to be Ready", n.Name)
			}
		}
		return nil
	})
}

func (s *Session) alignK3s(ctx context.Context, c *config.Cluster, p Plan, hosts map[string]transport.Runner, serverCount int) error {
	vip := c.Network.ControlPlaneVIP
	if configurator, ok := s.Engine.(interface {
		ConfigureVIP(context.Context, transport.Runner, string, int) error
	}); ok && vip != "" {
		for _, n := range c.Nodes {
			if n.Role != "server" {
				continue
			}
			host := hosts[n.Name]
			dialed := host == nil
			if dialed {
				var err error
				host, err = s.waitSSH(ctx, c, p.Actual[n.Name])
				if err != nil {
					return err
				}
			}
			var err error
			if san, ok := s.Engine.(interface {
				ConfigureServerSAN(context.Context, transport.Runner, string) error
			}); ok {
				err = san.ConfigureServerSAN(ctx, host, vip)
			}
			if err == nil {
				err = configurator.ConfigureVIP(ctx, host, vip, serverCount)
			}
			if dialed {
				host.Close()
			}
			if err != nil {
				return fmt.Errorf("configure VIP on %s: %w", n.Name, err)
			}
		}
	}
	if setter, ok := s.Engine.(interface {
		ReconcileNodeMetadata(context.Context, transport.Runner, engine.NodeSpec) error
	}); ok {
		_, r, _, err := s.healthy(ctx, c, machines(p), "")
		if err != nil {
			return err
		}
		defer r.Close()
		for _, n := range c.Nodes {
			if err := setter.ReconcileNodeMetadata(ctx, r, nodeSpec(n)); err != nil {
				return err
			}
		}
	}
	return nil
}
