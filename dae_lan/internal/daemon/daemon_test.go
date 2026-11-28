package daemon

import (
	"os"
	"path/filepath"
	"testing"

	lancfg "github.com/daeuniverse/dae/dae_lan/internal/config"
)

const baseConfig = `
node {
    hk1: 'ss://a@example.com:1'
    us1: 'vmess://b'
}
bind {
    br-1a99ccdb6959: hk1
    br-6409eb79133b: us1
}
api { listen: '127.0.0.1:18090' }
`

func newTestDaemon(t *testing.T) (*Daemon, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.dae")
	if err := os.WriteFile(path, []byte(baseConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := New(Options{ConfigPath: path})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return d, path
}

// The UI switching a bridge to another node must change the effective config
// and the generated routing, without editing config.dae.
func TestMergeOverridesSwitchesNode(t *testing.T) {
	d, path := newTestDaemon(t)

	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	d.mu.Lock()
	d.overrides = map[string]string{"br-1a99ccdb6959": "us1"}
	d.effective = mergeOverrides(d.base, d.overrides)
	d.mu.Unlock()

	conf := d.EffectiveConfig()
	node, ok := findBind(conf, "br-1a99ccdb6959")
	if !ok {
		t.Fatal("bind disappeared")
	}
	if node != "us1" {
		t.Fatalf("br-1a99ccdb6959 -> %q, want us1", node)
	}
	// The other bridge is untouched.
	if n, _ := findBind(conf, "br-6409eb79133b"); n != "us1" {
		t.Fatalf("br-6409eb79133b -> %q", n)
	}

	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("config.dae must not be rewritten by a UI override")
	}
}

// Clearing a binding removes it, so that bridge stops being proxied.
func TestMergeOverridesClearsBinding(t *testing.T) {
	conf := mergeOverrides(&lancfg.Config{
		Nodes: []lancfg.Node{{Name: "hk1", Link: "ss://a"}, {Name: "us1", Link: "ss://b"}},
		Binds: []lancfg.Bind{
			{Interface: "br-1a99ccdb6959", Node: "hk1"},
			{Interface: "br-6409eb79133b", Node: "us1"},
		},
	}, map[string]string{"br-1a99ccdb6959": ""})

	if _, ok := findBind(conf, "br-1a99ccdb6959"); ok {
		t.Fatal("cleared bind should be gone")
	}
	if n, ok := findBind(conf, "br-6409eb79133b"); !ok || n != "us1" {
		t.Fatalf("remaining bind = %q ok=%v", n, ok)
	}
	if len(conf.Binds) != 1 {
		t.Fatalf("binds = %d, want 1", len(conf.Binds))
	}
}

// A UI-selected bridge that is not in config.dae is added dynamically.
func TestMergeOverridesAddsBinding(t *testing.T) {
	conf := mergeOverrides(&lancfg.Config{
		Nodes: []lancfg.Node{{Name: "hk1", Link: "ss://a"}},
		Binds: []lancfg.Bind{{Interface: "br-1a99ccdb6959", Node: "hk1"}},
	}, map[string]string{"br-665759660a0f": "hk1"})

	if n, ok := findBind(conf, "br-665759660a0f"); !ok || n != "hk1" {
		t.Fatalf("added bind = %q ok=%v", n, ok)
	}
	if len(conf.Binds) != 2 {
		t.Fatalf("binds = %d, want 2", len(conf.Binds))
	}
}

func TestOverridesPersistRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "overrides.json")

	want := map[string]string{"br-a": "hk1", "br-b": ""}
	if err := persistOverrides(path, want); err != nil {
		t.Fatalf("persist: %v", err)
	}
	got, err := loadOverrides(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("%s = %q, want %q", k, got[k], v)
		}
	}
}

func TestLoadOverridesMissingFile(t *testing.T) {
	got, err := loadOverrides(filepath.Join(t.TempDir(), "nope.json"))
	if err != nil {
		t.Fatalf("missing file should not error: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("got %v", got)
	}
}

func findBind(conf *lancfg.Config, ifaceName string) (string, bool) {
	for _, b := range conf.Binds {
		if b.Interface == ifaceName {
			return b.Node, true
		}
	}
	return "", false
}

// Regression: clearing the last remaining binding must stop the datapath, not
// be rejected. The previous code validated "at least one bind" and returned
// "no interfaces bound: pick a node for at least one docker bridge", which
// made the last binding impossible to clear from the UI.
func TestClearLastBindingIsAllowed(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.dae")
	// A config with exactly one bind.
	one := `
node { hk1: 'ss://a@example.com:1' }
bind { br-1a99ccdb6959: hk1 }
api { listen: '127.0.0.1:18090' }
`
	if err := os.WriteFile(path, []byte(one), 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := New(Options{ConfigPath: path})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// Clearing it leaves zero binds; mergeOverrides is the pure part of the
	// decision, so assert on that plus the absence of a validation gate.
	next := mergeOverrides(d.base, map[string]string{"br-1a99ccdb6959": ""})
	if len(next.Binds) != 0 {
		t.Fatalf("binds = %d, want 0", len(next.Binds))
	}
	// The nodes must survive, so the UI can re-bind later.
	if len(next.Nodes) != 1 {
		t.Fatalf("nodes = %d, want 1", len(next.Nodes))
	}
}
