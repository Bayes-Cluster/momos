package workflow

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Bayes-Cluster/momos/internal/config"
	"github.com/Bayes-Cluster/momos/internal/provider"
	"github.com/Bayes-Cluster/momos/internal/transport"
)

type Check struct{ Result, Name, Detail string }
type checks []Check

func (c *checks) add(name string, detail string, err error) {
	if err != nil {
		*c = append(*c, Check{"FAIL", name, err.Error()})
		return
	}
	*c = append(*c, Check{"PASS", name, detail})
}

func (c *checks) warn(name, detail string) { *c = append(*c, Check{"WARN", name, detail}) }

func (c checks) print(out io.Writer) error {
	t := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(t, "RESULT\tCHECK\tDETAIL")
	count := 0
	for _, line := range c {
		fmt.Fprintf(t, "%s\t%s\t%s\n", line.Result, line.Name, strings.ReplaceAll(line.Detail, "\n", " "))
		if line.Result == "FAIL" {
			count++
		}
	}
	if err := t.Flush(); err != nil {
		return err
	}
	if count > 0 {
		return fmt.Errorf("%d preflight checks failed", count)
	}
	return nil
}

func (s *Session) inspect(ctx context.Context, c *config.Cluster, preflight *checks) (*provider.InfraSnapshot, Plan, error) {
	validation := c.ValidateStatic()
	preflight.add("Configuration", "schema and static network", validation)
	if validation != nil {
		return nil, Plan{}, validation
	}
	snap, err := s.Infra.Inspect(ctx)
	preflight.add("PVE SSH / inventory", "inventory fetched", err)
	if err != nil {
		return nil, Plan{}, err
	}
	ms, err := s.Infra.ListClusterMachines(ctx, c.Metadata.Name)
	preflight.add("Managed VMs", fmt.Sprintf("%d existing", len(ms)), err)
	if err != nil {
		return nil, Plan{}, err
	}
	for i := range c.Nodes {
		if c.Nodes[i].IP == "" {
			for _, m := range ms {
				if c.Nodes[i].Name == m.Name {
					c.Nodes[i].IP = m.IP
					break
				}
			}
		}
	}
	err = resolveNetwork(c, snap)
	preflight.add("Bridge", "resolved "+c.Network.Bridge, err)
	if err != nil {
		return nil, Plan{}, err
	}
	if c.Provider.Proxmox.Storage == "" {
		c.Provider.Proxmox.Storage = pickStorage(snap)
	}
	p, err := diff(c, ms)
	if err != nil {
		preflight.add("Diff", "", err)
		return nil, Plan{}, err
	}
	return snap, p, nil
}

func (s *Session) Doctor(ctx context.Context, c *config.Cluster, out io.Writer) error {
	var findings checks
	snap, p, err := s.inspect(ctx, c, &findings)
	if err == nil {
		findings = s.preflight(ctx, c, snap, &p, findings, true)
	}
	return findings.print(out)
}

func (s *Session) preflight(ctx context.Context, c *config.Cluster, snap *provider.InfraSnapshot, p *Plan, findings checks, full bool) checks {
	count := servers(c)
	if count > 1 && count%2 == 0 {
		findings.warn("etcd quorum", fmt.Sprintf("%d servers; use an odd count for HA", count))
	}
	storage := c.Provider.Proxmox.Storage
	err := place(snap, p, storage)
	findings.add("Placement / capacity", fmt.Sprintf("%s supports images; %.1f GiB available across unique pools", storage, float64(snap.DiskAvailable)/(1<<30)), err)
	if full || len(p.Create) > 0 {
		_, err := config.PublicKeys(c.Kubernetes.NodeDefaults.SSHAuthorizedKeys)
		findings.add("SSH public keys", "readable authorized key files", err)
		spec := templateSpec(c)
		if probe, ok := s.Infra.(interface {
			ProbeTemplate(context.Context, provider.TemplateSpec) (string, error)
		}); ok {
			message, err := probe.ProbeTemplate(ctx, spec)
			findings.add("VMID / template source", message, err)
		}
	}
	ips := make([]string, 0, len(p.Create)+1)
	for _, n := range p.Create {
		ips = append(ips, n.IP)
	}
	vip := c.Network.ControlPlaneVIP
	if vip != "" && count > 1 {
		owned, err := s.vipInUse(ctx, c, machines(*p), vip)
		if err != nil {
			findings.add("VIP ownership", "", err)
		}
		if !owned {
			ips = append(ips, vip)
		}
	}
	if len(ips) > 0 {
		conflicts, err := s.Infra.CheckIPConflicts(ctx, ips, c.Metadata.Name)
		var details []string
		for _, conflict := range conflicts {
			detail := conflict.IP + " (" + conflict.Source
			if conflict.VMID > 0 {
				detail += fmt.Sprintf(", VMID %d", conflict.VMID)
			}
			details = append(details, detail+")")
		}
		if err == nil && len(details) > 0 {
			err = errors.New(strings.Join(details, ", "))
		}
		findings.add("IP conflicts", fmt.Sprintf("%d addresses available", len(ips)), err)
	}
	if full || len(p.Create) > 0 {
		if probe, ok := s.Infra.(interface {
			ProbeURL(context.Context, string, string) error
		}); ok {
			for name, url := range map[string]string{"APT": s.Profile.AptMirror, "K3s installer": s.Profile.K3sInstallURL} {
				if url == "" {
					continue
				}
				checkCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
				err := probe.ProbeURL(checkCtx, url, s.Profile.TransferMode)
				cancel()
				if err != nil {
					findings.warn("Mirror "+name, err.Error())
				} else {
					findings.add("Mirror "+name, url, nil)
				}
			}
		}
	}
	return findings
}

func (s *Session) vipInUse(ctx context.Context, c *config.Cluster, ms []provider.Machine, vip string) (bool, error) {
	if len(ms) == 0 {
		return false, nil
	}
	checker, ok := s.Engine.(interface {
		HasVIP(context.Context, transport.Runner, string) (bool, error)
	})
	if !ok {
		return false, nil
	}
	_, r, _, err := s.healthy(ctx, c, ms, "")
	if err != nil {
		return false, nil
	}
	defer r.Close()
	return checker.HasVIP(ctx, r, vip)
}

type capacity struct {
	node                        string
	cpu, usedServers, usedNodes int
	memory                      uint64
	diskKey                     string
}

func place(snap *provider.InfraSnapshot, p *Plan, storage string) error {
	available := make(map[string]*capacity)
	disks := make(map[string]uint64)
	for _, h := range snap.Nodes {
		if !h.Online {
			continue
		}
		for _, st := range snap.Storages {
			if st.Node != h.Name || st.Name != storage || !st.Available || !slices.Contains(st.Content, "images") {
				continue
			}
			key := h.Name + "/" + st.Name
			if st.Shared {
				key = st.Name
			}
			free, seen := disks[key]
			if !seen || st.Free < free {
				disks[key] = st.Free
			}
			available[h.Name] = &capacity{node: h.Name, cpu: h.CPU, memory: h.MemoryAvailable, diskKey: key}
			break
		}
	}
	if len(available) == 0 {
		return fmt.Errorf("storage %q is unavailable or does not support images on any online node", storage)
	}
	for _, m := range p.Actual {
		if h := available[m.PVENode]; h != nil {
			h.usedNodes++
			if m.Role == "server" {
				h.usedServers++
			}
		}
	}
	for _, n := range p.Keep {
		m := p.Actual[n.Name]
		h := available[m.PVENode]
		if h == nil {
			return fmt.Errorf("managed VM %s is on an unavailable node or storage", m.Name)
		}
		if n.CPU > h.cpu {
			return fmt.Errorf("%s requests more virtual CPUs than %s has", n.Name, h.node)
		}
		memory := uint64(max(0, n.MemoryMB-m.MemoryMB)) << 20
		disk := uint64(max(0, n.DiskGB-m.DiskGB)) << 30
		if memory > h.memory || disk > disks[h.diskKey] {
			return fmt.Errorf("insufficient capacity to resize %s", n.Name)
		}
		h.memory -= memory
		disks[h.diskKey] -= disk
	}
	// Reserve explicitly placed nodes first, then place servers before agents.
	order := make([]int, len(p.Create))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(i, j int) int {
		a, b := p.Create[i], p.Create[j]
		if (a.PVENode == "") != (b.PVENode == "") {
			if a.PVENode != "" {
				return -1
			}
			return 1
		}
		return strings.Compare(b.Role, a.Role)
	})
	for _, i := range order {
		n := &p.Create[i]
		mem, disk := uint64(n.MemoryMB)<<20, uint64(n.DiskGB+n.DataDiskGB)<<30
		bestScore := math.MaxInt
		var best *capacity
		for _, h := range available {
			if n.PVENode != "" && n.PVENode != h.node {
				continue
			}
			if n.CPU > h.cpu || mem > h.memory || disk > disks[h.diskKey] {
				continue
			}
			score := h.usedNodes
			if n.Role == "server" {
				score += h.usedServers * 1000000
			}
			if best == nil || score < bestScore || score == bestScore && h.node < best.node {
				best, bestScore = h, score
			}
		}
		if best == nil {
			return fmt.Errorf("insufficient CPU, memory, or %s capacity for %s (requested PVE node %q)", storage, n.Name, n.PVENode)
		}
		n.PVENode = best.node
		best.memory -= mem
		disks[best.diskKey] -= disk
		best.usedNodes++
		if n.Role == "server" {
			best.usedServers++
		}
	}
	return nil
}
