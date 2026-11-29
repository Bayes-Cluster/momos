package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/Bayes-Cluster/momos/internal/config"
	"github.com/Bayes-Cluster/momos/internal/engine"
	"github.com/Bayes-Cluster/momos/internal/provider"
	"github.com/Bayes-Cluster/momos/internal/transport"
)

type InitOptions struct {
	Bridge, Storage, StartIP string
	Servers, Agents          int
}

func pickStorage(s *provider.InfraSnapshot) string {
	var best provider.Storage
	for _, st := range s.Storages {
		if st.Node != s.EntryNode || !st.Available || !slices.Contains(st.Content, "images") {
			continue
		}
		if best.Name == "" || st.Free > best.Free || st.Free == best.Free && st.Name < best.Name {
			best = st
		}
	}
	return best.Name
}

func ParseSSH(value, key string) (config.SSH, error) {
	user, host, found := strings.Cut(value, "@")
	if !found || user == "" || host == "" || strings.Contains(host, "@") {
		return config.SSH{}, errors.New("--pve-ssh requires user@host[:port]")
	}
	cfg := config.SSH{User: user, Host: host, Port: 22, KeyPath: key}
	if addr, port, err := net.SplitHostPort(host); err == nil {
		cfg.Host = addr
		cfg.Port, err = strconv.Atoi(port)
		if err != nil || cfg.Port < 1 || cfg.Port > 65535 {
			return config.SSH{}, errors.New("invalid SSH port")
		}
	} else if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		cfg.Host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	} else if strings.Contains(host, ":") {
		if addr, err := netip.ParseAddr(host); err != nil || !addr.Is6() {
			return config.SSH{}, errors.New("invalid SSH host or port")
		}
	}
	return cfg, nil
}

func (s *Session) Init(ctx context.Context, c *config.Cluster, opts InitOptions) error {
	if opts.Servers < 1 || opts.Agents < 0 || opts.Servers > 4096 || opts.Agents > 4096-opts.Servers {
		return errors.New("require at least one server and between 1 and 4096 total nodes")
	}
	snap, err := s.Infra.Inspect(ctx)
	if err != nil {
		return err
	}
	c.Network.Bridge = opts.Bridge
	if c.Network.Bridge == "" {
		var names []string
		for name, b := range snap.Bridges {
			if b.CIDR != "" && b.Gateway != "" {
				names = append(names, name)
			}
		}
		slices.Sort(names)
		if len(names) == 0 {
			return errors.New("no PVE bridge has an IPv4 subnet and gateway; specify --bridge")
		}
		c.Network.Bridge = names[0]
	}
	c.Provider.Proxmox.Storage = opts.Storage
	if opts.Storage == "" {
		c.Provider.Proxmox.Storage = pickStorage(snap)
	}
	if c.Provider.Proxmox.Storage == "" {
		return errors.New("no available PVE storage supports images on the SSH entry node")
	}
	for _, img := range snap.Images {
		if img.Node == snap.EntryNode {
			c.Provider.Proxmox.Template.Image = img.Volume
			c.Provider.Proxmox.ImportStorage, _, _ = strings.Cut(img.Volume, ":")
			break
		}
	}
	if snap.VMIDs[c.Provider.Proxmox.Template.VMID] {
		for snap.VMIDs[c.Provider.Proxmox.Template.VMID] {
			c.Provider.Proxmox.Template.VMID++
		}
	}
	if err := resolveNetwork(c, snap); err != nil {
		return err
	}
	prefix := netip.MustParsePrefix(c.Network.CIDR)
	allocated, err := s.discoverIPs(ctx, c, prefix, opts.StartIP, opts.Servers+opts.Agents)
	if err != nil {
		return err
	}
	for i, ip := range allocated {
		role, name := "server", fmt.Sprintf("server-%d", i+1)
		if i >= opts.Servers {
			role, name = "agent", fmt.Sprintf("agent-%d", i-opts.Servers+1)
		}
		c.Nodes = append(c.Nodes, config.Node{Name: name, Role: role, IP: ip})
	}
	c.Defaults()
	var plan Plan
	plan.Create = c.Nodes
	if err := place(snap, &plan, c.Provider.Proxmox.Storage); err != nil {
		return err
	}
	return c.ValidateStatic()
}

func (s *Session) discoverIPs(ctx context.Context, c *config.Cluster, prefix netip.Prefix, startIP string, count int) ([]string, error) {
	first := prefix.Addr().Next()
	if !prefix.Contains(first) || !prefix.Contains(first.Next()) {
		return nil, fmt.Errorf("no usable hosts in %s", prefix)
	}
	start := first
	if startIP != "" {
		var err error
		start, err = netip.ParseAddr(startIP)
		if err != nil || !prefix.Contains(start) || start == prefix.Addr() || !prefix.Contains(start.Next()) {
			return nil, fmt.Errorf("invalid --start-ip %q for %s", startIP, prefix)
		}
	} else {
		// Prefer .201 in the final /24, or the first usable address in smaller subnets.
		base := prefix.Addr().As4()
		if prefix.Bits() <= 24 {
			for i := prefix.Bits(); i < 24; i++ {
				base[i/8] |= 1 << (7 - i%8)
			}
			base[3] = 201
			start = netip.AddrFrom4(base)
		}
	}
	var found []string
	next := start
	wrapped := false
	for len(found) < count {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		batch := make([]string, 0, 8)
		for len(batch) < min(8, count-len(found)) {
			if !prefix.Contains(next) || !prefix.Contains(next.Next()) {
				if startIP != "" || wrapped {
					break
				}
				next, wrapped = first, true
			}
			if wrapped && next == start {
				break
			}
			ip := next.String()
			next = next.Next()
			if ip != c.Network.Gateway && ip != c.Network.ControlPlaneVIP {
				batch = append(batch, ip)
			}
		}
		if len(batch) == 0 {
			break
		}
		busy, err := s.Infra.CheckIPConflicts(ctx, batch, "")
		if err != nil {
			return nil, err
		}
		for _, ip := range batch {
			if !slices.ContainsFunc(busy, func(b provider.IPConflict) bool { return b.IP == ip }) {
				found = append(found, ip)
			}
		}
	}
	if len(found) != count {
		return nil, fmt.Errorf("found %d of %d required free IPs in %s", len(found), count, prefix)
	}
	return found, nil
}

type StatusRow struct {
	provider.Machine
	K8sRole    string `json:"k8sRole,omitempty"`
	Version    string `json:"k3sVersion,omitempty"`
	Ready      bool   `json:"ready"`
	Registered bool   `json:"registered"`
}

func (s *Session) Status(ctx context.Context, c *config.Cluster) ([]StatusRow, error) {
	ms, err := s.Infra.ListClusterMachines(ctx, c.Metadata.Name)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(ms, func(a, b provider.Machine) int { return a.VMID - b.VMID })
	_, r, nodes, _ := s.healthy(ctx, c, ms, "")
	if r != nil {
		r.Close()
	}
	out := make([]StatusRow, 0, len(ms))
	for _, m := range ms {
		row := StatusRow{Machine: m}
		for _, n := range nodes {
			if n.Name != m.Name || n.IP != m.IP {
				continue
			}
			row.K8sRole, row.Version, row.Ready, row.Registered = n.Role, n.Version, n.Ready, true
			break
		}
		out = append(out, row)
	}
	return out, nil
}

func PrintStatus(out io.Writer, rows []StatusRow, format string) error {
	switch format {
	case "json":
		encode := json.NewEncoder(out)
		encode.SetIndent("", "  ")
		return encode.Encode(rows)
	case "table":
		t := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
		fmt.Fprintln(t, "NAME\tVMID\tPVE NODE\tVM STATUS\tIP\tVCPU\tMEM (MiB)\tROLE\tREADY\tK3S VERSION")
		for _, r := range rows {
			ready := "-"
			if r.Registered {
				ready = strconv.FormatBool(r.Ready)
			}
			role := r.K8sRole
			if role == "" {
				role = r.Role
			}
			fmt.Fprintf(t, "%s\t%d\t%s\t%s\t%s\t%d\t%d\t%s\t%s\t%s\n", r.Name, r.VMID, r.PVENode, r.Status, r.IP, r.CPU, r.MemoryMB, role, ready, r.Version)
		}
		return t.Flush()
	default:
		return fmt.Errorf("unsupported status format %q", format)
	}
}

func (s *Session) Kubeconfig(ctx context.Context, c *config.Cluster, override string) ([]byte, error) {
	ms, err := s.Infra.ListClusterMachines(ctx, c.Metadata.Name)
	if err != nil {
		return nil, err
	}
	m, r, _, err := s.healthy(ctx, c, ms, "")
	if err != nil {
		return nil, err
	}
	defer r.Close()
	if override == "" {
		override = endpoint(chooseEndpoint(c, m))
	}
	return s.Engine.FetchKubeconfig(ctx, r, override, c.Metadata.Name)
}

func (s *Session) Proxy(ctx context.Context, c *config.Cluster, listen string, out io.Writer, configPath string) error {
	ms, err := s.Infra.ListClusterMachines(ctx, c.Metadata.Name)
	if err != nil {
		return err
	}
	m, r, _, err := s.healthy(ctx, c, ms, "")
	if err != nil {
		return err
	}
	r.Close()
	target := net.JoinHostPort(chooseEndpoint(c, m), "6443")
	forward, err := transport.ListenForward(ctx, s.PVE, listen, target)
	if err != nil {
		return err
	}
	defer forward.Close()
	fmt.Fprintf(out, "Forwarding %s to %s\n", forward.Addr(), target)
	address := forward.Addr().String()
	if local, ok := forward.Addr().(*net.TCPAddr); ok && local.IP.IsUnspecified() {
		address = net.JoinHostPort("127.0.0.1", strconv.Itoa(local.Port))
	}
	fmt.Fprintf(out, "momos kubeconfig -f %q --server %q -o %q\n", configPath, "https://"+address, c.Metadata.Name+".kubeconfig")
	return forward.Wait()
}

func (s *Session) Destroy(ctx context.Context, c *config.Cluster, opts Options, yes, purge bool) error {
	ms, err := s.Infra.ListClusterMachines(ctx, c.Metadata.Name)
	if err != nil {
		return err
	}
	orderForDeletion(ms)
	for _, m := range ms {
		fmt.Fprintf(opts.Out, "- delete %s %s (VMID %d on %s)\n", m.Role, m.Name, m.VMID, m.PVENode)
	}
	if purge {
		fmt.Fprintf(opts.Out, "- purge managed template %d and its replicas\n", c.Provider.Proxmox.Template.VMID)
	}
	if len(ms) == 0 && !purge {
		return nil
	}
	if !yes {
		if err := opts.Confirm(c.Metadata.Name); err != nil {
			return err
		}
	}
	for len(ms) > 0 {
		m := ms[0]
		serverCount := 0
		for _, node := range ms {
			if node.Role == "server" {
				serverCount++
			}
		}
		if m.Role == "agent" || serverCount > 1 {
			_, r, status, apiErr := s.healthy(ctx, c, ms, m.Name)
			if apiErr == nil {
				if err := checkNodeIdentity(m, status); err != nil {
					r.Close()
					return err
				}
				registered := slices.ContainsFunc(status, func(n engine.NodeStatus) bool { return n.Name == m.Name })
				if registered || m.Role == "server" {
					err = s.Engine.DrainAndRemoveNode(ctx, r, m.Name, m.Role == "server")
				}
				r.Close()
				if err != nil {
					return fmt.Errorf("remove %s: %w", m.Name, err)
				}
			} else {
				fmt.Fprintf(opts.Out, "WARN K3s API unavailable for %s: %v\n", m.Name, apiErr)
			}
		}
		if err := s.Infra.DeleteMachine(ctx, m); err != nil {
			return err
		}
		ms = ms[1:]
	}
	if purge {
		return s.Infra.DeleteTemplate(ctx, c.Provider.Proxmox.Template.VMID)
	}
	return nil
}

func checkNodeIdentity(m provider.Machine, statuses []engine.NodeStatus) error {
	for _, n := range statuses {
		if n.Name == m.Name && n.IP != m.IP {
			return fmt.Errorf("refusing removal of Kubernetes node %s: IP %s does not match VM IP %s", n.Name, n.IP, m.IP)
		}
	}
	return nil
}
