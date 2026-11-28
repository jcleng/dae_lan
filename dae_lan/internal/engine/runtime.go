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
	lancfg "github.com/daeuniverse/dae/dae_lan/internal/config"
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
func (r *Runtime) Start(ctx context.Context, cfg *config.Config, plan *Plan, nodes []lancfg.Node) error {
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
		TagToNodeList(nodes),
		cfg.Group,
		&cfg.Routing,
		&cfg.Global,
		&cfg.Dns,
		r.opts.ExternalGeoDataDirs,
		control.ControlPlaneBuildOptions{
			NodeDisplayTags: DisplayTags(nodes),
		},
	)
	if err != nil {
		return fmt.Errorf("build control plane: %w", err)
	}

	// The control-plane listener must be created INSIDE the dae network
	// namespace. dae's eBPF program redirects hijacked packets into dae0, and
	// the userspace accept backlog lives on dae0peer (in daens). A listener
	// opened from the host netns binds a different stack, so redirected
	// connections arrive with nobody accepting them and clients hang until
	// timeout. dae's own CLI does this via listenControlPlaneInDaeNetns.
	var listener *control.Listener
	if err := control.GetDaeNetns().WithRequired("listen control plane", func() error {
		l, listenErr := plane.Listen(cfg.Global.TproxyPort)
		if listenErr != nil {
			return listenErr
		}
		// Validate while still inside daens, the namespace the sockets were
		// created in. Checking after WithRequired returns compares against the
		// host netns and always fails.
		if validateErr := l.ValidateCurrentNetns(); validateErr != nil {
			_ = l.Close()
			return validateErr
		}
		listener = l
		return nil
	}); err != nil {
		_ = plane.Close()
		return fmt.Errorf("listen tproxy port %d in dae netns: %w", cfg.Global.TproxyPort, err)
	}
	if listener == nil {
		_ = plane.Close()
		return fmt.Errorf("listen tproxy port %d in dae netns: listener is nil", cfg.Global.TproxyPort)
	}
	readyChan := make(chan bool, 1)
	serveCtx, cancel := context.WithCancel(context.Background())
	_ = serveCtx
	go func() {
		// Serve MUST run inside the dae network namespace. The eBPF program
		// redirects hijacked packets into dae0, whose peer (dae0peer) lives in
		// daens; the userspace relay accepts those connections from there.
		// Serving from the host netns instead leaves the packets in dae0 with
		// nobody reading them, which is a silent blackhole: connections hang
		// until the client times out.
		err := control.GetDaeNetns().WithRequired("serve in dae netns", func() error {
			return plane.Serve(readyChan, listener)
		})
		if err != nil {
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
func (r *Runtime) Reload(ctx context.Context, cfg *config.Config, plan *Plan, nodes []lancfg.Node) error {
	r.log.Infoln("reloading datapath")
	return r.Start(ctx, cfg, plan, nodes)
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
