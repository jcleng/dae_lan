package engine

import (
	"net/netip"
	"net/url"
	"strings"
	"testing"

	lancfg "github.com/daeuniverse/dae/dae_lan/internal/config"
)

func mustConfig(t *testing.T, text string) *lancfg.Config {
	t.Helper()
	conf, err := lancfg.Parse(text)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return conf
}

// TestBuildDaeConfigMapsEachInterfaceToItsOwnNode is the core requirement:
// two bridges, two different nodes, expressed as source-subnet rules.
func TestBuildDaeConfigMapsEachInterfaceToItsOwnNode(t *testing.T) {
	conf := mustConfig(t, `
node {
    hk1: 'ss://a@example.com:1'
    us1: 'vmess://b'
}
bind {
    br-1a99ccdb6959: hk1
    br-6409eb79133b: us1
}
`)
	plan := &Plan{
		Binds: []ResolvedBind{
			{Interface: "br-1a99ccdb6959", Node: "hk1", Group: NodeGroupName("hk1"), Subnets: []string{"172.18.0.0/16"}},
			{Interface: "br-6409eb79133b", Node: "us1", Group: NodeGroupName("us1"), Subnets: []string{"172.19.0.0/16"}},
		},
	}
	daeConf, err := BuildDaeConfig(conf, plan)
	if err != nil {
		t.Fatalf("BuildDaeConfig: %v", err)
	}

	// Both nodes reach the datapath through tagToNodeList, not config.Node:
	// dae builds its dialer set only from that map.
	tagMap := TagToNodeList(conf.Nodes)
	if len(tagMap) != 2 {
		t.Fatalf("tagToNodeList entries = %d, want 2", len(tagMap))
	}
	// One group per used node.
	if len(daeConf.Group) != 2 {
		t.Fatalf("groups = %d, want 2", len(daeConf.Group))
	}
	// Fallback must be direct: unbound traffic is never proxied.
	fallback := daeConf.Routing.Fallback
	if s, ok := fallback.(string); !ok || s != "direct" {
		t.Fatalf("fallback = %#v, want direct", fallback)
	}
	// Two sip rules, each pointing at the right group.
	if len(daeConf.Routing.Rules) != 2 {
		t.Fatalf("rules = %d, want 2", len(daeConf.Routing.Rules))
	}
	got := map[string]string{}
	for _, rule := range daeConf.Routing.Rules {
		if len(rule.AndFunctions) != 1 || rule.AndFunctions[0].Name != "sip" {
			t.Fatalf("unexpected rule shape: %v", rule.String(true, false, false))
		}
		subnet := rule.AndFunctions[0].Params[0].Val
		got[subnet] = rule.Outbound.Name
	}
	if got["172.18.0.0/16"] != NodeGroupName("hk1") {
		t.Fatalf("172.18.0.0/16 -> %q", got["172.18.0.0/16"])
	}
	if got["172.19.0.0/16"] != NodeGroupName("us1") {
		t.Fatalf("172.19.0.0/16 -> %q", got["172.19.0.0/16"])
	}
	// dae must be told to bind both interfaces.
	if len(daeConf.Global.LanInterface) != 2 {
		t.Fatalf("lan_interface = %v", daeConf.Global.LanInterface)
	}
}

// A node declared but not used by any bind must not be dialed.
func TestUnusedNodeGetsNoGroup(t *testing.T) {
	conf := mustConfig(t, `
node {
    hk1: 'ss://a@example.com:1'
    unused: 'ss://zzz@example.com:9'
}
bind { br-1a99ccdb6959: hk1 }
`)
	plan := &Plan{Binds: []ResolvedBind{
		{Interface: "br-1a99ccdb6959", Node: "hk1", Group: NodeGroupName("hk1"), Subnets: []string{"172.18.0.0/16"}},
	}}
	daeConf, err := BuildDaeConfig(conf, plan)
	if err != nil {
		t.Fatalf("BuildDaeConfig: %v", err)
	}
	if len(daeConf.Group) != 1 {
		t.Fatalf("groups = %d, want 1", len(daeConf.Group))
	}
	if daeConf.Group[0].Name != NodeGroupName("hk1") {
		t.Fatalf("group = %q", daeConf.Group[0].Name)
	}
}

// One node shared by two bridges produces one group and two rules.
func TestTwoInterfacesSameNode(t *testing.T) {
	conf := mustConfig(t, `
node { hk1: 'ss://a@example.com:1' }
bind {
    br-1a99ccdb6959: hk1
    br-6409eb79133b: hk1
}
`)
	plan := &Plan{Binds: []ResolvedBind{
		{Interface: "br-1a99ccdb6959", Node: "hk1", Group: NodeGroupName("hk1"), Subnets: []string{"172.18.0.0/16"}},
		{Interface: "br-6409eb79133b", Node: "hk1", Group: NodeGroupName("hk1"), Subnets: []string{"172.19.0.0/16"}},
	}}
	daeConf, err := BuildDaeConfig(conf, plan)
	if err != nil {
		t.Fatalf("BuildDaeConfig: %v", err)
	}
	if len(daeConf.Group) != 1 {
		t.Fatalf("groups = %d, want 1", len(daeConf.Group))
	}
	if len(daeConf.Routing.Rules) != 2 {
		t.Fatalf("rules = %d, want 2", len(daeConf.Routing.Rules))
	}
}

// An interface with several addresses yields one rule containing several
// sip() functions, all pointing at the same node.
func TestMultipleSubnetsOnOneInterface(t *testing.T) {
	conf := mustConfig(t, `
node { hk1: 'ss://a@example.com:1' }
bind { br-1a99ccdb6959: hk1 }
`)
	plan := &Plan{Binds: []ResolvedBind{
		{Interface: "br-1a99ccdb6959", Node: "hk1", Group: NodeGroupName("hk1"),
			Subnets: []string{"172.18.0.0/16", "fd00::/64"}},
	}}
	daeConf, err := BuildDaeConfig(conf, plan)
	if err != nil {
		t.Fatalf("BuildDaeConfig: %v", err)
	}
	if len(daeConf.Routing.Rules) != 1 {
		t.Fatalf("rules = %d, want 1", len(daeConf.Routing.Rules))
	}
	if n := len(daeConf.Routing.Rules[0].AndFunctions); n != 2 {
		t.Fatalf("sip functions = %d, want 2", n)
	}
}

func TestMakeSipRuleRejectsBadSubnet(t *testing.T) {
	if _, err := makeSipRule([]string{"not-a-subnet"}, "g"); err == nil {
		t.Fatal("expected error for invalid subnet")
	}
}

func TestGroupNameSanitization(t *testing.T) {
	if got := NodeGroupName("hk-1.b"); got != BindGroupPrefix+"hk_1_b" {
		t.Fatalf("NodeGroupName = %q", got)
	}
	if !strings.HasPrefix(NodeGroupName("x"), BindGroupPrefix) {
		t.Fatal("group names must be namespaced")
	}
}

// A plan with no resolvable subnet still binds lanes but emits no rule, so
// nothing is proxied until the bridge gets an address.
func TestPlanWithoutSubnetsHasNoRules(t *testing.T) {
	conf := mustConfig(t, `
node { hk1: 'ss://a@example.com:1' }
bind { br-1a99ccdb6959: hk1 }
`)
	plan := &Plan{Binds: []ResolvedBind{
		{Interface: "br-1a99ccdb6959", Node: "hk1", Group: NodeGroupName("hk1")},
	}}
	daeConf, err := BuildDaeConfig(conf, plan)
	if err != nil {
		t.Fatalf("BuildDaeConfig: %v", err)
	}
	if len(daeConf.Routing.Rules) != 0 {
		t.Fatalf("rules = %d, want 0", len(daeConf.Routing.Rules))
	}
	if len(daeConf.Global.LanInterface) != 1 {
		t.Fatalf("lan_interface = %v", daeConf.Global.LanInterface)
	}
}

func TestLANInterfacesDedup(t *testing.T) {
	p := &Plan{Binds: []ResolvedBind{
		{Interface: "br-a", Node: "n1"},
		{Interface: "br-a", Node: "n1"},
		{Interface: "br-b", Node: "n2"},
	}}
	got := p.LANInterfaces()
	if len(got) != 2 {
		t.Fatalf("LANInterfaces = %v, want 2 entries", got)
	}
}

// The central safety property: a bridge the operator did NOT bind must never
// appear in lan_interface or contribute a sip() rule. Reaching the internet
// from any other interface falls through to `direct`.
func TestUnboundBridgesAreNeverProxied(t *testing.T) {
	conf := mustConfig(t, `
node { hk1: 'ss://a@example.com:1' }
bind { br-1a99ccdb6959: hk1 }
`)
	// Simulate a host with many bridges; only one is bound.
	plan := &Plan{Binds: []ResolvedBind{
		{Interface: "br-1a99ccdb6959", Node: "hk1", Group: NodeGroupName("hk1"), Subnets: []string{"172.20.0.0/16"}},
	}}
	daeConf, err := BuildDaeConfig(conf, plan)
	if err != nil {
		t.Fatalf("BuildDaeConfig: %v", err)
	}

	if len(daeConf.Global.LanInterface) != 1 || daeConf.Global.LanInterface[0] != "br-1a99ccdb6959" {
		t.Fatalf("lan_interface = %v, want only br-1a99ccdb6959", daeConf.Global.LanInterface)
	}
	if len(daeConf.Routing.Rules) != 1 {
		t.Fatalf("rules = %d, want exactly 1", len(daeConf.Routing.Rules))
	}
	// Every rule must be source-scoped; a rule without sip() would proxy
	// traffic from interfaces dae_lan was never asked to touch.
	for _, rule := range daeConf.Routing.Rules {
		var hasSip bool
		for _, f := range rule.AndFunctions {
			if f.Name == "sip" {
				hasSip = true
			}
		}
		if !hasSip {
			t.Fatalf("rule without sip() would leak proxying: %v", rule.String(true, false, false))
		}
	}
	if s, ok := daeConf.Routing.Fallback.(string); !ok || s != "direct" {
		t.Fatalf("fallback = %#v, want direct", daeConf.Routing.Fallback)
	}
}

// Regression: dae calls netip.MustParseAddrPort(global.FallbackResolver) when
// no SystemDNSResolver is supplied, so an empty value panics the process at
// startup -- after the eBPF datapath has already loaded. dae_lan builds
// config.Global as a struct literal, which bypasses dae's mapstructure
// defaults, so every default dae relies on must survive the translation.
func TestGlobalKeepsDaeDefaults(t *testing.T) {
	conf := mustConfig(t, `
node { hk1: 'socks5://127.0.0.1:20170' }
bind { br-1a99ccdb6959: hk1 }
`)
	plan := &Plan{Binds: []ResolvedBind{
		{Interface: "br-1a99ccdb6959", Node: "hk1", Group: NodeGroupName("hk1"), Subnets: []string{"172.20.0.0/16"}},
	}}
	daeConf, err := BuildDaeConfig(conf, plan)
	if err != nil {
		t.Fatalf("BuildDaeConfig: %v", err)
	}
	g := daeConf.Global

	if g.FallbackResolver == "" {
		t.Fatal("FallbackResolver must not be empty: dae panics on netip.MustParseAddrPort(\"\")")
	}
	if _, err := netip.ParseAddrPort(g.FallbackResolver); err != nil {
		t.Fatalf("FallbackResolver %q is not a valid ip:port: %v", g.FallbackResolver, err)
	}
	if len(g.TcpCheckUrl) == 0 {
		t.Fatal("TcpCheckUrl must have a default, or health checks cannot run")
	}
	if len(g.UdpCheckDns) == 0 {
		t.Fatal("UdpCheckDns must have a default")
	}
	if g.DialMode == "" {
		t.Fatal("DialMode must have a default")
	}
	if g.CheckInterval <= 0 {
		t.Fatal("CheckInterval must be positive")
	}
	if g.BpfConnStateMapSize == 0 {
		t.Fatal("BpfConnStateMapSize must have a default")
	}
	// A zero MaxCacheSize means "unlimited" in dae, which is a silent behaviour
	// change from the documented 65536.
	if daeConf.Dns.MaxCacheSize == 0 {
		t.Fatal("Dns.MaxCacheSize must have a default")
	}
	if !daeConf.Dns.OptimisticCache {
		t.Fatal("Dns.OptimisticCache must default to true")
	}
}

// Regression: control.FilterAndAnnotate rejects a group whose Filter and
// FilterAnnotation slices differ in length, and the failure only shows up at
// startup ("[CODE BUG]: unmatched annotations length: 1 filters and 0
// annotations"). Groups must therefore be produced by dae's section parser,
// which pairs each filter with an annotation.
func TestGroupsHavePairedAnnotations(t *testing.T) {
	conf := mustConfig(t, `
node {
    hk1: 'socks5://127.0.0.1:20170'
    us1: 'socks5://127.0.0.1:24001'
}
bind {
    br-1a99ccdb6959: hk1
    br-6409eb79133b: us1
}
`)
	plan := &Plan{Binds: []ResolvedBind{
		{Interface: "br-1a99ccdb6959", Node: "hk1", Group: NodeGroupName("hk1"), Subnets: []string{"172.20.0.0/16"}},
		{Interface: "br-6409eb79133b", Node: "us1", Group: NodeGroupName("us1"), Subnets: []string{"192.168.48.0/20"}},
	}}
	daeConf, err := BuildDaeConfig(conf, plan)
	if err != nil {
		t.Fatalf("BuildDaeConfig: %v", err)
	}
	if len(daeConf.Group) != 2 {
		t.Fatalf("groups = %d, want 2", len(daeConf.Group))
	}
	for _, g := range daeConf.Group {
		if len(g.Filter) != len(g.FilterAnnotation) {
			t.Fatalf("group %q: %d filters but %d annotations", g.Name, len(g.Filter), len(g.FilterAnnotation))
		}
		if len(g.Filter) == 0 {
			t.Fatalf("group %q has no filter, it would match every node", g.Name)
		}
		if g.Policy == nil {
			t.Fatalf("group %q has no policy", g.Name)
		}
	}
}

// Regression: dae splits each dns.upstream on the first ':' to find the tag,
// then url.Parse's the remainder. A bare link fails with "has no tag", and a
// space or quote after the tag becomes part of the URL and fails to parse --
// both only surface at startup, after the datapath is loaded.
func TestDnsUpstreamIsTaggedAndParsable(t *testing.T) {
	conf := mustConfig(t, `
node { hk1: 'socks5://127.0.0.1:20170' }
bind { br-1a99ccdb6959: hk1 }
`)
	plan := &Plan{Binds: []ResolvedBind{
		{Interface: "br-1a99ccdb6959", Node: "hk1", Group: NodeGroupName("hk1"), Subnets: []string{"172.20.0.0/16"}},
	}}
	daeConf, err := BuildDaeConfig(conf, plan)
	if err != nil {
		t.Fatalf("BuildDaeConfig: %v", err)
	}
	if len(daeConf.Dns.Upstream) == 0 {
		t.Fatal("dns.upstream must not be empty")
	}
	for _, raw := range daeConf.Dns.Upstream {
		s := string(raw)
		i := strings.Index(s, ":")
		if i <= 0 {
			t.Fatalf("upstream %q has no tag", s)
		}
		tag, link := s[:i], s[i+1:]
		if strings.TrimSpace(tag) != tag || tag == "" {
			t.Fatalf("upstream %q has a malformed tag %q", s, tag)
		}
		if strings.TrimSpace(link) != link {
			t.Fatalf("upstream %q has whitespace after the tag; dae would fail to parse", s)
		}
		u, err := url.Parse(link)
		if err != nil {
			t.Fatalf("upstream %q: url parse of %q: %v", s, link, err)
		}
		if u.Scheme == "" || u.Host == "" {
			t.Fatalf("upstream %q parsed to scheme=%q host=%q", s, u.Scheme, u.Host)
		}
	}
}

// Regression: dae builds its dialer set ONLY from the tagToNodeList map given
// to the control-plane constructor. Putting nodes in config.Node leaves the
// set empty, and every connection then fails with
// "no dialer in this group" -- while groups, routing and the datapath all
// report success, so the symptom looks like a network problem.
func TestNodesAreSuppliedThroughTagToNodeList(t *testing.T) {
	conf := mustConfig(t, `
node {
    hk1: 'socks5://127.0.0.1:20170'
    us1: 'vmess://abc'
}
bind {
    br-1a99ccdb6959: hk1
    br-6409eb79133b: us1
}
`)
	tagMap := TagToNodeList(conf.Nodes)
	if len(tagMap) != 2 {
		t.Fatalf("tagToNodeList = %v, want 2 providers", tagMap)
	}
	for _, node := range conf.Nodes {
		tag := TagForNode(node.Name)
		links, ok := tagMap[tag]
		if !ok {
			t.Fatalf("node %q missing from tagToNodeList under tag %q", node.Name, tag)
		}
		if len(links) != 1 || links[0] != node.Link {
			t.Fatalf("tag %q = %v, want exactly the node link", tag, links)
		}
	}
	// Every tag must be unique so a group can select exactly one node.
	seen := map[string]bool{}
	for tag := range tagMap {
		if seen[tag] {
			t.Fatalf("duplicate tag %q", tag)
		}
		seen[tag] = true
	}
	// The display tag must equal the provider tag, which is what subtag()
	// matches inside dae.
	display := DisplayTags(conf.Nodes)
	for tag := range tagMap {
		if got := display[tag]; got != tag {
			t.Fatalf("display tag for %q = %q", tag, got)
		}
	}
}

// A group must select its node by subtag, not by dialer name: dae names a
// dialer after the link's #fragment or host, which dae_lan does not control.
func TestGroupsSelectBySubtag(t *testing.T) {
	conf := mustConfig(t, `
node { hk1: 'socks5://127.0.0.1:20170' }
bind { br-1a99ccdb6959: hk1 }
`)
	plan := &Plan{Binds: []ResolvedBind{
		{Interface: "br-1a99ccdb6959", Node: "hk1", Group: NodeGroupName("hk1"), Subnets: []string{"172.20.0.0/16"}},
	}}
	daeConf, err := BuildDaeConfig(conf, plan)
	if err != nil {
		t.Fatalf("BuildDaeConfig: %v", err)
	}
	if len(daeConf.Group) != 1 {
		t.Fatalf("groups = %d", len(daeConf.Group))
	}
	f := daeConf.Group[0].Filter[0][0]
	if f.Name != "subtag" {
		t.Fatalf("filter = %q, want subtag", f.Name)
	}
}
