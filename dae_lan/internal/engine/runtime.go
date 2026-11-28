// Package engine -- runtime: build, serve, and hot-reload a dae control plane
// from a dae_lan Plan.
package engine

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/daeuniverse/dae/common/assets"
	"github.com/daeuniverse/dae/config"
	"github.com/daeuniverse/dae/control"
	"github.com/sirupsen/logrus"
)

// Options configures a Run.
type Options struct {
	// ConfigPath is the dae_lan config file (used for reload watching).
	ConfigPath string
	// ExternalGeoDataDirs is passed through to dae.
	ExternalGeoDataDirs []string
	// Warn is used for user-facing notices.
	Warn func(string)
}

// Runtime owns the live control plane generation.
type Runtime struct {
	log  *logrus.Logger
	opts Options

	mu       sync.Mutex
	plane    *control.ControlPlane
	listener *control.Listener
	cancel   context.CancelFunc
	serving  bool

	// plan is the currently applied plan, exposed to the web layer.
	plan *Plan
}

// NewRuntime creates a Runtime. No datapath is touched until Start.
func NewRuntime(log *logrus.Logger, opts Options) *Runtime {
	return &Runtime{log: log, opts: opts}
}

// Plan returns the currently applied plan (may be nil before Start).
func (r *Runtime) Plan() *Plan {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.plan
}

// Start builds and serves a new control plane generation for cfg+plan.
func (r *Runtime) Start(ctx context.Context, cfg *config.Config, plan *Plan) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.plane != nil {
		r.stopLocked()
	}

	if len(plan.LANInterfaces()) == 0 {
		return fmt.Errorf("no lan_interface to bind: bind at least one existing docker bridge")
	}
	if missing := plan.MissingSubnetBinds(); len(missing) > 0 {
		r.warnf("interface(s) without an IPv4/IPv6 address yet: %s; datapath will bind them but no sip() rule exists until they get one",
			strings.Join(missing, ", "))
	}

	// Build the control plane. The context passed here may carry a timeout for
	// preparation; dae derives long-lived contexts from Background itself.
	plane, err := control.NewControlPlaneWithContextOptions(
		ctx,
		r.log,
		nil,           // fresh datapath state
		nil,           // no inherited DNS cache
		nil,           // nodes come from the config's node section
		cfg.Group,
		&cfg.Routing,
		&cfg.Global,
		&cfg.Dns,
		r.opts.ExternalGeoDataDirs,
		control.ControlPlaneBuildOptions{},
	)
	if err != nil {
		return fmt.Errorf("build control plane: %w", err)
	}

	listener, err := plane.Listen(cfg.Global.TproxyPort)
	if err != nil {
		_ = plane.Close()
		return fmt.Errorf("listen tproxy port %d: %w", cfg.Global.TproxyPort, err)
	}
	if err := listener.ValidateCurrentNetns(); err != nil {
		_ = listener.Close()
		_ = plane.Close()
		return fmt.Errorf("validate listener netns: %w", err)
	}

	readyChan := make(chan bool, 1)
	serveCtx, cancel := context.WithCancel(context.Background())
	go func() {
		if err := plane.Serve(readyChan, listener); err != nil {
			r.log.Errorf("control plane serve exited: %v", err)
		}
	}()
	select {
	case ok := <-readyChan:
		if !ok {
			_ = listener.Close()
			_ = plane.Close()
			cancel()
			return fmt.Errorf("control plane failed to become ready")
		}
	case <-time.After(45 * time.Second):
		_ = listener.Close()
		_ = plane.Close()
		cancel()
		return fmt.Errorf("control plane did not become ready within 45s")
	}

	r.plane = plane
	r.listener = listener
	r.cancel = cancel
	r.plan = plan
	r.serving = true
	_ = serveCtx

	r.log.Infof("dae_lan datapath ready: %d interface(s), %d node(s)",
		len(plan.LANInterfaces()), len(cfg.Group))
	return nil
}

// Reload rebuilds the datapath with a new configuration. It is a stop+start
// of the generation; dae_lan's config changes are rare (node switch), and a
// short gap is safer than dae's staged handoff, which is tuned for the dae
// daemon's listener continuity instead of a small binding change.
func (r *Runtime) Reload(ctx context.Context, cfg *config.Config, plan *Plan) error {
	r.log.Infoln("reloading datapath")
	return r.Start(ctx, cfg, plan)
}

// Stop tears down the datapath.
func (r *Runtime) Stop() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopLocked()
	return nil
}

func (r *Runtime) stopLocked() {
	if r.cancel != nil {
		r.cancel()
		r.cancel = nil
	}
	if r.listener != nil {
		_ = r.listener.Close()
		r.listener = nil
	}
	if r.plane != nil {
		_ = r.plane.Close()
		r.plane = nil
	}
	r.serving = false
	r.plan = nil
}

func (r *Runtime) warnf(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	r.log.Warnln(msg)
	if r.opts.Warn != nil {
		r.opts.Warn(msg)
	}
}

// NewLocationFinder exposes dae's geo-asset finder.
func NewLocationFinder(externDirs []string) *assets.LocationFinder {
	return assets.NewLocationFinder(externDirs)
}
