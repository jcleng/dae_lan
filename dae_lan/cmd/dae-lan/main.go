// Command dae-lan proxies only the docker bridges you name, each through the
// node you choose.
//
// Configuration lives in config.dae and supports exactly four sections:
//
//	global { tproxy_port: 12345  log_level: info }
//	node   { hk1: 'ss://...'  us1: 'vmess://...' }
//	bind   { br-1a99ccdb6959: hk1  br-6409eb79133b: us1 }
//	api    { listen: 0.0.0.0:8090  secret: '' }
//
// The web UI at api.listen can re-point a bridge at another node at runtime.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/daeuniverse/dae/dae_lan/internal/daemon"
	"github.com/daeuniverse/dae/dae_lan/internal/web"
	"github.com/daeuniverse/dae/pkg/logger"
	"github.com/sirupsen/logrus"
)

var version = "dev"

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "dae-lan: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		configPath    string
		overridesPath string
		noWeb         bool
		printVersion  bool
	)
	flag.StringVar(&configPath, "c", "/etc/dae-lan/config.dae", "path to config.dae")
	flag.StringVar(&configPath, "config", "/etc/dae-lan/config.dae", "path to config.dae")
	flag.StringVar(&overridesPath, "overrides", "", "path to the UI override file (default <config dir>/overrides.json)")
	flag.BoolVar(&noWeb, "no-web", false, "disable the web UI")
	flag.BoolVar(&printVersion, "v", false, "print version and exit")
	flag.Parse()

	if printVersion {
		fmt.Println(version)
		return nil
	}
	if configPath == "" {
		return errors.New("config path is required")
	}

	log := logrus.New()
	log.SetOutput(os.Stderr)

	// Validate the config before touching any datapath, so a typo cannot take
	// down a running proxy.
	d, err := daemon.New(daemon.Options{
		ConfigPath:    configPath,
		OverridesPath: overridesPath,
		Log:           log,
	})
	if err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Apply the configured log level. dae sets this in its CLI layer, not in
	// control.NewControlPlane, so passing Global.LogLevel alone does nothing.
	if conf := d.EffectiveConfig(); conf != nil {
		logger.SetLogger(log, conf.Global.LogLevel, false, nil)
	}

	if err := d.Start(ctx); err != nil {
		return err
	}
	log.Infof("dae-lan %s started with config %s", version, configPath)

	go d.Watch(ctx, 0)

	errCh := make(chan error, 1)
	if !noWeb {
		srv, err := web.New(web.Options{
			Listen: d.EffectiveConfig().API.Listen,
			Secret: d.EffectiveConfig().API.Secret,
			Log:    log,
		}, d)
		if err != nil {
			_ = d.Stop()
			return err
		}
		go func() { errCh <- srv.ListenAndServe() }()
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	select {
	case sig := <-sigCh:
		log.Infof("received %s, shutting down", sig)
		cancel()
		return d.Stop()
	case err := <-errCh:
		cancel()
		_ = d.Stop()
		return err
	}
}
