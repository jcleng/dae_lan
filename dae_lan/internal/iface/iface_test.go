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
