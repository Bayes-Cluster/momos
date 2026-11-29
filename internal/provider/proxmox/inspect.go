package proxmox

import (
	"context"
	"fmt"
	"net/netip"
	"path"
	"slices"
	"sort"
	"strings"

	"github.com/Bayes-Cluster/momos/internal/provider"
)

func (p *ProxmoxSSHProvider) Inspect(ctx context.Context) (*provider.InfraSnapshot, error) {
	entry, err := p.entryNode(ctx)
	if err != nil {
		return nil, err
	}
	s := &provider.InfraSnapshot{EntryNode: entry, VMIDs: make(map[int]bool)}
	nodes, err := p.resources(ctx, "node")
	if err != nil {
		return nil, err
	}
	for _, row := range nodes {
		if row.Type != "node" {
			continue
		}
		h := provider.Host{Name: row.Node, Online: row.Status == "online", CPU: row.MaxCPU, MemoryAvailable: difference(row.MaxMem, row.Mem)}
		if h.Online {
			var status struct {
				CPUInfo struct {
					CPUs int
					Arch string
				}
				Memory struct{ Total, Used uint64 }
			}
			if err := p.api(ctx, &status, "/nodes/"+h.Name+"/status"); err != nil {
				return nil, err
			}
			h.Arch = status.CPUInfo.Arch
			if status.CPUInfo.CPUs > 0 {
				h.CPU = status.CPUInfo.CPUs
			}
			if status.Memory.Total > 0 {
				h.MemoryAvailable = difference(status.Memory.Total, status.Memory.Used)
			}
		}
		s.Nodes = append(s.Nodes, h)
	}
	sort.Slice(s.Nodes, func(i, j int) bool { return s.Nodes[i].Name < s.Nodes[j].Name })
	networks, err := checked(ctx, p.runner, "cat /etc/network/interfaces")
	if err != nil {
		return nil, err
	}
	resolver, err := checked(ctx, p.runner, "cat /etc/resolv.conf")
	if err != nil {
		return nil, err
	}
	s.Bridges = readBridges(networks, resolver)
	if err := p.inspectStorage(ctx, s); err != nil {
		return nil, err
	}
	vms, err := p.resources(ctx, "vm")
	if err != nil {
		return nil, err
	}
	for _, row := range vms {
		if row.VMID > 0 {
			s.VMIDs[row.VMID] = true
		}
	}
	return s, nil
}

func storageConfig(contents string) map[string]provider.Storage {
	defs := make(map[string]provider.Storage)
	var current provider.Storage
	for _, line := range strings.Split(contents, "\n") {
		f := words(line)
		if len(f) < 2 {
			continue
		}
		switch {
		case strings.HasSuffix(f[0], ":"):
			current = provider.Storage{Name: f[1], Type: strings.TrimSuffix(f[0], ":")}
		case current.Name == "":
			continue
		case f[0] == "path":
			current.Path = f[1]
		case f[0] == "pool":
			current.Pool = strings.SplitN(f[1], "/", 2)[0]
		case f[0] == "content":
			current.Content = strings.Split(f[1], ",")
		case f[0] == "shared":
			current.Shared = f[1] == "1"
		case f[0] == "content-dirs":
			for _, dir := range strings.Split(f[1], ",") {
				if key, value, _ := strings.Cut(dir, "="); key == "import" {
					current.ImportPath = value
				}
			}
		}
		defs[current.Name] = current
	}
	return defs
}

func (p *ProxmoxSSHProvider) inspectStorage(ctx context.Context, s *provider.InfraSnapshot) error {
	rows, err := p.resources(ctx, "storage")
	if err != nil {
		return err
	}
	conf, err := checked(ctx, p.runner, "cat /etc/pve/storage.cfg")
	if err != nil {
		return err
	}
	defs := storageConfig(conf)
	pools := make(map[string]uint64)
	for _, row := range rows {
		if row.Storage == "" {
			continue
		}
		st := defs[row.Storage]
		st.Name, st.Node = row.Storage, row.Node
		st.Shared = st.Shared || bool(row.Shared)
		if row.Content != "" {
			st.Content = strings.Split(row.Content, ",")
		}
		st.Available = row.Status == "available" || row.Status == "online" || row.Status == "" && row.MaxDisk > 0
		st.Free = difference(row.MaxDisk, row.Disk)
		if st.Type == "dir" && st.Available && st.Path != "" {
			out, err := p.onNode(ctx, st.Node, command("findmnt", "-n", "-o", "FSTYPE,SOURCE", "--target", st.Path))
			if err != nil {
				return fmt.Errorf("identify backing filesystem of %s on %s: %w", st.Name, st.Node, err)
			}
			f := strings.Fields(out)
			if len(f) >= 2 && f[0] == "zfs" {
				st.Pool = strings.SplitN(f[1], "/", 2)[0]
			}
		}
		s.Storages = append(s.Storages, st)
		if !st.Available {
			continue
		}
		key := st.Node + "/storage/" + st.Name
		if st.Shared {
			key = "shared/" + st.Name
		} else if st.Pool != "" {
			key = st.Node + "/zfs/" + st.Pool
		}
		value, seen := pools[key]
		if !seen || st.Free < value {
			pools[key] = st.Free
		}
		if st.Type != "dir" || !slices.Contains(st.Content, "import") {
			continue
		}
		var volumes []struct{ VolID, Format string }
		if err := p.api(ctx, &volumes, fmt.Sprintf("/nodes/%s/storage/%s/content", st.Node, st.Name), "--content", "import"); err != nil {
			return err
		}
		for _, v := range volumes {
			if strings.HasPrefix(v.VolID, st.Name+":import/") && strings.EqualFold(path.Ext(v.VolID), ".qcow2") {
				s.Images = append(s.Images, provider.Image{Volume: v.VolID, Node: st.Node})
			}
		}
	}
	for _, free := range pools {
		s.DiskAvailable += free
	}
	slices.SortFunc(s.Images, func(a, b provider.Image) int { return strings.Compare(a.Volume+" "+a.Node, b.Volume+" "+b.Node) })
	return nil
}

func words(line string) []string {
	line, _, _ = strings.Cut(line, "#")
	return strings.Fields(line)
}

func readBridges(interfaces, resolver string) map[string]provider.Bridge {
	var common provider.Bridge
	for _, line := range strings.Split(resolver, "\n") {
		f := words(line)
		if len(f) < 2 {
			continue
		}
		switch f[0] {
		case "nameserver":
			common.Nameservers = append(common.Nameservers, f[1])
		case "domain", "search":
			common.SearchDomain = strings.Join(f[1:], " ")
		}
	}
	out := make(map[string]provider.Bridge)
	var current string
	var defaultGateway string
	for _, line := range strings.Split(interfaces, "\n") {
		f := words(line)
		if len(f) < 2 {
			continue
		}
		if f[0] == "iface" {
			current = ""
			if len(f) >= 4 && f[2] == "inet" {
				current = f[1]
				if strings.HasPrefix(current, "vmbr") {
					out[current] = common
				}
			}
			continue
		}
		if current == "" {
			continue
		}
		b, found := out[current]
		switch f[0] {
		case "address":
			if prefix, err := netip.ParsePrefix(f[1]); err == nil && prefix.Addr().Is4() {
				b.CIDR = prefix.Masked().String()
			} else if addr, err := netip.ParseAddr(f[1]); err == nil && addr.Is4() {
				b.CIDR = addr.String()
			}
		case "netmask":
			if addr, err := netip.ParseAddr(b.CIDR); err == nil {
				if bits := maskBits(f[1]); bits >= 0 {
					b.CIDR = netip.PrefixFrom(addr, bits).Masked().String()
				}
			}
		case "gateway":
			b.Gateway = f[1]
			if defaultGateway == "" {
				defaultGateway = b.Gateway
			}
		}
		if found {
			out[current] = b
		}
	}
	for name, b := range out {
		if b.Gateway == "" {
			if prefix, err := netip.ParsePrefix(b.CIDR); err == nil {
				if gateway, err := netip.ParseAddr(defaultGateway); err == nil && prefix.Contains(gateway) {
					b.Gateway = defaultGateway
				}
			}
		}
		out[name] = b
	}
	return out
}

func maskBits(value string) int {
	ip, err := netip.ParseAddr(value)
	if err != nil || !ip.Is4() {
		return -1
	}
	v := ip.As4()
	bits, zero := 0, false
	for _, octet := range v {
		for bit := 7; bit >= 0; bit-- {
			if octet&(1<<bit) == 0 {
				zero = true
			} else if zero {
				return -1
			} else {
				bits++
			}
		}
	}
	return bits
}
