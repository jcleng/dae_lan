package config

import (
	"strings"
	"testing"
)

func TestParseMinimal(t *testing.T) {
	conf, err := Parse(`
node {
    hk1: 'ss://a@example.com:1'
    us1: 'vmess://b'
}
bind {
    br-1a99ccdb6959: hk1
    br-6409eb79133b: us1
}
`)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(conf.Nodes) != 2 {
		t.Fatalf("nodes = %d, want 2", len(conf.Nodes))
	}
	if len(conf.Binds) != 2 {
		t.Fatalf("binds = %d, want 2", len(conf.Binds))
	}
	if conf.Binds[0].Interface != "br-1a99ccdb6959" || conf.Binds[0].Node != "hk1" {
		t.Fatalf("bind[0] = %+v", conf.Binds[0])
	}
	// Defaults must be applied.
	if conf.Global.TproxyPort != DefaultTproxyPort {
		t.Fatalf("tproxy_port = %d, want %d", conf.Global.TproxyPort, DefaultTproxyPort)
	}
	if conf.API.Listen != DefaultAPIListen {
		t.Fatalf("api.listen = %q", conf.API.Listen)
	}
}

func TestParseRejectsDaeSections(t *testing.T) {
	cases := map[string]string{
		"subscription": `node { a: 'ss://x' } bind { br-1: a } subscription { s: 'https://x' }`,
		"routing":      `node { a: 'ss://x' } bind { br-1: a } routing { fallback: direct }`,
		"group":        `node { a: 'ss://x' } bind { br-1: a } group { g { filter: name(keyword: a) } }`,
		"dns":          `node { a: 'ss://x' } bind { br-1: a } dns { upstream { 8.8.8.8 } }`,
	}
	for want, input := range cases {
		_, err := Parse(input)
		if err == nil {
			t.Fatalf("%s: expected rejection", want)
		}
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: unexpected error: %v", want, err)
		}
	}
}

func TestParseRejectsUnknownNodeInBind(t *testing.T) {
	_, err := Parse(`
node { hk1: 'ss://a@example.com:1' }
bind { br-1a99ccdb6959: nope }
`)
	if err == nil || !strings.Contains(err.Error(), "unknown node") {
		t.Fatalf("expected unknown node error, got %v", err)
	}
}

func TestParseRequiresBind(t *testing.T) {
	_, err := Parse(`node { hk1: 'ss://a@example.com:1' }`)
	if err == nil || !strings.Contains(err.Error(), "no interfaces bound") {
		t.Fatalf("expected missing bind error, got %v", err)
	}
}

func TestParseRejectsDuplicateInterfaceBind(t *testing.T) {
	_, err := Parse(`
node { a: 'ss://x' }
bind {
    br-1: a
    br-1: a
}
`)
	if err == nil || !strings.Contains(err.Error(), "more than once") {
		t.Fatalf("expected duplicate bind error, got %v", err)
	}
}

func TestParseRejectsUnsupportedGlobalOption(t *testing.T) {
	_, err := Parse(`
node { a: 'ss://x' }
bind { br-1: a }
global { tls_fragment: true }
`)
	if err == nil || !strings.Contains(err.Error(), "unsupported option") {
		t.Fatalf("expected unsupported global error, got %v", err)
	}
}

func TestParseGlobalOverrides(t *testing.T) {
	conf, err := Parse(`
global {
    tproxy_port: 23456
    log_level: debug
    wan_interface: eth0
    auto_config_kernel_parameter: false
}
node { a: 'ss://x' }
bind { br-1: a }
`)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if conf.Global.TproxyPort != 23456 {
		t.Fatalf("tproxy_port = %d", conf.Global.TproxyPort)
	}
	if conf.Global.LogLevel != "debug" {
		t.Fatalf("log_level = %q", conf.Global.LogLevel)
	}
	if conf.Global.WanInterface != "eth0" {
		t.Fatalf("wan_interface = %q", conf.Global.WanInterface)
	}
	if conf.Global.AutoConfigKernelParameter {
		t.Fatal("auto_config_kernel_parameter should be false")
	}
}

func TestAutoNodeName(t *testing.T) {
	if got := AutoNodeName("ss://x", 0); got != "ss-1" {
		t.Fatalf("AutoNodeName = %q", got)
	}
	if got := AutoNodeName("hysteria2://x", 2); got != "hysteria2-3" {
		t.Fatalf("AutoNodeName = %q", got)
	}
}

func TestExampleConfigValid(t *testing.T) {
	if _, err := ParseFile("../../config.example.dae"); err != nil {
		t.Fatalf("example config invalid: %v", err)
	}
}

func TestDNSSectionParsing(t *testing.T) {
	conf, err := Parse(`
node { hk1: 'socks5://10.0.0.1:1080' }
bind { waydroid0: hk1 }
dns {
    upstream {
        alidns: 'udp://223.5.5.5:53'
        googledns: 'tls://8.8.8.8:853'
    }
    fallback: googledns
    proxy {
        google.com
        example.org
    }
}
`)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(conf.DNS.Upstream) != 2 {
		t.Fatalf("upstream = %+v", conf.DNS.Upstream)
	}
	if conf.DNS.Upstream[1].Tag != "googledns" || conf.DNS.Upstream[1].URL != "tls://8.8.8.8:853" {
		t.Fatalf("upstream[1] = %+v", conf.DNS.Upstream[1])
	}
	if conf.DNS.Fallback != "googledns" {
		t.Fatalf("fallback = %q", conf.DNS.Fallback)
	}
	if len(conf.DNS.Splits) != 1 || len(conf.DNS.Splits[0].Domains) != 2 {
		t.Fatalf("splits = %+v", conf.DNS.Splits)
	}
}

// Defaults must be usable without a dns section: a loopback-only resolver is
// unreachable from daens, so the default has to be a routed public resolver.
func TestDNSDefaultsAreRouted(t *testing.T) {
	conf, err := Parse(`
node { hk1: 'socks5://10.0.0.1:1080' }
bind { waydroid0: hk1 }
`)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(conf.DNS.Upstream) == 0 {
		t.Fatal("no default upstream")
	}
	for _, u := range conf.DNS.Upstream {
		if strings.Contains(u.URL, "127.0.0.1") || strings.Contains(u.URL, "localhost") {
			t.Fatalf("default upstream %q is loopback; unreachable from daens", u.URL)
		}
	}
	if conf.DNS.Fallback == "" {
		t.Fatal("default fallback missing")
	}
	// Google domains must be split by default, otherwise Play sign-in breaks
	// on a polluted resolver.
	var all []string
	for _, s := range conf.DNS.Splits {
		all = append(all, s.Domains...)
	}
	joined := strings.Join(all, ",")
	for _, want := range []string{"google.com", "googleapis.com", "gstatic.com"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("default splits missing %q: %v", want, all)
		}
	}
}

func TestDNSRejectsUnknownFallback(t *testing.T) {
	_, err := Parse(`
node { hk1: 'socks5://10.0.0.1:1080' }
bind { waydroid0: hk1 }
dns {
    upstream { alidns: 'udp://223.5.5.5:53' }
    fallback: nosuch
}
`)
	if err == nil || !strings.Contains(err.Error(), "not one of the declared upstreams") {
		t.Fatalf("expected fallback error, got %v", err)
	}
}

func TestDNSRejectsUntaggedUpstream(t *testing.T) {
	_, err := Parse(`
node { hk1: 'socks5://10.0.0.1:1080' }
bind { waydroid0: hk1 }
dns { upstream { 'udp://223.5.5.5:53' } }
`)
	if err == nil || !strings.Contains(err.Error(), "needs a tag") {
		t.Fatalf("expected tag error, got %v", err)
	}
}
