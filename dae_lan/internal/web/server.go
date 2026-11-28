// Package web serves dae_lan's minimal UI and JSON API.
//
// The UI has exactly one job: show the docker bridges dae_lan found, show the
// nodes, and let an operator point a bridge at a different node. Everything
// else about dae is intentionally absent.
package web

import (
	"embed"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"sort"
	"strings"
	"time"

	lancfg "github.com/daeuniverse/dae/dae_lan/internal/config"
	"github.com/daeuniverse/dae/dae_lan/internal/engine"
	"github.com/daeuniverse/dae/dae_lan/internal/iface"
	"github.com/sirupsen/logrus"
)

//go:embed all:dist
var embeddedUI embed.FS

// Backend is what the web layer needs from the daemon.
type Backend interface {
	// Plan returns the plan currently applied to the datapath.
	Plan() *engine.Plan
	// Config returns the *effective* config (file + web overrides merged).
	EffectiveConfig() *lancfg.Config
	// BaseConfig returns the on-disk config, before overrides.
	BaseConfig() *lancfg.Config
	// ApplyOverrides persists interface->node overrides chosen in the UI.
	ApplyOverrides(ctx context.Context, overrides map[string]string) error
	// Overrides returns the persisted overrides.
	Overrides() map[string]string
}

// Options configures the HTTP server.
type Options struct {
	Listen string
	Secret string
	Log    *logrus.Logger
}

// Server is the dae_lan web server.
type Server struct {
	opts    Options
	backend Backend
	log     *logrus.Logger
}

// New builds a Server.
func New(opts Options, backend Backend) (*Server, error) {
	if backend == nil {
		return nil, errors.New("web: nil backend")
	}
	if opts.Log == nil {
		opts.Log = logrus.New()
	}
	return &Server{opts: opts, backend: backend, log: opts.Log}, nil
}

// ListenAndServe blocks until the server stops.
func (s *Server) ListenAndServe() error {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/status", s.guard(s.handleStatus))
	mux.HandleFunc("/api/interfaces", s.guard(s.handleInterfaces))
	mux.HandleFunc("/api/nodes", s.guard(s.handleNodes))
	mux.HandleFunc("/api/bind", s.guard(s.handleBind))
	mux.Handle("/", s.staticHandler())

	ln, err := net.Listen("tcp", s.opts.Listen)
	if err != nil {
		return fmt.Errorf("web: listen %s: %w", s.opts.Listen, err)
	}
	s.log.Infof("dae_lan web UI listening on http://%s", s.opts.Listen)
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	return srv.Serve(ln)
}

// guard applies the shared-secret check. When no secret is configured the API
// is still bound to whatever the operator chose, which is why the default is
// only reachable from the LAN the bridges serve.
func (s *Server) guard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.opts.Secret != "" {
			got := r.Header.Get("X-Dae-Lan-Secret")
			if got == "" {
				got = r.URL.Query().Get("secret")
			}
			if got != s.opts.Secret {
				writeErr(w, http.StatusUnauthorized, "invalid secret")
				return
			}
		}
		next(w, r)
	}
}

func (s *Server) staticHandler() http.Handler {
	sub, err := fs.Sub(embeddedUI, "dist")
	if err != nil {
		return http.NotFoundHandler()
	}
	return http.FileServer(http.FS(sub))
}

// ---- API types ----

type nodeView struct {
	Name string `json:"name"`
	Link string `json:"link"`
}

type ifaceView struct {
	Interface string   `json:"interface"`
	Node      string   `json:"node"`
	Subnets   []string `json:"subnets"`
	Exists    bool     `json:"exists"`
	Bound     bool     `json:"bound"`
}

type statusView struct {
	Version     string      `json:"version"`
	Uptime      string      `json:"uptime"`
	Interfaces  []ifaceView `json:"interfaces"`
	Nodes       []nodeView  `json:"nodes"`
	Unresolved  []string    `json:"unresolved_interfaces"`
	BindCount   int         `json:"bind_count"`
	NodeCount   int         `json:"node_count"`
	GeneratedAt string      `json:"generated_at"`
}

var startTime = time.Now()

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	conf := s.backend.EffectiveConfig()
	plan := s.backend.Plan()
	writeJSON(w, http.StatusOK, s.buildStatus(conf, plan))
}

func (s *Server) buildStatus(conf *lancfg.Config, plan *engine.Plan) statusView {
	view := statusView{
		Version:     "dae_lan",
		Uptime:      time.Since(startTime).Truncate(time.Second).String(),
		GeneratedAt: time.Now().Format(time.RFC3339),
	}
	if conf != nil {
		view.NodeCount = len(conf.Nodes)
		for _, n := range conf.Nodes {
			view.Nodes = append(view.Nodes, nodeView{Name: n.Name, Link: n.Link})
		}
	}
	if plan != nil {
		view.BindCount = len(plan.Binds)
		view.Unresolved = plan.Unresolved
		for _, b := range plan.Binds {
			view.Interfaces = append(view.Interfaces, ifaceView{
				Interface: b.Interface,
				Node:      b.Node,
				Subnets:   b.Subnets,
				Exists:    len(b.Subnets) > 0,
				Bound:     true,
			})
		}
	}
	// When no datapath is running (every binding cleared), the plan is nil but
	// the operator's choices still exist in the effective config. Show them as
	// bound-but-stopped instead of silently reporting every bridge unbound,
	// otherwise the UI would misrepresent what is configured.
	if plan == nil && conf != nil {
		for _, b := range conf.Binds {
			subnets, _ := iface.ResolveSubnets([]string{b.Interface})
			view.Interfaces = append(view.Interfaces, ifaceView{
				Interface: b.Interface,
				Node:      b.Node,
				Subnets:   subnets[b.Interface],
				Exists:    iface.Exists(b.Interface),
				Bound:     true,
			})
		}
	}

	// Include bridges that exist but are not bound, so the UI can offer them.
	if conf != nil {
		bound := make(map[string]bool)
		for _, v := range view.Interfaces {
			bound[v.Interface] = true
		}
		for _, pattern := range discoveredPatterns(conf) {
			infos, err := iface.List([]string{pattern})
			if err != nil {
				continue
			}
			for _, info := range infos {
				if bound[info.Name] {
					continue
				}
				var subnets []string
				for _, sn := range info.Subnets {
					subnets = append(subnets, sn.String())
				}
				view.Interfaces = append(view.Interfaces, ifaceView{
					Interface: info.Name,
					Subnets:   subnets,
					Exists:    true,
				})
			}
		}
	}
	sort.Slice(view.Interfaces, func(i, j int) bool {
		return view.Interfaces[i].Interface < view.Interfaces[j].Interface
	})
	return view
}

// discoveredPatterns returns the docker bridge patterns to advertise.
func discoveredPatterns(conf *lancfg.Config) []string {
	seen := map[string]bool{}
	var out []string
	for _, b := range conf.Binds {
		if seen[b.Interface] {
			continue
		}
		seen[b.Interface] = true
		out = append(out, b.Interface)
	}
	out = append(out, "br-*", "docker*")
	return out
}

func (s *Server) handleInterfaces(w http.ResponseWriter, r *http.Request) {
	infos, err := iface.List([]string{"br-*", "docker*", "veth*"})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	type out struct {
		Name    string   `json:"name"`
		Subnets []string `json:"subnets"`
	}
	var list []out
	for _, info := range infos {
		var subs []string
		for _, sn := range info.Subnets {
			subs = append(subs, sn.String())
		}
		list = append(list, out{Name: info.Name, Subnets: subs})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	writeJSON(w, http.StatusOK, map[string]any{"interfaces": list})
}

func (s *Server) handleNodes(w http.ResponseWriter, r *http.Request) {
	conf := s.backend.EffectiveConfig()
	if conf == nil {
		writeErr(w, http.StatusInternalServerError, "no configuration loaded")
		return
	}
	var nodes []nodeView
	for _, n := range conf.Nodes {
		nodes = append(nodes, nodeView{Name: n.Name, Link: n.Link})
	}
	writeJSON(w, http.StatusOK, map[string]any{"nodes": nodes})
}

type bindRequest struct {
	// Interface is the bridge to change.
	Interface string `json:"interface"`
	// Node is the new node name. Empty clears the binding.
	Node string `json:"node"`
}

func (s *Server) handleBind(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST required")
		return
	}
	var req bindRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	req.Interface = strings.TrimSpace(req.Interface)
	req.Node = strings.TrimSpace(req.Node)
	if req.Interface == "" {
		writeErr(w, http.StatusBadRequest, "interface is required")
		return
	}

	conf := s.backend.EffectiveConfig()
	if conf == nil {
		writeErr(w, http.StatusInternalServerError, "no configuration loaded")
		return
	}
	if req.Node != "" {
		if _, ok := conf.NodeByName(req.Node); !ok {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("unknown node %q", req.Node))
			return
		}
	}

	overrides := s.backend.Overrides()
	if overrides == nil {
		overrides = map[string]string{}
	}
	overrides[req.Interface] = req.Node
	if err := s.backend.ApplyOverrides(r.Context(), overrides); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}
