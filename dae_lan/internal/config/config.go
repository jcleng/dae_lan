// Package config implements dae_lan's own configuration format.
//
// dae_lan deliberately supports a much smaller config surface than dae:
//   - `node`     : the only traffic-carrying declaration (proxy node links).
//   - `bind`     : which lan_interface uses which node.
//   - `global`   : only the handful of options dae_lan actually needs.
//   - `api`      : the web UI listener.
//
// Anything that dae supports but dae_lan does not (subscription, group,
// routing rules, dns tuning, ...) is rejected at parse time so a user cannot
// believe they configured something that is silently ignored.
package config

import (
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/daeuniverse/dae/pkg/config_parser"
)

// Defaults for values a user usually does not want to write down.
const (
	DefaultTproxyPort = 12345
	DefaultAPIListen  = "0.0.0.0:8090"
	DefaultLogLevel   = "info"
)

// Bind couples one LAN interface with the node that should carry its traffic.
type Bind struct {
	// Interface is a Linux interface name, e.g. "br-1a99ccdb6959". A trailing
	// "*" wildcard (e.g. "br-*") is accepted and expanded at bind time.
	Interface string
	// Node is the key of a declared node.
	Node string
}

// Node is a single proxy node: a name plus a dae/outbound share link.
type Node struct {
	Name string
	Link string
}

// Global holds the few global options dae_lan exposes.
type Global struct {
	TproxyPort int
	LogLevel   string
	// WanInterface controls where dae reaches the internet from. "auto" lets
	// dae detect it. dae_lan only ever proxies LanInterface, everything else
	// is left alone.
	WanInterface string
	// AutoConfigKernelParameter enables dae's sysctl/firewall bootstrap.
	AutoConfigKernelParameter bool
	// SniffingTimeout is passed through to dae. dae_lan defaults it to dae's
	// own default rather than exposing it unless the user sets it.
	SniffingTimeout string
}

// API configures the web UI / HTTP API.
type API struct {
	Listen string
	Secret string
}

// Config is the whole dae_lan configuration.
// DNSSplit routes the named domains through a proxy node group instead of the
// local upstream. It is how a China-hosted dae_lan gets clean answers for
// domains that are polluted locally (Google Play sign-in is the usual reason).
type DNSSplit struct {
	// Domains are matched as suffixes (google.com covers *.google.com).
	Domains []string
	// Node is the node whose group resolves them; empty means "any bound node".
	Node string
}

// DNS configures dae's resolver.
//
// Defaults matter: an upstream that is only reachable on the host loopback
// (dnsmasq/v2raya on 127.0.0.1:53) does NOT exist inside daens, where dae
// resolves, so every query would fail with "use of closed network connection"
// and clients would get SERVFAIL. The default therefore uses public resolvers
// that are reachable over the routed network.
type DNS struct {
	// Upstream is an ordered list of "tag=url" resolvers. The first is the
	// primary, the rest are fallbacks dae picks by latency.
	Upstream []DNSUpstream
	// Fallback is the upstream tag used for anything not matched by Split.
	Fallback string
	// Splits route domains through a proxy group.
	Splits []DNSSplit
}

// DNSUpstream is one resolver: Tag names it, URL is scheme://host:port.
type DNSUpstream struct {
	Tag string
	URL string
}

type Config struct {
	Nodes  []Node
	Binds  []Bind
	Global Global
	API    API
	DNS    DNS
}

// NodeByName returns the node with the given name.
func (c *Config) NodeByName(name string) (Node, bool) {
	for _, n := range c.Nodes {
		if n.Name == name {
			return n, true
		}
	}
	return Node{}, false
}

// Parse parses dae_lan configuration text.
func Parse(s string) (*Config, error) {
	sections, err := config_parser.Parse(s)
	if err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	return FromSections(sections)
}

// ParseFile reads and parses a dae_lan config file.
func ParseFile(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	conf, err := Parse(string(b))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return conf, nil
}

// FromSections turns parsed sections into a Config, validating strictly.
func FromSections(sections []*config_parser.Section) (*Config, error) {
	conf := &Config{
		Global: Global{
			TproxyPort:                DefaultTproxyPort,
			LogLevel:                  DefaultLogLevel,
			WanInterface:              "auto",
			AutoConfigKernelParameter: true,
		},
		API: API{Listen: DefaultAPIListen},
		DNS: DNS{
			// Public resolvers that are reachable from daens. A loopback
			// resolver is deliberately NOT a default: it does not exist in
			// that namespace.
			Upstream: []DNSUpstream{
				{Tag: "alidns", URL: "tcp+udp://223.5.5.5:53"},
				{Tag: "googledns", URL: "tcp+udp://8.8.8.8:53"},
			},
			Fallback: "alidns",
			// A China-hosted resolver returns polluted answers for these, which
			// breaks Google Play sign-in (the usual reason to run dae_lan for a
			// Waydroid or Android container). Resolving them through the node
			// gives clean results out of the box; override or clear the proxy
			// block to change it.
			Splits: []DNSSplit{{
				Domains: []string{
					"google.com",
					"googleapis.com",
					"gstatic.com",
					"googleusercontent.com",
					"googlevideo.com",
					"android.com",
					"google.cn",
				},
			}},
		},
	}

	seen := make(map[string]bool, len(sections))
	for _, section := range sections {
		if seen[section.Name] {
			return nil, fmt.Errorf("duplicated section %q", section.Name)
		}
		seen[section.Name] = true

		switch section.Name {
		case "node":
			nodes, err := parseNodes(section)
			if err != nil {
				return nil, err
			}
			conf.Nodes = nodes
		case "bind":
			binds, err := parseBinds(section)
			if err != nil {
				return nil, err
			}
			conf.Binds = binds
		case "global":
			if err := parseGlobal(section, &conf.Global); err != nil {
				return nil, err
			}
		case "api":
			if err := parseAPI(section, &conf.API); err != nil {
				return nil, err
			}
		case "dns":
			if err := parseDNS(section, &conf.DNS); err != nil {
				return nil, err
			}
		default:
			return nil, unknownSectionErr(section.Name)
		}
	}

	if err := conf.validate(); err != nil {
		return nil, err
	}
	return conf, nil
}

// unknownSectionErr explains clearly why a dae section is not accepted.
func unknownSectionErr(name string) error {
	switch name {
	case "subscription":
		return fmt.Errorf("unknown section %q: dae_lan does not support subscriptions; declare nodes explicitly in a \"node\" section", name)
	case "group", "routing", "dns":
		return fmt.Errorf("unknown section %q: dae_lan does not support %s; it proxies lan_interface traffic to the node chosen in \"bind\"", name, name)
	default:
		return fmt.Errorf("unknown section %q (supported sections: node, bind, global, api)", name)
	}
}

func parseNodes(section *config_parser.Section) ([]Node, error) {
	var nodes []Node
	names := make(map[string]bool)
	links := make(map[string]string)
	for _, item := range section.Items {
		param, ok := item.Value.(*config_parser.Param)
		if !ok {
			return nil, fmt.Errorf("node: unexpected non-param item")
		}
		name := param.Key
		link := param.Val

		// An anonymous node ('ss://...') gets an auto-generated name so the UI
		// can still reference it in bind.
		if name == "" {
			name = AutoNodeName(link, len(nodes))
		}
		if strings.TrimSpace(link) == "" {
			return nil, fmt.Errorf("node %q: empty link", name)
		}
		if names[name] {
			return nil, fmt.Errorf("node %q: duplicated node name", name)
		}
		if prev, ok := links[link]; ok {
			return nil, fmt.Errorf("node %q: duplicated link (same as node %q)", name, prev)
		}
		names[name] = true
		links[link] = name
		nodes = append(nodes, Node{Name: name, Link: link})
	}
	return nodes, nil
}

func parseBinds(section *config_parser.Section) ([]Bind, error) {
	var binds []Bind
	seen := make(map[string]bool)
	for _, item := range section.Items {
		param, ok := item.Value.(*config_parser.Param)
		if !ok {
			return nil, fmt.Errorf("bind: unexpected non-param item")
		}
		// `br-1a99ccdb6959: hk1` and `br-1a99ccdb6959` (implicit) both work;
		// the interface is always the key.
		iface := strings.TrimSpace(param.Key)
		node := strings.TrimSpace(param.Val)
		if iface == "" {
			return nil, fmt.Errorf("bind: empty interface name")
		}
		if node == "" {
			return nil, fmt.Errorf("bind %q: node is required, e.g. %s: hk1", iface, iface)
		}
		if seen[iface] {
			return nil, fmt.Errorf("bind: interface %q is bound more than once", iface)
		}
		seen[iface] = true
		binds = append(binds, Bind{Interface: iface, Node: node})
	}
	return binds, nil
}

func parseGlobal(section *config_parser.Section, g *Global) error {
	for _, item := range section.Items {
		param, ok := item.Value.(*config_parser.Param)
		if !ok {
			return fmt.Errorf("global: unexpected non-param item")
		}
		switch param.Key {
		case "tproxy_port":
			port, err := parsePort(param.Val)
			if err != nil {
				return fmt.Errorf("global.tproxy_port: %w", err)
			}
			g.TproxyPort = port
		case "log_level":
			level := strings.ToLower(strings.TrimSpace(param.Val))
			switch level {
			case "error", "warn", "info", "debug", "trace":
				g.LogLevel = level
			default:
				return fmt.Errorf("global.log_level: invalid level %q (error|warn|info|debug|trace)", param.Val)
			}
		case "wan_interface":
			v := strings.TrimSpace(param.Val)
			if v == "" {
				return fmt.Errorf("global.wan_interface: empty value (use 'auto' to auto-detect)")
			}
			g.WanInterface = v
		case "auto_config_kernel_parameter":
			b, err := parseBool(param.Val)
			if err != nil {
				return fmt.Errorf("global.auto_config_kernel_parameter: %w", err)
			}
			g.AutoConfigKernelParameter = b
		case "sniffing_timeout":
			g.SniffingTimeout = strings.TrimSpace(param.Val)
		default:
			return fmt.Errorf("global.%s: unsupported option in dae_lan (supported: tproxy_port, log_level, wan_interface, auto_config_kernel_parameter, sniffing_timeout)", param.Key)
		}
	}
	return nil
}

func parseAPI(section *config_parser.Section, a *API) error {
	for _, item := range section.Items {
		param, ok := item.Value.(*config_parser.Param)
		if !ok {
			return fmt.Errorf("api: unexpected non-param item")
		}
		switch param.Key {
		case "listen":
			v := strings.TrimSpace(param.Val)
			if v == "" {
				return fmt.Errorf("api.listen: empty value")
			}
			a.Listen = v
		case "secret":
			a.Secret = param.Val
		default:
			return fmt.Errorf("api.%s: unsupported option in dae_lan (supported: listen, secret)", param.Key)
		}
	}
	return nil
}

// validate enforces cross-section rules.
func (c *Config) validate() error {
	if len(c.Nodes) == 0 {
		return fmt.Errorf("no nodes declared: add at least one entry to the \"node\" section")
	}
	if len(c.Binds) == 0 {
		return fmt.Errorf("no interfaces bound: add a \"bind\" section, e.g.\n  bind {\n    br-1a99ccdb6959: <node name>\n  }")
	}
	names := make(map[string]bool, len(c.Nodes))
	for _, n := range c.Nodes {
		names[n.Name] = true
	}
	if err := c.DNS.validate(); err != nil {
		return err
	}
	for _, b := range c.Binds {
		if !names[b.Node] {
			available := make([]string, 0, len(c.Nodes))
			for _, n := range c.Nodes {
				available = append(available, n.Name)
			}
			return fmt.Errorf("bind %q: unknown node %q (declared nodes: %s)", b.Interface, b.Node, strings.Join(available, ", "))
		}
	}
	return nil
}


// parseDNS reads the dns section:
//
//	dns {
//	    upstream {
//	        alidns: 'tcp+udp://223.5.5.5:53'
//	        googledns: 'tcp+udp://8.8.8.8:53'
//	    }
//	    fallback: alidns
//	    # Resolve these suffixes through a proxy node instead of the local
//	    # resolver, which is what makes polluted domains (Google Play) work.
//	    proxy {
//	        google.com
//	        googleapis.com
//	        gstatic.com
//	    }
//	}
func parseDNS(section *config_parser.Section, d *DNS) error {
	if len(section.Items) == 0 {
		return nil
	}
	proxyReplaced := false
	for _, item := range section.Items {
		switch v := item.Value.(type) {
		case *config_parser.Section:
			switch v.Name {
			case "upstream":
				ups, err := parseDNSUpstream(v)
				if err != nil {
					return err
				}
				d.Upstream = ups
			case "proxy":
				// The first user-provided proxy block replaces the defaults
				// (which exist so Google works out of the box); a user who
				// writes the block means to decide this themselves.
				if !proxyReplaced {
					d.Splits = nil
					proxyReplaced = true
				}
				var domains []string
				for _, si := range v.Items {
					p, ok := si.Value.(*config_parser.Param)
					if !ok {
						return fmt.Errorf("dns.proxy: unexpected item")
					}
					name := strings.TrimSpace(p.Key)
					if name == "" {
						name = strings.TrimSpace(p.Val)
					}
					if name == "" {
						continue
					}
					domains = append(domains, name)
				}
				d.Splits = append(d.Splits, DNSSplit{Domains: domains})
			default:
				return fmt.Errorf("dns.%s: unsupported sub-section (supported: upstream, proxy)", v.Name)
			}
		case *config_parser.Param:
			switch v.Key {
			case "fallback":
				tag := strings.TrimSpace(v.Val)
				if tag == "" {
					return fmt.Errorf("dns.fallback: empty value")
				}
				d.Fallback = tag
			default:
				return fmt.Errorf("dns.%s: unsupported option (supported: fallback, sections upstream/proxy)", v.Key)
			}
		default:
			return fmt.Errorf("dns: unexpected item")
		}
	}
	return nil
}

func parseDNSUpstream(section *config_parser.Section) ([]DNSUpstream, error) {
	var out []DNSUpstream
	seen := map[string]bool{}
	for _, item := range section.Items {
		p, ok := item.Value.(*config_parser.Param)
		if !ok {
			return nil, fmt.Errorf("dns.upstream: unexpected item")
		}
		tag := strings.TrimSpace(p.Key)
		url := strings.TrimSpace(p.Val)
		if tag == "" {
			return nil, fmt.Errorf("dns.upstream: entry %q needs a tag, e.g. alidns: '%s'", url, url)
		}
		if url == "" {
			return nil, fmt.Errorf("dns.upstream.%s: empty url", tag)
		}
		if !strings.Contains(url, "://") {
			return nil, fmt.Errorf("dns.upstream.%s: %q must be scheme://host:port", tag, url)
		}
		if seen[tag] {
			return nil, fmt.Errorf("dns.upstream: duplicated tag %q", tag)
		}
		seen[tag] = true
		out = append(out, DNSUpstream{Tag: tag, URL: url})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("dns.upstream: at least one resolver required")
	}
	return out, nil
}

// validate checks the dns block against itself.
func (d *DNS) validate() error {
	tags := make(map[string]bool, len(d.Upstream))
	for _, u := range d.Upstream {
		tags[u.Tag] = true
	}
	if d.Fallback == "" {
		return fmt.Errorf("dns.fallback: required when a dns section is present")
	}
	if !tags[d.Fallback] {
		return fmt.Errorf("dns.fallback: %q is not one of the declared upstreams (%s)", d.Fallback, joinKeys(tags))
	}
	return nil
}

func joinKeys(m map[string]bool) string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return strings.Join(out, ", ")
}

func parsePort(s string) (int, error) {
	var port int
	if _, err := fmt.Sscanf(strings.TrimSpace(s), "%d", &port); err != nil {
		return 0, fmt.Errorf("invalid port %q", s)
	}
	if port < 1 || port > 65535 {
		return 0, fmt.Errorf("port %d out of range 1-65535", port)
	}
	return port, nil
}

func parseBool(s string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "true", "1", "yes", "on":
		return true, nil
	case "false", "0", "no", "off":
		return false, nil
	default:
		return false, fmt.Errorf("invalid bool %q", s)
	}
}

// AutoNodeName derives a stable display name for an anonymous node link.
func AutoNodeName(link string, index int) string {
	scheme := link
	if i := strings.Index(link, "://"); i > 0 {
		scheme = link[:i]
	}
	return fmt.Sprintf("%s-%d", scheme, index+1)
}
