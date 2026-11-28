package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	lancfg "github.com/daeuniverse/dae/dae_lan/internal/config"
	"github.com/daeuniverse/dae/dae_lan/internal/engine"
	"github.com/sirupsen/logrus"
)

// fakeBackend records the override call so the test can assert on it.
type fakeBackend struct {
	conf      *lancfg.Config
	plan      *engine.Plan
	overrides map[string]string
	applied   map[string]string
}

func (f *fakeBackend) Plan() *engine.Plan              { return f.plan }
func (f *fakeBackend) EffectiveConfig() *lancfg.Config { return f.conf }
func (f *fakeBackend) BaseConfig() *lancfg.Config      { return f.conf }
func (f *fakeBackend) Overrides() map[string]string    { return f.overrides }
func (f *fakeBackend) ApplyOverrides(ctx context.Context, o map[string]string) error {
	f.applied = o
	f.overrides = o
	return nil
}

func newFake() *fakeBackend {
	return &fakeBackend{
		conf: &lancfg.Config{
			Nodes: []lancfg.Node{
				{Name: "hk1", Link: "ss://a@example.com:1"},
				{Name: "us1", Link: "vmess://b"},
			},
			Binds: []lancfg.Bind{
				{Interface: "br-1a99ccdb6959", Node: "hk1"},
				{Interface: "br-6409eb79133b", Node: "us1"},
			},
		},
		plan: &engine.Plan{Binds: []engine.ResolvedBind{
			{Interface: "br-1a99ccdb6959", Node: "hk1", Group: "g1", Subnets: []string{"172.20.0.0/16"}},
			{Interface: "br-6409eb79133b", Node: "us1", Group: "g2", Subnets: []string{"192.168.48.0/20"}},
		}},
		overrides: map[string]string{},
	}
}

func newServer(t *testing.T, secret string) (*Server, *fakeBackend) {
	t.Helper()
	be := newFake()
	log := logrus.New()
	s, err := New(Options{Listen: "127.0.0.1:0", Secret: secret, Log: log}, be)
	if err != nil {
		t.Fatal(err)
	}
	return s, be
}

func doReq(s *Server, method, path, body string, hdr map[string]string) *httptest.ResponseRecorder {
	var r *http.Request
	if body != "" {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
	} else {
		r = httptest.NewRequest(method, path, nil)
	}
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()

	// Reach the same mux ListenAndServe builds.
	mux := http.NewServeMux()
	mux.HandleFunc("/api/status", s.guard(s.handleStatus))
	mux.HandleFunc("/api/interfaces", s.guard(s.handleInterfaces))
	mux.HandleFunc("/api/nodes", s.guard(s.handleNodes))
	mux.HandleFunc("/api/bind", s.guard(s.handleBind))
	mux.ServeHTTP(w, r)
	return w
}

func TestStatusReportsInterfacesAndNodes(t *testing.T) {
	s, _ := newServer(t, "")
	w := doReq(s, http.MethodGet, "/api/status", "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", w.Code, w.Body)
	}
	var st statusView
	if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st.NodeCount != 2 {
		t.Fatalf("node_count = %d", st.NodeCount)
	}
	if st.BindCount != 2 {
		t.Fatalf("bind_count = %d", st.BindCount)
	}
	byIface := map[string]ifaceView{}
	for _, it := range st.Interfaces {
		byIface[it.Interface] = it
	}
	if got := byIface["br-1a99ccdb6959"]; got.Node != "hk1" || len(got.Subnets) != 1 {
		t.Fatalf("br-1a99ccdb6959 = %+v", got)
	}
}

func TestBindSwitchesNode(t *testing.T) {
	s, be := newServer(t, "")
	w := doReq(s, http.MethodPost, "/api/bind",
		`{"interface":"br-1a99ccdb6959","node":"us1"}`,
		map[string]string{"Content-Type": "application/json"})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", w.Code, w.Body)
	}
	if be.applied["br-1a99ccdb6959"] != "us1" {
		t.Fatalf("applied = %v", be.applied)
	}
}

func TestBindRejectsUnknownNode(t *testing.T) {
	s, be := newServer(t, "")
	w := doReq(s, http.MethodPost, "/api/bind",
		`{"interface":"br-1a99ccdb6959","node":"nope"}`,
		map[string]string{"Content-Type": "application/json"})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", w.Code)
	}
	if be.applied != nil {
		t.Fatal("rejected request must not apply anything")
	}
}

func TestBindRequiresPOST(t *testing.T) {
	s, _ := newServer(t, "")
	if w := doReq(s, http.MethodGet, "/api/bind", "", nil); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", w.Code)
	}
}

func TestSecretEnforced(t *testing.T) {
	s, _ := newServer(t, "s3cret")
	if w := doReq(s, http.MethodGet, "/api/status", "", nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("no secret: status = %d, want 401", w.Code)
	}
	if w := doReq(s, http.MethodGet, "/api/status", "", map[string]string{"X-Dae-Lan-Secret": "s3cret"}); w.Code != http.StatusOK {
		t.Fatalf("with header: status = %d", w.Code)
	}
	if w := doReq(s, http.MethodGet, "/api/status?secret=s3cret", "", nil); w.Code != http.StatusOK {
		t.Fatalf("with query: status = %d", w.Code)
	}
}

func TestNodesEndpoint(t *testing.T) {
	s, _ := newServer(t, "")
	w := doReq(s, http.MethodGet, "/api/nodes", "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	var got struct {
		Nodes []nodeView `json:"nodes"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Nodes) != 2 {
		t.Fatalf("nodes = %v", got.Nodes)
	}
}

func TestEmbeddedUIIsServed(t *testing.T) {
	data, err := embeddedUI.ReadFile("dist/index.html")
	if err != nil {
		t.Fatalf("embedded UI missing: %v", err)
	}
	if !strings.Contains(string(data), "dae_lan") {
		t.Fatal("UI index.html looks wrong")
	}
}

// After clearing every binding the status endpoint must still describe the
// configured (stopped) bindings rather than reporting all bridges unbound.
func TestStatusShowsBindingsWhenPlanIsNil(t *testing.T) {
	conf := &lancfg.Config{
		Nodes: []lancfg.Node{{Name: "hk1", Link: "ss://a"}},
		Binds: []lancfg.Bind{{Interface: "definitely-not-a-real-iface0", Node: "hk1"}},
	}
	view := (&Server{}).buildStatus(conf, nil)
	if view.BindCount != 0 {
		t.Fatalf("bind_count = %d, want 0 (no running plan)", view.BindCount)
	}
	var found bool
	for _, it := range view.Interfaces {
		if it.Interface == "definitely-not-a-real-iface0" {
			found = true
			if !it.Bound || it.Node != "hk1" {
				t.Fatalf("iface view = %+v, want bound to hk1", it)
			}
		}
	}
	if !found {
		t.Fatal("configured binding missing from status while datapath is stopped")
	}
}
