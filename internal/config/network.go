package config

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
)

type BridgeSnapshot struct {
	CIDR         string
	Gateway      string
	Nameservers  []string
	SearchDomain string
}

func (n Network) validate() error {
	if !resourceID.MatchString(n.Bridge) || len(n.Bridge) > 15 {
		return errors.New("network.bridge must be a valid Linux interface name")
	}
	if n.VLANTag < 0 || n.VLANTag > 4094 {
		return errors.New("network.vlanTag must be between 0 and 4094")
	}
	for _, value := range []struct{ name, ip string }{
		{"gateway", n.Gateway}, {"controlPlaneVIP", n.ControlPlaneVIP},
	} {
		if value.ip == "" {
			continue
		}
		if _, err := parseIPv4(value.ip); err != nil {
			return fmt.Errorf("network.%s: %w", value.name, err)
		}
	}
	for _, server := range n.Nameservers {
		ip, err := netip.ParseAddr(server)
		if err != nil || ip.Zone() != "" || ip.IsUnspecified() {
			return fmt.Errorf("network.nameservers contains invalid IP %q", server)
		}
	}
	if n.SearchDomain != "" {
		domains := strings.Fields(n.SearchDomain)
		if len(domains) == 0 || strings.ContainsAny(n.SearchDomain, "\r\n") {
			return errors.New("network.searchDomain must contain DNS names on a single line")
		}
		for _, domain := range domains {
			if !isDNSName(domain) {
				return fmt.Errorf("invalid network.searchDomain %q", domain)
			}
		}
	}
	if n.IPRange != "" {
		if _, _, err := parseRange(n.IPRange); err != nil {
			return err
		}
	}
	return nil
}

// ResolveNetwork inherits missing fields and assigns the first available
// address in ipRange to each implicit node, in YAML order.
func (c *Cluster) ResolveNetwork(bridge BridgeSnapshot) error {
	network := c.Network
	setDefault(&network.CIDR, bridge.CIDR)
	setDefault(&network.Gateway, bridge.Gateway)
	setDefault(&network.SearchDomain, bridge.SearchDomain)
	if len(network.Nameservers) == 0 {
		network.Nameservers = slices.Clone(bridge.Nameservers)
	}
	if err := network.validate(); err != nil {
		return err
	}
	subnet, err := netip.ParsePrefix(network.CIDR)
	if err != nil || !subnet.Addr().Is4() {
		return fmt.Errorf("network.cidr %q must be an IPv4 subnet; configure it explicitly if it cannot be inherited", network.CIDR)
	}
	subnet = subnet.Masked()
	network.CIDR = subnet.String()
	nodes := slices.Clone(c.Nodes)
	if err := allocateIPs(network, subnet, nodes); err != nil {
		return err
	}
	c.Network = network
	c.Nodes = nodes
	return nil
}

func allocateIPs(network Network, subnet netip.Prefix, nodes []Node) error {
	start, end, err := parseRange(network.IPRange)
	if err != nil {
		return err
	}
	if start.IsValid() && (!subnet.Contains(start) || !subnet.Contains(end)) {
		return fmt.Errorf("network.ipRange %q is outside subnet %s", network.IPRange, subnet)
	}
	reserved := make(map[netip.Addr]string, len(nodes)+4)
	reserved[subnet.Addr()] = "the network address"
	last := broadcastIP(subnet)
	if last != subnet.Addr() {
		reserved[last] = "the broadcast address"
	}
	reserve := func(value, owner string) error {
		if value == "" {
			return nil
		}
		ip, err := parseIPv4(value)
		if err != nil {
			return fmt.Errorf("%s: %w", owner, err)
		}
		if !subnet.Contains(ip) {
			return fmt.Errorf("%s IP %s is outside subnet %s", owner, ip, subnet)
		}
		if prior, exists := reserved[ip]; exists {
			return fmt.Errorf("%s IP %s conflicts with %s", owner, ip, prior)
		}
		reserved[ip] = owner
		return nil
	}
	if err := reserve(network.Gateway, "network.gateway"); err != nil {
		return err
	}
	if err := reserve(network.ControlPlaneVIP, "network.controlPlaneVIP"); err != nil {
		return err
	}
	for _, node := range nodes {
		if err := reserve(node.IP, fmt.Sprintf("node %q", node.Name)); err != nil {
			return err
		}
	}
	next := start
	for i := range nodes {
		node := &nodes[i]
		if node.IP != "" {
			continue
		}
		for next.IsValid() && next.Compare(end) <= 0 && reserved[next] != "" {
			next = next.Next()
		}
		if !next.IsValid() || next.Compare(end) > 0 {
			return fmt.Errorf("network.ipRange %q exhausted while assigning node %q", network.IPRange, node.Name)
		}
		node.IP = next.String()
		next = next.Next()
	}
	return nil
}

func parseIPv4(value string) (netip.Addr, error) {
	address, err := netip.ParseAddr(value)
	if err != nil || !address.Is4() {
		return netip.Addr{}, fmt.Errorf("expected an IPv4 address, got %q", value)
	}
	return address, nil
}

func parseRange(value string) (netip.Addr, netip.Addr, error) {
	if value == "" {
		return netip.Addr{}, netip.Addr{}, nil
	}
	a, b, _ := strings.Cut(value, "-")
	first, firstErr := parseIPv4(strings.TrimSpace(a))
	last, lastErr := parseIPv4(strings.TrimSpace(b))
	if firstErr != nil || lastErr != nil || first.Compare(last) > 0 {
		return netip.Addr{}, netip.Addr{}, fmt.Errorf("network.ipRange %q must be an ascending IPv4 range such as 192.0.2.201-192.0.2.220", value)
	}
	return first, last, nil
}

func broadcastIP(subnet netip.Prefix) netip.Addr {
	address := subnet.Addr().As4()
	last := binary.BigEndian.Uint32(address[:]) | uint32((uint64(1)<<(32-subnet.Bits()))-1)
	binary.BigEndian.PutUint32(address[:], last)
	return netip.AddrFrom4(address)
}
