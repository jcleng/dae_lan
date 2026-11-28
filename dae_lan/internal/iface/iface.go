// Package iface inspects host network interfaces.
//
// dae_lan needs two facts about a lan_interface:
//   - does it exist (docker bridge cards appear and disappear with compose)
//   - what source subnets live on it, because dae routes by source IP (sip()),
//     not by ingress interface, so the subnet is how a binding is expressed
//     to the datapath.
package iface

import (
	"fmt"
	"net"
	"path"
	"sort"
	"strings"

)

// Info describes one resolved interface.
type Info struct {
	Name string
	// Subnets are the IPv4/IPv6 CIDRs configured on the interface.
	Subnets []net.IPNet
}

// List returns every interface that matches one of the configured patterns.
// Patterns support a trailing "*" wildcard ("br-*") so a fleet of docker
// bridges can be bound before they exist.
func List(patterns []string) ([]Info, error) {
	links, err := net.Interfaces()
	if err != nil {
		return nil, fmt.Errorf("list interfaces: %w", err)
	}

	var out []Info
	seen := make(map[string]bool)
	for _, pattern := range patterns {
		for _, link := range links {
			if link.Name == "lo" {
				continue
			}
			if !matchPattern(pattern, link.Name) {
				continue
			}
			if seen[link.Name] {
				continue
			}
			seen[link.Name] = true
			info, err := inspect(link)
			if err != nil {
				return nil, err
			}
			out = append(out, info)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}


// Bindable returns every interface dae_lan can reasonably offer as a
// lan_interface, discovered by properties rather than by name.
//
// Name-based discovery (br-*/docker*) silently hid non-docker bridges such as
// waydroid0, virbr0, podman0 or a TUN device, even though dae_lan's whole
// premise is "bind any LAN interface to a node". The rules here are:
//
//   - skip loopback
//   - skip dae's own devices (dae0 / dae0peer); proxying them is a loop
//   - skip interfaces with no usable unicast address: an unnumbered veth has
//     no subnet, so it cannot be expressed as a sip() rule
//   - skip WAN candidates? No: the operator decides. A physical NIC is only
//     shown, never bound implicitly.
//
// Down interfaces are included so a bridge that is briefly down is still
// visible; their subnets simply come out empty.
func Bindable() ([]Info, error) {
	links, err := net.Interfaces()
	if err != nil {
		return nil, fmt.Errorf("list interfaces: %w", err)
	}
	var out []Info
	for _, link := range links {
		if !isBindableName(link.Name) {
			continue
		}
		info, err := inspect(link)
		if err != nil {
			return nil, err
		}
		if len(info.Subnets) == 0 {
			continue
		}
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// isBindableName rejects devices that must never be proxied.
func isBindableName(name string) bool {
	switch name {
	case "lo", "dae0", "dae0peer", "daens":
		return false
	}
	// veth devices are NOT excluded by name: a veth with an address is a
	// legitimate lan_interface. The subnet check below drops the unnumbered
	// ones (the host side of every container), which is the real criterion.
	return true
}

// Exists reports whether the pattern matches at least one live interface.
func Exists(pattern string) bool {
	links, err := net.Interfaces()
	if err != nil {
		return false
	}
	for _, link := range links {
		if link.Name != "lo" && matchPattern(pattern, link.Name) {
			return true
		}
	}
	return false
}

func matchPattern(pattern, name string) bool {
	if strings.ContainsAny(pattern, "*?[") {
		ok, err := path.Match(pattern, name)
		return err == nil && ok
	}
	return pattern == name
}

func inspect(link net.Interface) (Info, error) {
	info := Info{Name: link.Name}
	addrs, err := link.Addrs()
	if err != nil {
		return info, fmt.Errorf("interface %s: addrs: %w", link.Name, err)
	}
	for _, addr := range addrs {
		ipNet, ok := addr.(*net.IPNet)
		if !ok {
			continue
		}
		// Skip loopback and link-local addresses. A bridge always carries
		// fe80::/64, which every interface shares: emitting it as a sip()
		// rule would make all bound bridges match the same subnet and route
		// each other's IPv6 traffic to the wrong node.
		if ipNet.IP.IsLoopback() || ipNet.IP.IsLinkLocalUnicast() || ipNet.IP.IsLinkLocalMulticast() {
			continue
		}
		// Normalise to the network address so sip() rules are stable.
		network := net.IPNet{IP: ipNet.IP.Mask(ipNet.Mask), Mask: ipNet.Mask}
		info.Subnets = append(info.Subnets, network)
	}
	return info, nil
}

// ResolveSubnets returns the subnet strings for a set of bound interfaces.
// It is what the routing generator consumes.
func ResolveSubnets(names []string) (map[string][]string, error) {
	out := make(map[string][]string, len(names))
	for _, name := range names {
		infos, err := List([]string{name})
		if err != nil {
			return nil, err
		}
		if len(infos) == 0 {
			continue
		}
		for _, info := range infos {
			for _, subnet := range info.Subnets {
				out[info.Name] = append(out[info.Name], subnet.String())
			}
		}
	}
	return out, nil
}
