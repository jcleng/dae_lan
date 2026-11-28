// Package engine translates a dae_lan Config into a dae control plane.
//
// The translation is the whole point of dae_lan:
//
//	node  ->  one dae subscription tag + one dae group per node
//	bind  ->  dae routing rules of the form `sip(<bridge subnet>) -> <group>`
//
// Because dae evaluates routing per connection and has no ingress-interface
// matcher, a docker bridge is expressed by its source subnets. Every rule is
// source-scoped, so traffic from any other interface keeps falling through to
// the `direct` fallback -- which is exactly the "only proxy lan_interface"
// requirement.
package engine

import (
	"fmt"
	"net/netip"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/daeuniverse/dae/common"
	"github.com/daeuniverse/dae/config"
	"github.com/daeuniverse/dae/pkg/config_parser"
	"gopkg.in/yaml.v3"

	lancfg "github.com/daeuniverse/dae/dae_lan/internal/config"
	"github.com/daeuniverse/dae/dae_lan/internal/iface"
)

// BindGroupPrefix namespaces generated group names so a user node can never
// collide with internal outbounds (direct/block/must_rules).
const BindGroupPrefix = "dae_lan_"

// ResolvedBind is a bind with its interface subnets resolved.
type ResolvedBind struct {
	Interface string   // matched interface name
	Node      string   // node name
	Group     string   // generated dae group name
	Subnets   []string // interface CIDRs, used to build sip() rules
}

// Plan is the fully resolved engine plan for one control plane generation.
type Plan struct {
	Binds []ResolvedBind
	// Unresolved lists configured interfaces that do not exist (yet). They
	// are still bound so dae attaches when the bridge is created.
	Unresolved []string
}

// NodeGroupName returns the dae group name for a dae_lan node.
func NodeGroupName(node string) string {
	// dae group names must be identifier-ish; keep it predictable and unique.
	sanitized := regexp.MustCompile(`[^A-Za-z0-9_]`).ReplaceAllString(node, "_")
	return BindGroupPrefix + sanitized
}

// BuildPlan resolves interface bindings and their subnets.
func BuildPlan(conf *lancfg.Config) (*Plan, error) {
	if conf == nil {
		return nil, fmt.Errorf("nil config")
	}
	plan := &Plan{}

	// Expand wildcard patterns into concrete interfaces, then group by node.
	type expanded struct {
		bind lancfg.Bind
		// concrete interface names; empty when nothing matched
		names []string
	}
	var exps []expanded
	for _, bind := range conf.Binds {
		infos, err := iface.List([]string{bind.Interface})
		if err != nil {
			return nil, err
		}
		var names []string
		for _, info := range infos {
			names = append(names, info.Name)
		}
		if len(names) == 0 {
			// Not present yet: register the literal name so dae's lazy bind
			// attaches it when the bridge appears.
			if strings.ContainsAny(bind.Interface, "*?[") {
				return nil, fmt.Errorf("bind %q: wildcard matched no interface; use an explicit name such as br-1a99ccdb6959", bind.Interface)
			}
			names = []string{bind.Interface}
			plan.Unresolved = append(plan.Unresolved, bind.Interface)
		}
		exps = append(exps, expanded{bind: bind, names: names})
	}

	for _, exp := range exps {
		for _, name := range exp.names {
			subnets, err := iface.ResolveSubnets([]string{name})
			if err != nil {
				return nil, err
			}
			plan.Binds = append(plan.Binds, ResolvedBind{
				Interface: name,
				Node:      exp.bind.Node,
				Group:     NodeGroupName(exp.bind.Node),
				Subnets:   subnets[name],
			})
		}
	}
	sort.Slice(plan.Binds, func(i, j int) bool { return plan.Binds[i].Interface < plan.Binds[j].Interface })
	return plan, nil
}

// LANInterfaces returns every interface dae_lan wants dae to bind.
func (p *Plan) LANInterfaces() []string {
	seen := make(map[string]bool, len(p.Binds))
	var out []string
	for _, b := range p.Binds {
		if seen[b.Interface] {
			continue
		}
		seen[b.Interface] = true
		out = append(out, b.Interface)
	}
	return out
}

// MissingSubnetBinds reports binds whose interface has no address yet. Such a
// bind can be attached (dae lazy-binds by name) but cannot produce a sip()
// rule until the bridge gets its subnet, so the caller should re-plan.
func (p *Plan) MissingSubnetBinds() []string {
	var out []string
	for _, b := range p.Binds {
		if len(b.Subnets) == 0 {
			out = append(out, b.Interface)
		}
	}
	return out
}

// ReferencedNodes returns the nodes actually used by the plan.
func (p *Plan) ReferencedNodes() map[string]bool {
	out := make(map[string]bool, len(p.Binds))
	for _, b := range p.Binds {
		out[b.Node] = true
	}
	return out
}

// TagForNode is the subscription tag a node is registered under. dae_lan uses
// one node per tag so a group filter can select it exactly.
func TagForNode(node string) string { return NodeGroupName(node) + "_tag" }


// TagToNodeList groups nodes by their dae_lan tag. dae builds its dialer set
// exclusively from this map, and a group's subtag() filter matches the tag the
// node is registered under, so the mapping is what makes
// "interface -> one specific node" exact.
func TagToNodeList(nodes []lancfg.Node) map[string][]string {
	out := make(map[string][]string, len(nodes))
	for _, node := range nodes {
		tag := TagForNode(node.Name)
		out[tag] = append(out[tag], node.Link)
	}
	return out
}

// DisplayTags maps each provider identity to the tag subtag() sees. Without it
// the provider tag is used directly, which is already exact; keeping the two
// equal avoids relying on an undocumented default.
func DisplayTags(nodes []lancfg.Node) map[string]string {
	out := make(map[string]string, len(nodes))
	for _, node := range nodes {
		tag := TagForNode(node.Name)
		out[tag] = tag
	}
	return out
}

// BuildDaeConfig produces the dae configuration for this plan. Only nodes
// referenced by a bind become groups, so an unused node is never dialed.
func BuildDaeConfig(conf *lancfg.Config, plan *Plan) (*config.Config, error) {
	if conf == nil || plan == nil {
		return nil, fmt.Errorf("nil config or plan")
	}

	// 0. Ask dae for its own defaults before overriding anything, so options
	//    dae_lan does not expose keep their documented values.
	defaults, err := daeDefaults()
	if err != nil {
		return nil, err
	}

	// 1. tagToNodeList is delivered through config.Subscription; we instead
	//    pass nodes via the `node` section and let dae tag them, then build
	//    groups filtered by exact node name.
	daeConf := &config.Config{}
	daeConf.Global = buildDaeGlobal(conf, defaults.Global, plan)

	// Nodes reach the datapath through ControlPlaneBuildOptions' tagToNodeList
	// (see TagToNodeList), not through config.Node: the dialer set is built
	// only from tagToNodeList, so a config.Node entry would be inert.

	used := plan.ReferencedNodes()
	var usedNodes []lancfg.Node
	for _, node := range conf.Nodes {
		if used[node.Name] {
			usedNodes = append(usedNodes, node)
		}
	}
	if len(usedNodes) == 0 {
		return nil, fmt.Errorf("no nodes are used by any bind")
	}
	groups, err := buildNodeGroups(usedNodes)
	if err != nil {
		return nil, err
	}
	daeConf.Group = groups

	// 2. Deterministic group order keeps reload diffs stable.
	sort.Slice(daeConf.Group, func(i, j int) bool { return daeConf.Group[i].Name < daeConf.Group[j].Name })

	// 3. Routing: source-subnet rules, direct fallback.
	routing, err := buildRouting(plan)
	if err != nil {
		return nil, err
	}
	daeConf.Routing = *routing

	// 4. DNS, driven by the user's dns section (see lancfg.DNS).
	//
	// Two hazards are encoded here:
	//
	//   - The upstream must be reachable from daens, not from the host. A
	//     resolver on the host loopback (dnsmasq/v2raya on 127.0.0.1:53) does
	//     not exist in that namespace, so every query fails with "use of
	//     closed network connection" and clients get SERVFAIL.
	//   - request.fallback must not be "asis". asis re-queries whatever server
	//     the client addressed -- for a LAN client that is the host's own stub
	//     resolver, unreachable from daens and unproxied, so answers come back
	//     polluted.
	daeConf.Dns = defaults.Dns

	ups := conf.DNS.Upstream
	if len(ups) == 0 {
		ups = defaultDNSUpstreams()
	}
	daeConf.Dns.Upstream = daeConf.Dns.Upstream[:0]
	for _, u := range ups {
		daeConf.Dns.Upstream = append(daeConf.Dns.Upstream, config.KeyableString(u.Tag+":"+u.URL))
	}
	fallbackTag := conf.DNS.Fallback
	if fallbackTag == "" {
		fallbackTag = ups[0].Tag
	}

	// Build the dns.routing block by parsing dae's own syntax, so filters and
	// annotations stay consistent (the same reason groups are parsed rather
	// than hand-built).
	dnsRouting, err := buildDNSRequestRouting(routingProgramDefaults(), conf.DNS, plan, ups, fallbackTag)
	if err != nil {
		return nil, err
	}
	daeConf.Dns.Routing = dnsRouting
	return daeConf, nil
}

// daeDefaults parses a minimal but valid dae config so dae itself fills in
// every `default:""` tag. dae_lan builds config.Global as a struct literal,
// which bypasses mapstructure and therefore all of dae's defaults. Leaving a
// field like FallbackResolver empty makes dae panic on
// netip.MustParseAddrPort(""), and a zero MaxCacheSize silently means
// "unlimited" rather than the documented 65536.
func daeDefaults() (*config.Config, error) {
	const minimal = `
global {
    wan_interface: auto
}
routing {
    fallback: direct
}
`
	sections, err := config_parser.Parse(minimal)
	if err != nil {
		return nil, fmt.Errorf("parse built-in dae defaults: %w", err)
	}
	conf, err := config.New(sections)
	if err != nil {
		return nil, fmt.Errorf("build dae defaults: %w", err)
	}
	return conf, nil
}


// resolveWanInterfaces expands the "auto" placeholder into the interfaces that
// carry a default route, mirroring dae's own preprocessing.

// defaultDNSUpstreams mirrors lancfg's defaults for callers that pass a config
// built without them (tests, or a programmatic config).
func defaultDNSUpstreams() []lancfg.DNSUpstream {
	return []lancfg.DNSUpstream{
		{Tag: "alidns", URL: "tcp+udp://223.5.5.5:53"},
		{Tag: "googledns", URL: "tcp+udp://8.8.8.8:53"},
	}
}

// routingProgramDefaults is the minimal text dae needs to accept a routing
// section; only the dns block is read back.
func routingProgramDefaults() string {
	return "global { wan_interface: auto } routing { fallback: direct }"
}

// buildDNSRequestRouting produces dns.routing where the configured suffixes
// resolve through a proxy group and everything else uses the local upstream.
func buildDNSRequestRouting(base string, dnsCfg lancfg.DNS, plan *Plan, ups []lancfg.DNSUpstream, fallbackTag string) (config.DnsRouting, error) {
	var rules strings.Builder
	for _, split := range dnsCfg.Splits {
		group := ""
		for _, b := range plan.Binds {
			if split.Node != "" {
				if b.Node == split.Node {
					group = b.Group
					break
				}
				continue
			}
			if b.Group != "" {
				group = b.Group
				break
			}
		}
		if group == "" {
			// No bound node can answer: keep these domains on the local
			// upstream rather than failing the whole build.
			continue
		}
		for _, domain := range split.Domains {
			fmt.Fprintf(&rules, "qname(suffix: %s) -> %s\n", domain, group)
		}
	}

	var up strings.Builder
	for _, u := range ups {
		fmt.Fprintf(&up, "    %s: '%s'\n", u.Tag, u.URL)
	}
	src := fmt.Sprintf(`%s
dns {
    upstream {
%s    }
    routing {
        request {
%s            fallback: %s
        }
        response {
            fallback: accept
        }
    }
}`, base, up.String(), indentLines(rules.String(), "            "), fallbackTag)

	sections, err := config_parser.Parse(src)
	if err != nil {
		return config.DnsRouting{}, fmt.Errorf("build dns routing: %w", err)
	}
	parsed, err := config.New(sections)
	if err != nil {
		return config.DnsRouting{}, fmt.Errorf("parse dns routing: %w", err)
	}
	return parsed.Dns.Routing, nil
}

func indentLines(s, prefix string) string {
	if s == "" {
		return ""
	}
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i, l := range lines {
		lines[i] = prefix + l
	}
	return strings.Join(lines, "\n") + "\n"
}

func resolveWanInterfaces(ifnames []string) ([]string, error) {
	out := make([]string, 0, len(ifnames))
	for _, name := range ifnames {
		if name != "auto" {
			out = append(out, name)
			continue
		}
		defaults, err := common.GetDefaultIfnames()
		if err != nil {
			return nil, fmt.Errorf("resolve wan_interface \"auto\": %w", err)
		}
		out = append(out, defaults...)
	}
	return common.Deduplicate(out), nil
}

func buildDaeGlobal(conf *lancfg.Config, defaults config.Global, plan *Plan) config.Global {
	// Start from dae's own defaults so unset options stay valid.
	g := defaults
	g.TproxyPort = uint16(conf.Global.TproxyPort)
	g.TproxyPortProtect = true
	g.LogLevel = conf.Global.LogLevel
	g.LanInterface = plan.LANInterfaces()
	if conf.Global.WanInterface != "" {
		g.WanInterface = []string{conf.Global.WanInterface}
	}
	// "auto" is expanded by dae's CLI layer (cmd.preprocessWanInterfaceAuto),
	// not by control.NewControlPlane. dae_lan calls the constructor directly,
	// so it must resolve the literal itself. Leaving "auto" unresolved binds
	// the WAN hook to a non-existent interface, and because bindWan lazy-binds
	// unknown names instead of failing, startup appears to succeed while no
	// datapath hooks are actually attached.
	if wans, err := resolveWanInterfaces(g.WanInterface); err == nil {
		g.WanInterface = wans
	} else {
		g.WanInterface = nil
	}
	g.AutoConfigKernelParameter = conf.Global.AutoConfigKernelParameter
	if conf.Global.SniffingTimeout != "" {
		if d, err := time.ParseDuration(conf.Global.SniffingTimeout); err == nil {
			g.SniffingTimeout = d
		}
	}
	return g
}

// buildNodeGroups creates one group per node, each selecting exactly that
// node by name.
//
// Groups are built by parsing dae's own section syntax rather than by filling
// config.Group literals: FilterAnnotation is populated by dae's section parser
// (mapstructure:"_"), and control.FilterAndAnnotate rejects a group whose
// filter and annotation slices differ in length. Hand-building the literal
// yields 1 filter and 0 annotations, which fails at startup with
// "[CODE BUG]: unmatched annotations length: 1 filters and 0 annotations".
func buildNodeGroups(nodes []lancfg.Node) ([]config.Group, error) {
	// config.New requires the global and routing sections; the values are
	// irrelevant here, only group is read back.
	var b strings.Builder
	b.WriteString("global { wan_interface: auto }\n")
	b.WriteString("routing { fallback: direct }\n")
	b.WriteString("group {\n")
	for _, node := range nodes {
		// keyword matches the node's own display name, pinning the group to it.
		fmt.Fprintf(&b, "    %s {\n", NodeGroupName(node.Name))
		fmt.Fprintf(&b, "        filter: subtag(regex: ^%s$)\n", regexp.QuoteMeta(TagForNode(node.Name)))
		b.WriteString("        policy: min\n")
		b.WriteString("    }\n")
	}
	b.WriteString("}\n")

	sections, err := config_parser.Parse(b.String())
	if err != nil {
		return nil, fmt.Errorf("build node groups: %w", err)
	}
	parsed, err := config.New(sections)
	if err != nil {
		return nil, fmt.Errorf("parse node groups: %w", err)
	}
	if len(parsed.Group) != len(nodes) {
		return nil, fmt.Errorf("built %d groups for %d nodes", len(parsed.Group), len(nodes))
	}
	return parsed.Group, nil
}

// buildRouting emits `sip(<subnet>) -> <group>` for every resolved bind, plus
// a `direct` fallback so unbound traffic is never proxied.
func buildRouting(plan *Plan) (*config.Routing, error) {
	routing := &config.Routing{Fallback: "direct"}
	for _, bind := range plan.Binds {
		if len(bind.Subnets) == 0 {
			continue
		}
		rule, err := makeSipRule(bind.Subnets, bind.Group)
		if err != nil {
			return nil, err
		}
		routing.Rules = append(routing.Rules, rule)
	}
	return routing, nil
}

func makeSipRule(subnets []string, outbound string) (*config_parser.RoutingRule, error) {
	var funcs []*config_parser.Function
	for _, subnet := range subnets {
		if _, err := netip.ParsePrefix(subnet); err != nil {
			return nil, fmt.Errorf("invalid subnet %q: %w", subnet, err)
		}
		// sip(a.b.c.d/len) is parsed by dae as a function with one param.
		funcs = append(funcs, &config_parser.Function{
			Name:   "sip",
			Params: []*config_parser.Param{{Val: subnet}},
		})
	}
	return &config_parser.RoutingRule{
		AndFunctions: funcs,
		Outbound:     config_parser.Function{Name: outbound},
	}, nil
}

// MarshalYAML is a debugging helper: dump the generated dae config.
func MarshalYAML(daeConf *config.Config) (string, error) {
	b, err := yaml.Marshal(daeConf)
	if err != nil {
		return "", err
	}
	return string(b), nil
}
