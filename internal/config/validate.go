package config

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

var (
	dnsLabel       = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)
	resourceID     = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_.-]*$`)
	machineUser    = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	releaseVersion = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+([+-][0-9A-Za-z][0-9A-Za-z.+-]*)?$`)
)

func (c *Cluster) ValidateStatic() error {
	if c.APIVersion != APIVersion {
		return fmt.Errorf("apiVersion must be %q", APIVersion)
	}
	if c.Kind != Kind {
		return fmt.Errorf("kind must be %q", Kind)
	}
	if len(c.Metadata.Name) > 40 || !dnsLabel.MatchString(c.Metadata.Name) {
		return errors.New("metadata.name must be a DNS-1123 label of 1 to 40 characters")
	}
	if err := c.Provider.validate(); err != nil {
		return err
	}
	if err := c.Kubernetes.validate(); err != nil {
		return err
	}
	if err := c.Mirror.Validate(); err != nil {
		return err
	}
	if err := c.Network.validate(); err != nil {
		return err
	}
	if err := c.validateNodes(); err != nil {
		return err
	}
	// Validate address relationships immediately when the entire network is explicit.
	// Resolve on a copy so static validation does not assign addresses.
	if c.Network.CIDR != "" {
		copy := *c
		return copy.ResolveNetwork(BridgeSnapshot{})
	}
	return nil
}

func (p Provider) validate() error {
	if p.Type != "proxmox" {
		return fmt.Errorf("unsupported provider.type %q, expected proxmox", p.Type)
	}
	cfg := p.Proxmox
	if _, err := netip.ParseAddr(cfg.SSH.Host); err != nil && !isDNSName(cfg.SSH.Host) {
		return errors.New("provider.proxmox.ssh.host must be an IP address or hostname")
	}
	if cfg.SSH.Port < 1 || cfg.SSH.Port > 65535 {
		return errors.New("provider.proxmox.ssh.port must be between 1 and 65535")
	}
	if cfg.SSH.User == "" || strings.ContainsAny(cfg.SSH.User, " \r\t\n@\x00") {
		return errors.New("provider.proxmox.ssh.user must be a nonempty login name")
	}
	switch cfg.ProxyJump {
	case "auto", "true", "false":
	default:
		return fmt.Errorf("invalid provider.proxmox.proxyJump %q, expected auto, true or false", cfg.ProxyJump)
	}
	if cfg.Storage != "" && !resourceID.MatchString(cfg.Storage) {
		return errors.New("invalid provider.proxmox.storage ID")
	}
	if !resourceID.MatchString(cfg.ImportStorage) {
		return errors.New("invalid provider.proxmox.importStorage ID")
	}
	if cfg.VMIDStart < 100 || cfg.VMIDStart > 999999999 {
		return errors.New("provider.proxmox.vmidStart must be between 100 and 999999999")
	}
	if cfg.Template.VMID < 100 || cfg.Template.VMID > 999999999 {
		return errors.New("provider.proxmox.template.vmid must be between 100 and 999999999")
	}
	if cfg.Template.OSFamily != "debian" {
		return fmt.Errorf("unsupported provider.proxmox.template.osFamily %q, expected debian", cfg.Template.OSFamily)
	}
	return ValidateImageRef(cfg.Template.Image)
}

func (k Kubernetes) validate() error {
	switch k.Engine {
	case "k3s":
	case "kubeadm":
		return errors.New("kubernetes.engine kubeadm is reserved and not yet implemented")
	default:
		return fmt.Errorf("unsupported kubernetes.engine %q, expected k3s", k.Engine)
	}
	if !releaseVersion.MatchString(k.Version) {
		return errors.New("kubernetes.version must be a release tag such as v1.32.3+k3s1")
	}
	defaults := k.NodeDefaults
	if !machineUser.MatchString(defaults.User) {
		return errors.New("invalid kubernetes.nodeDefaults.user")
	}
	if err := validateResources("kubernetes.nodeDefaults", defaults.CPU, defaults.MemoryMB, defaults.DiskGB); err != nil {
		return err
	}
	return validateDataDisk("kubernetes.nodeDefaults", defaults.DataDiskGB, defaults.DataDiskMountPath)
}

func (c *Cluster) validateNodes() error {
	names := make(map[string]bool, len(c.Nodes))
	addresses := make(map[string]string, len(c.Nodes))
	serverCount := 0
	for _, node := range c.Nodes {
		if len(node.Name) > 63 || !dnsLabel.MatchString(node.Name) {
			return fmt.Errorf("node name %q is not a DNS-1123 hostname", node.Name)
		}
		if names[node.Name] {
			return fmt.Errorf("duplicate node name %q", node.Name)
		}
		names[node.Name] = true
		switch node.Role {
		case "server":
			serverCount++
		case "agent":
		default:
			return fmt.Errorf("node %q has invalid role %q, expected server or agent", node.Name, node.Role)
		}
		if node.PVENode != "" && !isDNSName(node.PVENode) {
			return fmt.Errorf("node %q has invalid pveNode %q", node.Name, node.PVENode)
		}
		if err := validateResources(fmt.Sprintf("node %q", node.Name), node.CPU, node.MemoryMB, node.DiskGB); err != nil {
			return err
		}
		if err := validateDataDisk(fmt.Sprintf("node %q", node.Name), node.DataDiskGB, node.DataDiskMountPath); err != nil {
			return err
		}
		if node.IP == "" {
			if c.Network.IPRange == "" {
				return fmt.Errorf("node %q needs an IP or network.ipRange", node.Name)
			}
			continue
		}
		if _, err := parseIPv4(node.IP); err != nil {
			return fmt.Errorf("node %q: %w", node.Name, err)
		}
		if previous, exists := addresses[node.IP]; exists {
			return fmt.Errorf("duplicate IP %s for nodes %q and %q", node.IP, previous, node.Name)
		}
		addresses[node.IP] = node.Name
	}
	if serverCount == 0 {
		return errors.New("nodes must include at least one server")
	}
	return nil
}

func validateResources(path string, cpu, memory, disk int) error {
	for _, field := range []struct {
		name  string
		value int
	}{{"cpu", cpu}, {"memoryMB", memory}, {"diskGB", disk}} {
		if field.value < 1 {
			return fmt.Errorf("%s.%s must be positive", path, field.name)
		}
	}
	return nil
}

func validateDataDisk(path string, dataDiskGB int, mountPath string) error {
	if dataDiskGB < 0 {
		return fmt.Errorf("%s.dataDiskGB must be non-negative", path)
	}
	if mountPath != "" {
		if !strings.HasPrefix(mountPath, "/") || mountPath == "/" || strings.ContainsAny(mountPath, " \t\r\n\x00") {
			return fmt.Errorf("%s.dataDiskMountPath %q must be a non-root absolute path without whitespace", path, mountPath)
		}
	}
	return nil
}

func isDNSName(value string) bool {
	value = strings.TrimSuffix(value, ".")
	if len(value) > 253 {
		return false
	}
	for label := range strings.SplitSeq(strings.ToLower(value), ".") {
		if len(label) > 63 || !dnsLabel.MatchString(label) {
			return false
		}
	}
	return true
}

func (m Mirror) Validate() error {
	switch m.Profile {
	case "", "cn", "default":
	default:
		return fmt.Errorf("invalid mirror.profile %q, expected cn or default", m.Profile)
	}
	switch m.TransferMode {
	case "", "auto", "pve-direct", "local-upload":
	default:
		return fmt.Errorf("invalid mirror.transferMode %q, expected auto, pve-direct or local-upload", m.TransferMode)
	}
	for _, field := range []struct{ path, value string }{
		{"aptMirror", m.AptMirror}, {"k3sInstallURL", m.K3sInstallURL}, {"k3sDownloadBase", m.K3sDownloadBase},
	} {
		if field.value == "" {
			continue
		}
		parsed, err := ParseHTTPURL(field.value)
		if err != nil {
			return fmt.Errorf("mirror.%s: %w", field.path, err)
		}
		if field.path != "k3sInstallURL" && parsed.RawQuery != "" {
			return fmt.Errorf("mirror.%s cannot include a query string", field.path)
		}
	}
	for name, registry := range m.Registries {
		if name != "*" {
			parsed, err := ParseHTTPURL("https://" + name)
			if err != nil || parsed.Host != name {
				return fmt.Errorf("invalid mirror registry name %q", name)
			}
		}
		if len(registry.Endpoints) == 0 {
			return fmt.Errorf("mirror registry %q requires at least one endpoint", name)
		}
		for _, endpoint := range registry.Endpoints {
			if _, err := ParseHTTPURL(endpoint); err != nil {
				return fmt.Errorf("mirror registry %q: %w", name, err)
			}
		}
	}
	return nil
}

// ParseHTTPURL validates a network source before it is used by curl or net/http.
func ParseHTTPURL(value string) (*url.URL, error) {
	parsed, err := url.Parse(value)
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") ||
		parsed.Hostname() == "" || parsed.User != nil || parsed.Fragment != "" ||
		strings.ContainsAny(value, " \r\n\t") {
		return nil, errors.New("expected an HTTP(S) URL with a host, without user info or fragment")
	}
	if _, err := netip.ParseAddr(parsed.Hostname()); err != nil && !isDNSName(parsed.Hostname()) {
		return nil, errors.New("expected an HTTP(S) URL with a valid hostname")
	}
	if port := parsed.Port(); port != "" {
		number, err := strconv.Atoi(port)
		if err != nil || number < 1 || number > 65535 {
			return nil, errors.New("HTTP(S) URL port must be between 1 and 65535")
		}
	}
	return parsed, nil
}

var imageFilename = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.+-]*$`)

// ValidateImageRef checks syntax without resolving the selected mirror.
func ValidateImageRef(ref string) error {
	switch ref {
	case "debian-12", "debian-13", "ubuntu-24.04":
		return nil
	}
	if parsed, err := ParseHTTPURL(ref); err == nil && parsed.Scheme == "https" {
		name := parsed.Path[strings.LastIndexByte(parsed.Path, '/')+1:]
		if imageFilename.MatchString(name) {
			return nil
		}
	} else if storage, name, ok := strings.Cut(ref, ":import/"); ok {
		if resourceID.MatchString(storage) && imageFilename.MatchString(name) {
			return nil
		}
	}
	return errors.New("provider.proxmox.template.image must be a known preset, a storage:import/file volume or an HTTPS image URL")
}
