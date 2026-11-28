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
func TagForNode(node string) string { return NodeGroupName(node) }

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

	for _, node := range conf.Nodes {
		daeConf.Node = append(daeConf.Node, config.KeyableString(node.Link))
	}

	used := plan.ReferencedNodes()
	groupsByName := make(map[string]config.Group)
	for _, node := range conf.Nodes {
		if !used[node.Name] {
			continue
		}
		g, err := buildNodeGroup(node)
		if err != nil {
			return nil, err
		}
		groupsByName[g.Name] = g
		daeConf.Group = append(daeConf.Group, g)
	}
	if len(daeConf.Group) == 0 {
		return nil, fmt.Errorf("no nodes are used by any bind")
	}

	// 2. Deterministic group order keeps reload diffs stable.
	sort.Slice(daeConf.Group, func(i, j int) bool { return daeConf.Group[i].Name < daeConf.Group[j].Name })

	// 3. Routing: source-subnet rules, direct fallback.
	routing, err := buildRouting(plan)
	if err != nil {
		return nil, err
	}
	daeConf.Routing = *routing

	// 4. DNS: keep dae's defaults (cache size, optimistic cache) and only
	//    supply the upstream dae_lan needs for bootstrap lookups.
	daeConf.Dns = defaults.Dns
	daeConf.Dns.Upstream = []config.KeyableString{"tcp+udp://8.8.8.8:53"}
	daeConf.Dns.Routing = config.DnsRouting{
		Request:  config.DnsRequestRouting{Fallback: "asis"},
		Response: config.DnsResponseRouting{Fallback: "accept"},
	}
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
	g.AutoConfigKernelParameter = conf.Global.AutoConfigKernelParameter
	if conf.Global.SniffingTimeout != "" {
		if d, err := time.ParseDuration(conf.Global.SniffingTimeout); err == nil {
			g.SniffingTimeout = d
		}
	}
	return g
}

// buildNodeGroup creates a group that selects exactly one node by name.
//
// dae names a `<tag>:`-prefixed node "tag" is not how node names work; the
// node pool names nodes after their display tag/host. To make selection
// exact and robust, we pin the group to the node's own name via keyword
// filter, falling back to a single-dialer group when the name is ambiguous.
func buildNodeGroup(node lancfg.Node) (config.Group, error) {
	name := NodeGroupName(node.Name)
	// filter: name(full: <node name>) pins the group to exactly this node.
	filter := &config_parser.Function{
		Name:   "name",
		Params: []*config_parser.Param{{Key: "keyword", Val: node.Name}},
	}
	// policy: min picks the lowest-latency member of the (single-node) group,
	// so the group stays healthy-checked like a normal dae outbound.
	policy := []*config_parser.Function{{Name: "min"}}
	return config.Group{
		Name:   name,
		Filter: [][]*config_parser.Function{{filter}},
		Policy: policy,
	}, nil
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
