package iface

import "testing"

// matchPattern is the gate that decides whether a docker bridge is claimed.
// It must never match an interface the operator did not name.
func TestMatchPattern(t *testing.T) {
	cases := []struct {
		pattern, name string
		want          bool
	}{
		{"br-1a99ccdb6959", "br-1a99ccdb6959", true},
		{"br-1a99ccdb6959", "br-6409eb79133b", false},
		{"br-1a99ccdb6959", "eth0", false},
		{"br-*", "br-1a99ccdb6959", true},
		{"br-*", "eth0", false},
		{"docker*", "docker0", true},
		{"docker*", "br-1a99ccdb6959", false},
		{"*", "eth0", true},
		{"eth?", "eth0", true},
		{"eth?", "eth10", false},
	}
	for _, c := range cases {
		if got := matchPattern(c.pattern, c.name); got != c.want {
			t.Errorf("matchPattern(%q, %q) = %v, want %v", c.pattern, c.name, got, c.want)
		}
	}
}

// Resolving only the bound interfaces must not leak subnets of other bridges.
func TestResolveSubnetsIsScopedToNamedInterfaces(t *testing.T) {
	bound := []string{"lo"}
	got, err := ResolveSubnets(bound)
	if err != nil {
		t.Fatalf("ResolveSubnets: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("expected no subnets for loopback, got %v", got)
	}
}

func TestListSkipsLoopback(t *testing.T) {
	infos, err := List([]string{"lo"})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(infos) != 0 {
		t.Fatalf("loopback must be skipped, got %v", infos)
	}
}

// Regression: discovery used to be a hardcoded {"br-*","docker*","veth*"}
// pattern list, which silently hid every non-docker bridge (waydroid0,
// virbr0, podman0) and TUN devices, even though dae_lan exists to bind an
// arbitrary LAN interface.
func TestBindableIsNotDockerOnly(t *testing.T) {
	infos, err := Bindable()
	if err != nil {
		t.Fatalf("Bindable: %v", err)
	}
	for _, info := range infos {
		if info.Name == "lo" || info.Name == "dae0" || info.Name == "dae0peer" {
			t.Fatalf("%q must never be offered as a lan_interface", info.Name)
		}
		// Only interfaces with a usable address can produce a sip() rule.
		if len(info.Subnets) == 0 {
			t.Fatalf("%q has no subnet but was offered", info.Name)
		}
	}
}

func TestIsBindableNameRejectsDaesOwnDevices(t *testing.T) {
	for _, name := range []string{"lo", "dae0", "dae0peer", "daens"} {
		if isBindableName(name) {
			t.Fatalf("%q must be rejected", name)
		}
	}
	for _, name := range []string{"waydroid0", "docker0", "br-abc", "virbr0", "podman0", "eth0"} {
		if !isBindableName(name) {
			t.Fatalf("%q should be bindable", name)
		}
	}
}
