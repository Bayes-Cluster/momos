package proxmox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/Bayes-Cluster/momos/internal/provider"
)

const marker = "# momos-meta:v1\n"

type metadata struct {
	Cluster   string `json:"cluster"`
	Name      string `json:"nodeName"`
	Role      string `json:"role"`
	IP        string `json:"ip"`
	ManagedBy string `json:"managedBy"`
}

func ownership(cfg map[string]json.RawMessage, cluster string) (metadata, bool) {
	var m metadata
	description, ok := strings.CutPrefix(field(cfg, "description"), marker)
	if !ok || json.Unmarshal([]byte(description), &m) != nil {
		return m, false
	}
	addr, err := netip.ParseAddr(m.IP)
	return m, m.ManagedBy == "momos" && m.Cluster == cluster && cluster != "" &&
		(m.Role == "server" || m.Role == "agent") && m.Name != "" && err == nil && addr.Is4() &&
		tagsHave(field(cfg, "tags"), "momos", "momos-cluster-"+cluster, "momos-role-"+m.Role) &&
		!configFlag(cfg, "template")
}

func (p *ProxmoxSSHProvider) ListClusterMachines(ctx context.Context, cluster string) ([]provider.Machine, error) {
	rows, err := p.resources(ctx, "vm")
	if err != nil {
		return nil, err
	}
	out := make([]provider.Machine, 0)
	for _, row := range rows {
		if row.Type != "qemu" || !tagsHave(row.Tags, "momos", "momos-cluster-"+cluster) {
			continue
		}
		cfg, err := p.vmConfig(ctx, row)
		if err != nil {
			return nil, err
		}
		meta, owned := ownership(cfg, cluster)
		if owned {
			cpu := row.MaxCPU
			if cores, err := strconv.Atoi(field(cfg, "cores")); err == nil {
				sockets, _ := strconv.Atoi(field(cfg, "sockets"))
				cpu = cores * max(1, sockets)
			}
			memory := int(row.MaxMem >> 20)
			if configured, err := strconv.Atoi(field(cfg, "memory")); err == nil {
				memory = configured
			}
			disk := row.MaxDisk
			if configured := diskBytes(field(cfg, "scsi0")); configured > 0 {
				disk = configured
			}
			out = append(out, provider.Machine{VMID: row.VMID, PVENode: row.Node, Cluster: cluster,
				Name: meta.Name, Role: meta.Role, IP: meta.IP, Status: row.Status, CPU: cpu,
				MemoryMB: memory, DiskGB: int(disk >> 30), DataDiskGB: int(diskBytes(field(cfg, "scsi1")) >> 30)})
		}
	}
	slices.SortFunc(out, func(a, b provider.Machine) int { return a.VMID - b.VMID })
	return out, nil
}

func (p *ProxmoxSSHProvider) CheckIPConflicts(ctx context.Context, ips []string, ignoreCluster string) ([]provider.IPConflict, error) {
	if len(ips) == 0 {
		return nil, nil
	}
	want := make(map[string]bool, len(ips))
	for _, ip := range ips {
		a, err := netip.ParseAddr(ip)
		if err != nil || !a.Is4() {
			return nil, fmt.Errorf("invalid IPv4 address %q", ip)
		}
		want[ip] = true
	}
	rows, err := p.resources(ctx, "vm")
	if err != nil {
		return nil, err
	}
	conflicts := make(map[string]provider.IPConflict)
	for _, row := range rows {
		if row.Type != "qemu" || row.Template {
			continue
		}
		cfg, err := p.vmConfig(ctx, row)
		if err != nil {
			return nil, err
		}
		if _, owned := ownership(cfg, ignoreCluster); owned {
			continue
		}
		for key := range cfg {
			if !strings.HasPrefix(key, "ipconfig") {
				continue
			}
			for _, pair := range strings.Split(field(cfg, key), ",") {
				if value, ok := strings.CutPrefix(pair, "ip="); ok {
					ip, _, _ := strings.Cut(value, "/")
					if want[ip] {
						conflicts[ip] = provider.IPConflict{IP: ip, Source: "PVE VM configuration", VMID: row.VMID}
					}
				}
			}
		}
	}
	var out []provider.IPConflict
	for _, ip := range ips {
		if conflict, ok := conflicts[ip]; ok {
			out = append(out, conflict)
			continue
		}
		ping, err := p.runner.Run(ctx, command("ping", "-c", "1", "-W", "1", ip))
		if err != nil {
			return nil, err
		}
		if ping.ExitCode > 1 {
			return nil, fmt.Errorf("PVE ping %s failed: %s", ip, ping.Stderr)
		}
		neigh, err := checked(ctx, p.runner, command("ip", "neigh", "show", ip))
		if err != nil {
			return nil, err
		}
		for _, line := range strings.Split(neigh, "\n") {
			f := strings.Fields(line)
			if len(f) > 0 && f[0] == ip && slices.Contains(f, "lladdr") &&
				!slices.Contains(f, "FAILED") && !slices.Contains(f, "INCOMPLETE") {
				out = append(out, provider.IPConflict{IP: ip, Source: "PVE neighbor table"})
				break
			}
		}
		if ping.ExitCode == 0 && (len(out) == 0 || out[len(out)-1].IP != ip) {
			out = append(out, provider.IPConflict{IP: ip, Source: "PVE ping"})
		}
	}
	return out, nil
}

func (p *ProxmoxSSHProvider) reserve(rows []resource, start, end, step int) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, row := range rows {
		p.ids[row.VMID] = true
	}
	for id := start; id != end; id += step {
		if !p.ids[id] {
			p.ids[id] = true
			return id, nil
		}
	}
	return 0, errors.New("no free PVE VMID")
}

func (p *ProxmoxSSHProvider) CreateMachine(ctx context.Context, spec provider.MachineSpec) (*provider.Machine, error) {
	m := spec.Machine
	if !nodeWord.MatchString(m.Cluster) || !nodeWord.MatchString(m.Name) || (m.Role != "server" && m.Role != "agent") {
		return nil, errors.New("invalid machine identity")
	}
	addr, err := netip.ParseAddr(m.IP)
	if err != nil || !addr.Is4() || spec.Prefix < 1 || spec.Prefix > 30 {
		return nil, errors.New("invalid machine IPv4 configuration")
	}
	tpl := spec.Template
	if m.PVENode == "" {
		m.PVENode = tpl.Node
	}
	// Serialize VM clone/disk mutations per PVE node to avoid PVE storage lock timeouts (e.g. ZFS).
	lock := p.nodeLock(m.PVENode)
	lock.Lock()
	defer lock.Unlock()
	if tpl.Node != m.PVENode && !tpl.Shared {
		replica, err := p.ensureReplica(ctx, tpl, m.PVENode)
		if err != nil {
			return nil, err
		}
		tpl = *replica
	}
	rows, err := p.resources(ctx, "vm")
	if err != nil {
		return nil, err
	}
	if spec.VMIDStart < 100 || spec.VMIDStart >= 1000000000 {
		return nil, errors.New("invalid starting VMID")
	}
	id, err := p.reserve(rows, spec.VMIDStart, 1000000000, 1)
	if err != nil {
		return nil, err
	}
	m.VMID = id
	sid := number(id)
	meta, err := json.Marshal(metadata{m.Cluster, m.Name, m.Role, m.IP, "momos"})
	if err != nil {
		return nil, err
	}
	desc := marker + string(meta)
	keys, err := p.stageKeys(ctx, m.PVENode, spec.PublicKeys)
	if err != nil {
		return nil, err
	}
	clone := []string{"qm", "clone", number(tpl.VMID), sid, "--name", m.Name, "--full", "1", "--storage", tpl.Spec.Storage, "--description", desc}
	if tpl.Node != m.PVENode {
		clone = append(clone, "--target", m.PVENode)
	}
	if _, err := p.onNode(ctx, tpl.Node, command(clone...)); err != nil {
		return nil, errors.Join(err, p.cleanup(ctx, m.PVENode, "rm", "-f", "--", keys))
	}
	network := "virtio,bridge=" + spec.Bridge
	if spec.VLANTag != 0 {
		network += ",tag=" + number(spec.VLANTag)
	}
	ipConfig := "ip=" + m.IP + "/" + number(spec.Prefix)
	if spec.Gateway != "" {
		ipConfig += ",gw=" + spec.Gateway
	}
	set := []string{"qm", "set", sid, "--ciuser", spec.User, "--sshkeys", keys, "--ipconfig0", ipConfig,
		"--cores", number(m.CPU), "--memory", number(m.MemoryMB), "--net0", network,
		"--tags", "momos;momos-cluster-" + m.Cluster + ";momos-role-" + m.Role, "--description", desc}
	if len(spec.Nameservers) > 0 {
		set = append(set, "--nameserver", strings.Join(spec.Nameservers, " "))
	}
	if spec.SearchDomain != "" {
		set = append(set, "--searchdomain", spec.SearchDomain)
	}
	if m.DataDiskGB > 0 {
		set = append(set, "--scsi1", fmt.Sprintf("%s:%d,discard=on,ssd=1", tpl.Spec.Storage, m.DataDiskGB))
	}
	_, setErr := p.onNode(ctx, m.PVENode, command(set...))
	cleanErr := p.cleanup(ctx, m.PVENode, "rm", "-f", "--", keys)
	if setErr != nil {
		// The clone received its exact ownership description atomically. Check it before rolling back.
		tidy := p.rollbackClone(ctx, m, desc)
		return nil, errors.Join(setErr, cleanErr, tidy)
	}
	if cleanErr != nil {
		return nil, cleanErr
	}
	if uint64(m.DiskGB)<<30 > tpl.DiskBytes {
		if _, err := p.onNode(ctx, m.PVENode, command("qm", "resize", sid, "scsi0", number(m.DiskGB)+"G")); err != nil {
			return nil, errors.Join(err, p.rollbackClone(ctx, m, desc))
		}
	}
	if err := p.StartMachine(ctx, m); err != nil {
		return nil, err
	}
	m.Status = "running"
	return &m, nil
}

func (p *ProxmoxSSHProvider) stageKeys(ctx context.Context, node string, keys []byte) (string, error) {
	if len(keys) == 0 {
		return "", errors.New("empty Cloud-Init public keys")
	}
	temp, err := checked(ctx, p.runner, "mktemp /tmp/momos-keys-XXXXXXXX.pub")
	if err != nil {
		return "", err
	}
	temp = strings.TrimSpace(temp)
	if !strings.HasPrefix(temp, "/tmp/momos-keys-") || !shellWord.MatchString(temp) {
		return "", errors.New("invalid PVE public key path")
	}
	if err := p.runner.Upload(ctx, keys, temp, 0600); err != nil {
		return "", errors.Join(err, p.cleanup(ctx, "", "rm", "-f", "--", temp))
	}
	entry, err := p.entryNode(ctx)
	if err != nil {
		return "", errors.Join(err, p.cleanup(ctx, "", "rm", "-f", "--", temp))
	}
	if node == entry {
		return temp, nil
	}
	if !nodeWord.MatchString(node) {
		return "", errors.Join(errors.New("invalid remote PVE node"), p.cleanup(ctx, "", "rm", "-f", "--", temp))
	}
	remoteTemp, err := p.onNode(ctx, node, "mktemp /tmp/momos-keys-XXXXXXXX.pub")
	remoteTemp = strings.TrimSpace(remoteTemp)
	if err == nil && (!strings.HasPrefix(remoteTemp, "/tmp/momos-keys-") || !shellWord.MatchString(remoteTemp)) {
		err = errors.New("invalid remote PVE public key path")
	}
	if err != nil {
		return "", errors.Join(err, p.cleanup(ctx, "", "rm", "-f", "--", temp))
	}
	_, copyErr := checked(ctx, p.runner, command("scp", "-q", "-B", "--", temp, node+":"+remoteTemp))
	err = errors.Join(copyErr, p.cleanup(ctx, "", "rm", "-f", "--", temp))
	if err != nil {
		return "", errors.Join(err, p.cleanup(ctx, node, "rm", "-f", "--", remoteTemp))
	}
	return remoteTemp, nil
}

func (p *ProxmoxSSHProvider) rollbackClone(ctx context.Context, m provider.Machine, desc string) error {
	cfg, err := p.vmConfig(context.WithoutCancel(ctx), resource{Node: m.PVENode, VMID: m.VMID})
	if err != nil {
		return err
	}
	if field(cfg, "description") != desc || field(cfg, "name") != m.Name || configFlag(cfg, "template") {
		return errors.New("refusing rollback of clone with changed identity")
	}
	return p.cleanup(ctx, m.PVENode, "qm", "destroy", number(m.VMID), "--purge", "1")
}

func (p *ProxmoxSSHProvider) currentMachine(ctx context.Context, m provider.Machine) (resource, error) {
	rows, err := p.resources(ctx, "vm")
	if err != nil {
		return resource{}, err
	}
	for _, row := range rows {
		if row.VMID != m.VMID || row.Type != "qemu" {
			continue
		}
		cfg, err := p.vmConfig(ctx, row)
		if err != nil {
			return resource{}, err
		}
		meta, owned := ownership(cfg, m.Cluster)
		if !owned || meta.Role != m.Role || meta.Name != m.Name || meta.IP != m.IP {
			return resource{}, fmt.Errorf("refusing operation on VM %d: ownership mismatch", m.VMID)
		}
		return row, nil
	}
	return resource{}, nil
}

func (p *ProxmoxSSHProvider) StartMachine(ctx context.Context, m provider.Machine) error {
	row, err := p.currentMachine(ctx, m)
	if err != nil || row.Status == "running" {
		return err
	}
	if row.VMID == 0 {
		return fmt.Errorf("VM %d disappeared before start", m.VMID)
	}
	_, err = p.onNode(ctx, row.Node, command("qm", "start", number(m.VMID)))
	return err
}

func (p *ProxmoxSSHProvider) ResizeMachine(ctx context.Context, m provider.Machine, cpu, memory, disk int) error {
	row, err := p.currentMachine(ctx, m)
	if err != nil {
		return err
	}
	if row.VMID == 0 {
		return fmt.Errorf("VM %d disappeared before resize", m.VMID)
	}
	if cpu != m.CPU || memory != m.MemoryMB {
		if _, err := p.onNode(ctx, row.Node, command("qm", "set", number(m.VMID), "--cores", number(cpu), "--memory", number(memory))); err != nil {
			return err
		}
	}
	if disk > m.DiskGB {
		_, err = p.onNode(ctx, row.Node, command("qm", "resize", number(m.VMID), "scsi0", number(disk)+"G"))
	}
	return err
}

func (p *ProxmoxSSHProvider) DeleteMachine(ctx context.Context, m provider.Machine) error {
	row, err := p.currentMachine(ctx, m)
	if err != nil || row.VMID == 0 {
		return err
	}
	id := number(row.VMID)
	if row.Status != "stopped" {
		if _, err := p.onNode(ctx, row.Node, command("qm", "shutdown", id, "--timeout", "60", "--forceStop", "1")); err != nil {
			return err
		}
		row, err = p.currentMachine(ctx, m)
		if err != nil || row.VMID == 0 {
			return err
		}
	}
	_, err = p.onNode(ctx, row.Node, command("qm", "destroy", id, "--purge", "1"))
	return err
}
