// Package daemon wires configuration, datapath, and web UI together.
package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	lancfg "github.com/daeuniverse/dae/dae_lan/internal/config"
	"github.com/daeuniverse/dae/common"
	"github.com/daeuniverse/dae/dae_lan/internal/engine"
	"github.com/sirupsen/logrus"
)

// Daemon owns the effective configuration and the live datapath.
type Daemon struct {
	log       *logrus.Logger
	configPath string
	overridesPath string

	mu        sync.Mutex
	base      *lancfg.Config
	overrides map[string]string
	effective *lancfg.Config

	runtime *engine.Runtime
}

// Options configures a Daemon.
type Options struct {
	ConfigPath    string
	OverridesPath string
	Log           *logrus.Logger
}

// New loads the config and prepares the daemon. It does not start the datapath.
func New(opts Options) (*Daemon, error) {
	if opts.Log == nil {
		opts.Log = logrus.New()
	}
	if opts.OverridesPath == "" {
		opts.OverridesPath = filepath.Join(filepath.Dir(opts.ConfigPath), "overrides.json")
	}
	base, err := lancfg.ParseFile(opts.ConfigPath)
	if err != nil {
		return nil, err
	}
	overrides, err := loadOverrides(opts.OverridesPath)
	if err != nil {
		return nil, err
	}
	d := &Daemon{
		log:           opts.Log,
		configPath:    opts.ConfigPath,
		overridesPath: opts.OverridesPath,
		base:          base,
		overrides:     overrides,
	}
	d.effective = mergeOverrides(base, overrides)
	d.runtime = engine.NewRuntime(opts.Log, engine.Options{
		ConfigPath: opts.ConfigPath,
		Warn:       func(msg string) { d.log.Warnln(msg) },
	})
	return d, nil
}

// Start builds and serves the datapath.

// warnOnLanWanOverlap reports interfaces bound as both LAN and WAN. dae allows
// it (an interface can serve both roles), but for dae_lan it usually means the
// operator bound the uplink by mistake, which makes proxied traffic re-enter
// the datapath. Surfacing it beats debugging a loop later.
func (d *Daemon) warnOnLanWanOverlap(conf *lancfg.Config, plan *engine.Plan) {
	if plan == nil || conf == nil {
		return
	}
	wan := conf.Global.WanInterface
	for _, b := range plan.Binds {
		if b.Interface == wan || (wan == "auto" && isDefaultRouteIface(b.Interface)) {
			d.log.Warnf("interface %q is bound as lan_interface but also carries the default route; proxying it can loop traffic", b.Interface)
		}
	}
}

func isDefaultRouteIface(name string) bool {
	wans, err := common.GetDefaultIfnames()
	if err != nil {
		return false
	}
	for _, w := range wans {
		if w == name {
			return true
		}
	}
	return false
}

func (d *Daemon) Start(ctx context.Context) error {
	d.mu.Lock()
	conf := d.effective
	d.mu.Unlock()

	plan, err := engine.BuildPlan(conf)
	if err != nil {
		return err
	}
	d.warnOnLanWanOverlap(conf, plan)
	daeConf, err := engine.BuildDaeConfig(conf, plan)
	if err != nil {
		return err
	}
	return d.runtime.Start(ctx, daeConf, plan, conf.Nodes)
}

// Stop tears the datapath down.
func (d *Daemon) Stop() error { return d.runtime.Stop() }

// Plan implements web.Backend.
func (d *Daemon) Plan() *engine.Plan { return d.runtime.Plan() }

// EffectiveConfig implements web.Backend.
func (d *Daemon) EffectiveConfig() *lancfg.Config {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.effective
}

// BaseConfig implements web.Backend.
func (d *Daemon) BaseConfig() *lancfg.Config {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.base
}

// Overrides implements web.Backend.
func (d *Daemon) Overrides() map[string]string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make(map[string]string, len(d.overrides))
	for k, v := range d.overrides {
		out[k] = v
	}
	return out
}

// ApplyOverrides persists the interface->node choices and reloads.
func (d *Daemon) ApplyOverrides(ctx context.Context, overrides map[string]string) error {
	// Validate before touching state, so a bad request cannot wedge the daemon.
	cleaned := make(map[string]string, len(overrides))
	for ifaceName, node := range overrides {
		ifaceName = strings.TrimSpace(ifaceName)
		node = strings.TrimSpace(node)
		if ifaceName == "" {
			return fmt.Errorf("empty interface name")
		}
		if node != "" {
			if _, ok := d.base.NodeByName(node); !ok {
				// Node may come from a UI-managed config; check effective too.
				if _, ok := d.effective.NodeByName(node); !ok {
					return fmt.Errorf("unknown node %q for interface %q", node, ifaceName)
				}
			}
		}
		cleaned[ifaceName] = node
	}

	next := mergeOverrides(d.base, cleaned)

	// Clearing the last binding is a legitimate request: it means "stop
	// proxying anything". Tearing the datapath down and persisting the choice
	// is what the operator asked for, so it must not be rejected.
	if len(next.Binds) == 0 {
		if err := persistOverrides(d.overridesPath, cleaned); err != nil {
			return err
		}
		if err := d.runtime.Stop(); err != nil {
			return err
		}
		d.mu.Lock()
		d.overrides = cleaned
		d.effective = next
		d.mu.Unlock()
		d.log.Infoln("no interfaces bound; datapath stopped")
		return nil
	}

	plan, err := engine.BuildPlan(next)
	if err != nil {
		return err
	}
	daeConf, err := engine.BuildDaeConfig(next, plan)
	if err != nil {
		return err
	}
	if err := persistOverrides(d.overridesPath, cleaned); err != nil {
		return err
	}
	if err := d.runtime.Reload(ctx, daeConf, plan, next.Nodes); err != nil {
		return err
	}

	d.mu.Lock()
	d.overrides = cleaned
	d.effective = next
	d.mu.Unlock()
	d.log.Infoln("interface bindings updated")
	return nil
}

// Reload re-reads the config file and re-applies everything.
func (d *Daemon) Reload(ctx context.Context) error {
	base, err := lancfg.ParseFile(d.configPath)
	if err != nil {
		return err
	}
	d.mu.Lock()
	overrides := d.overrides
	d.mu.Unlock()

	next := mergeOverrides(base, overrides)
	if len(next.Binds) == 0 {
		if err := d.runtime.Stop(); err != nil {
			return err
		}
		d.mu.Lock()
		d.base = base
		d.effective = next
		d.mu.Unlock()
		d.log.Infoln("no interfaces bound; datapath stopped")
		return nil
	}
	plan, err := engine.BuildPlan(next)
	if err != nil {
		return err
	}
	daeConf, err := engine.BuildDaeConfig(next, plan)
	if err != nil {
		return err
	}
	if err := d.runtime.Reload(ctx, daeConf, plan, next.Nodes); err != nil {
		return err
	}
	d.mu.Lock()
	d.base = base
	d.effective = next
	d.mu.Unlock()
	return nil
}

// Watch re-reads the config file on change until ctx is cancelled.
func (d *Daemon) Watch(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 2 * time.Second
	}
	var lastMod time.Time
	if fi, err := os.Stat(d.configPath); err == nil {
		lastMod = fi.ModTime()
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			fi, err := os.Stat(d.configPath)
			if err != nil || !fi.ModTime().After(lastMod) {
				continue
			}
			lastMod = fi.ModTime()
			if err := d.Reload(ctx); err != nil {
				d.log.Errorf("reload rejected: %v", err)
				continue
			}
			d.log.Infoln("configuration reloaded")
		}
	}
}

// mergeOverrides applies UI choices on top of the file config. A bind in the
// file is the default; an override with an empty node removes the binding.
func mergeOverrides(base *lancfg.Config, overrides map[string]string) *lancfg.Config {
	out := &lancfg.Config{
		Nodes:  append([]lancfg.Node(nil), base.Nodes...),
		Binds:  append([]lancfg.Bind(nil), base.Binds...),
		Global: base.Global,
		API:    base.API,
	}
	// Index current binds by interface.
	byIface := make(map[string]int, len(out.Binds))
	for i, b := range out.Binds {
		byIface[b.Interface] = i
	}
	keys := make([]string, 0, len(overrides))
	for k := range overrides {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, ifaceName := range keys {
		node := overrides[ifaceName]
		idx, exists := byIface[ifaceName]
		switch {
		case node == "" && exists:
			// Clear the binding.
			out.Binds = append(out.Binds[:idx], out.Binds[idx+1:]...)
			for k, v := range byIface {
				if v > idx {
					byIface[k] = v - 1
				}
			}
			delete(byIface, ifaceName)
		case node == "":
			// Nothing to clear.
		case exists:
			out.Binds[idx].Node = node
		default:
			out.Binds = append(out.Binds, lancfg.Bind{Interface: ifaceName, Node: node})
			byIface[ifaceName] = len(out.Binds) - 1
		}
	}
	return out
}

func loadOverrides(path string) (map[string]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]string{}, nil
		}
		return nil, err
	}
	var m map[string]string
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if m == nil {
		m = map[string]string{}
	}
	return m, nil
}

func persistOverrides(path string, overrides map[string]string) error {
	b, err := json.MarshalIndent(overrides, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
