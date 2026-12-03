package panelsync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nx-panel/addon-kit/panel"

	"github.com/nx-panel/mesh/internal/mesh"
	"github.com/nx-panel/mesh/internal/store"
)

// fakePanel is the pool and the node list, as the panel's API answers them.
type fakePanel struct {
	eps    []Endpoint
	nodes  []string
	nextID uint
	puts   int
	// page caps a page below what NX Mesh asks for; 0 is no cap.
	page int
	// lostAnswer makes the next POST take effect and its answer fail.
	lostAnswer   bool
	unauthorized bool
	// ids are the nodes' ids, by position; nil numbers them 1, 2, 3 …
	ids []uint
	// keys are the Idempotency-Keys of the POSTs, in order.
	keys []string
}

func (f *fakePanel) nodeIDs(i int) uint {
	if f.ids != nil {
		return f.ids[i]
	}
	return uint(i + 1)
}

func (f *fakePanel) Get(_ context.Context, path string, out any) error {
	if f.unauthorized {
		return &panel.Error{Status: http.StatusUnauthorized, Message: "bad token"}
	}
	u, _ := url.Parse(path)
	limit, _ := strconv.Atoi(u.Query().Get("limit"))
	offset, _ := strconv.Atoi(u.Query().Get("offset"))
	if f.page > 0 && limit > f.page {
		limit = f.page // the panel's own cap
	}
	page := func(n int) (int, int) {
		lo := min(offset, n)
		return lo, min(lo+limit, n)
	}
	switch u.Path {
	case "/endpoints":
		lo, hi := page(len(f.eps))
		raw, _ := json.Marshal(map[string]any{"items": f.eps[lo:hi], "total": len(f.eps)})
		return json.Unmarshal(raw, out)
	case "/nodes":
		items := []map[string]any{}
		for i, n := range f.nodes {
			items = append(items, map[string]any{"id": f.nodeIDs(i), "name": n})
		}
		lo, hi := page(len(items))
		raw, _ := json.Marshal(map[string]any{"items": items[lo:hi], "total": len(items)})
		return json.Unmarshal(raw, out)
	}
	return &panel.Error{Status: 404, Message: "no route"}
}

func (f *fakePanel) Post(_ context.Context, path string, body any, key string, out any) error {
	if path != "/endpoints" {
		return &panel.Error{Status: 404}
	}
	f.keys = append(f.keys, key)
	f.nextID++
	e := body.(Endpoint)
	e.ID = f.nextID
	f.eps = append(f.eps, e)
	if f.lostAnswer {
		f.lostAnswer = false
		return errors.New("the answer was lost")
	}
	raw, _ := json.Marshal(e)
	return json.Unmarshal(raw, out)
}

func (f *fakePanel) Put(_ context.Context, path string, body any, _ any) error {
	id, _ := strconv.Atoi(strings.TrimPrefix(path, "/endpoints/"))
	for i := range f.eps {
		if f.eps[i].ID == uint(id) {
			e := *body.(*Endpoint)
			e.ID = f.eps[i].ID
			f.eps[i] = e
			f.puts++
			return nil
		}
	}
	return &panel.Error{Status: 404}
}

func setup(t *testing.T, p *fakePanel) (*Sync, *mesh.Mesh) {
	t.Helper()
	dir := t.TempDir()
	gdb, err := store.Open(filepath.Join(dir, "mesh.db"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := mesh.Open(mesh.Options{Dir: filepath.Join(dir, "hs"), ServerURL: "https://mesh.example:8098"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	s := &Sync{DB: gdb, Mesh: m, ControlURL: "https://mesh.example:8098", Panel: func() Panel {
		if p == nil {
			return nil
		}
		return p
	}}
	return s, m
}

func config(t *testing.T, e Endpoint) map[string]any {
	t.Helper()
	cfg := map[string]any{}
	if err := json.Unmarshal(e.Config, &cfg); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// TestTheEndpointIsMadeOnceAndCorrected: the first sync makes the endpoint
// with the control URL and key; a drift in them is put back with the
// admin's own fields kept; a second sync with nothing drifted writes
// nothing.
func TestTheEndpointIsMadeOnceAndCorrected(t *testing.T) {
	p := &fakePanel{eps: []Endpoint{{ID: 0, Tag: "nx-mesh", Type: "wireguard"}}}
	p.nextID = 10
	s, m := setup(t, p)
	ctx := context.Background()
	if err := s.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if len(p.eps) != 2 || p.eps[1].Tag != "nx-mesh-2" || p.eps[1].Type != "tailscale" {
		t.Fatalf("made %+v; want nx-mesh-2 beside the admin's nx-mesh", p.eps)
	}
	key, _ := m.Key()
	cfg := config(t, p.eps[1])
	if cfg["control_url"] != "https://mesh.example:8098" || cfg["auth_key"] != key {
		t.Fatalf("config %v", cfg)
	}
	if err := s.Once(ctx); err != nil || p.puts != 0 || len(p.eps) != 2 {
		t.Fatalf("an unchanged endpoint was written: puts %d, eps %d, %v", p.puts, len(p.eps), err)
	}
	// The admin adds a route and someone breaks the URL.
	p.eps[1].Config = json.RawMessage(`{"control_url":"https://elsewhere","auth_key":"old","advertise_routes":["10.0.0.0/8"]}`)
	if err := s.Once(ctx); err != nil {
		t.Fatal(err)
	}
	cfg = config(t, p.eps[1])
	if p.puts != 1 || cfg["control_url"] != "https://mesh.example:8098" || cfg["auth_key"] != key {
		t.Fatalf("not corrected: %v (puts %d)", cfg, p.puts)
	}
	if routes, _ := cfg["advertise_routes"].([]any); len(routes) != 1 {
		t.Fatalf("the admin's field was lost: %v", cfg)
	}
	// A new key reaches the endpoint at the next sync.
	fresh, _ := m.NewKey()
	if err := s.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if cfg = config(t, p.eps[1]); cfg["auth_key"] != fresh {
		t.Fatalf("the new key did not reach the endpoint: %v", cfg)
	}
}

// TestADeletedEndpointIsNotMadeAgainUnasked: the admin's delete stands
// until Recreate.
func TestADeletedEndpointIsNotMadeAgainUnasked(t *testing.T) {
	p := &fakePanel{}
	s, _ := setup(t, p)
	ctx := context.Background()
	if err := s.Once(ctx); err != nil {
		t.Fatal(err)
	}
	p.eps = nil
	if err := s.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if len(p.eps) != 0 {
		t.Fatal("the deleted endpoint was made again")
	}
	if st := s.Status(); !st.Missing || !st.Registered {
		t.Fatalf("status %+v; want missing", st)
	}
	if err := s.Recreate(ctx); err != nil || len(p.eps) != 1 {
		t.Fatalf("Recreate: %v, %d endpoints", err, len(p.eps))
	}
	if st := s.Status(); st.Missing || st.EndpointID != p.eps[0].ID {
		t.Fatalf("status after recreate %+v", st)
	}
}

func TestNothingBeforeRegistration(t *testing.T) {
	s, _ := setup(t, nil)
	if err := s.Once(context.Background()); !errors.Is(err, ErrNotRegistered) {
		t.Fatalf("Once before registration: %v", err)
	}
	if st := s.Status(); st.Registered {
		t.Fatal("registered before registration")
	}
}

// TestAnotherPanelsEndpointIsNeverTouched: an endpoint id is a row of the
// panel NX Mesh made it in. Registered with another panel, where that
// number is the admin's WireGuard server, NX Mesh leaves it alone and makes
// its own.
func TestAnotherPanelsEndpointIsNeverTouched(t *testing.T) {
	p := &fakePanel{}
	s, _ := setup(t, p)
	id := "panel-one"
	s.PanelID = func() string { return id }
	ctx := context.Background()
	if err := s.Once(ctx); err != nil {
		t.Fatal(err)
	}
	made := p.eps[0].ID
	// A second panel, whose endpoint by the same number is not ours.
	id = "panel-two"
	p.eps = []Endpoint{{ID: made, Tag: "wg-main", Type: "wireguard", Config: json.RawMessage(`{"listen_port":51820}`)}}
	p.nextID = made
	if err := s.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if p.puts != 0 || p.eps[0].Type != "wireguard" || string(p.eps[0].Config) != `{"listen_port":51820}` {
		t.Fatalf("the other panel's endpoint was written: %+v", p.eps[0])
	}
	if len(p.eps) != 2 || p.eps[1].Type != "tailscale" {
		t.Fatalf("no endpoint made in the second panel: %+v", p.eps)
	}
	if st := s.Status(); st.EndpointID != p.eps[1].ID || st.Missing {
		t.Fatalf("status %+v", st)
	}
}

// TestAnEndpointMadeIntoAnotherKindIsLeftAlone: in the same panel, the
// admin turning NX Mesh's endpoint into another kind is the admin's call.
func TestAnEndpointMadeIntoAnotherKindIsLeftAlone(t *testing.T) {
	p := &fakePanel{}
	s, _ := setup(t, p)
	ctx := context.Background()
	if err := s.Once(ctx); err != nil {
		t.Fatal(err)
	}
	p.eps[0].Type = "wireguard"
	p.eps[0].Config = json.RawMessage(`{}`)
	if err := s.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if p.puts != 0 || p.eps[0].Type != "wireguard" {
		t.Fatalf("the endpoint was turned back: %+v", p.eps[0])
	}
	if st := s.Status(); !st.Missing {
		t.Fatalf("status %+v; want missing", st)
	}
}

// TestALostAnswerMakesNoSecondEndpoint: a POST that took effect but whose
// answer was lost is found at the next sync, not made again.
func TestALostAnswerMakesNoSecondEndpoint(t *testing.T) {
	p := &fakePanel{lostAnswer: true}
	s, _ := setup(t, p)
	ctx := context.Background()
	if err := s.Once(ctx); err == nil {
		t.Fatal("the lost answer was not reported")
	}
	if err := s.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if len(p.eps) != 1 {
		t.Fatalf("%d endpoints after a lost answer; want the one", len(p.eps))
	}
	if st := s.Status(); st.EndpointID != p.eps[0].ID || st.Tag != EndpointTag {
		t.Fatalf("status %+v", st)
	}
}

// TestEveryPageIsRead: a pool larger than the panel's page still has NX
// Mesh's endpoint in it.
func TestEveryPageIsRead(t *testing.T) {
	p := &fakePanel{page: 2}
	for i := 1; i <= 5; i++ {
		p.eps = append(p.eps, Endpoint{ID: uint(i), Tag: "e" + strconv.Itoa(i), Type: "wireguard"})
	}
	p.nextID = 5
	s, _ := setup(t, p)
	ctx := context.Background()
	if err := s.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if len(p.eps) != 6 {
		t.Fatalf("%d endpoints; the one on the last page was not found and made again", len(p.eps))
	}
	if st := s.Status(); st.Missing || st.EndpointID != 6 {
		t.Fatalf("status %+v", st)
	}
}

// TestARefusedTokenIsReportedNotForgotten: the panel refuses a suspended
// addon's token as it does a deleted one. NX Mesh says so and keeps the
// registration and the endpoint, so a resumed addon carries on.
func TestARefusedTokenIsReportedNotForgotten(t *testing.T) {
	p := &fakePanel{}
	s, _ := setup(t, p)
	ctx := context.Background()
	if err := s.Once(ctx); err != nil {
		t.Fatal(err)
	}
	made := p.eps[0].ID
	p.unauthorized = true
	if err := s.Once(ctx); !errors.Is(err, ErrRefused) {
		t.Fatalf("a refused token: %v", err)
	}
	if st := s.Status(); st.EndpointID != made || !st.Refused || !strings.Contains(st.LastError, "forget the panel") {
		t.Fatalf("status %+v", st)
	}
	p.unauthorized = false
	if err := s.Once(ctx); err != nil || len(p.eps) != 1 {
		t.Fatalf("after resume: %v, %d endpoints", err, len(p.eps))
	}
}

// TestARecreateWhoseAnswerWasLostIsTakenBack: the stored id is still the
// deleted endpoint's; the next sync finds the one Recreate made and keeps
// it current, rather than reporting it missing for good.
func TestARecreateWhoseAnswerWasLostIsTakenBack(t *testing.T) {
	p := &fakePanel{}
	s, m := setup(t, p)
	ctx := context.Background()
	if err := s.Once(ctx); err != nil {
		t.Fatal(err)
	}
	p.eps = nil // the admin deletes it
	p.lostAnswer = true
	if err := s.Recreate(ctx); err == nil {
		t.Fatal("the lost answer was not reported")
	}
	if err := s.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if st := s.Status(); st.Missing || st.EndpointID != p.eps[0].ID {
		t.Fatalf("status %+v; want the recreated endpoint", st)
	}
	fresh, _ := m.NewKey()
	if err := s.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if cfg := config(t, p.eps[0]); cfg["auth_key"] != fresh || len(p.eps) != 1 {
		t.Fatalf("the recreated endpoint is not kept current: %v, %d endpoints", cfg, len(p.eps))
	}
}

// TestForgetPanelClearsTheLink: forgetting the panel drops the endpoint id
// and the last error, so the next panel starts clean.
func TestForgetPanelClearsTheLink(t *testing.T) {
	p := &fakePanel{}
	s, _ := setup(t, p)
	ctx := context.Background()
	if err := s.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.ForgetPanel(); err != nil {
		t.Fatal(err)
	}
	if st := s.Status(); st.EndpointID != 0 || st.LastError != "" || st.Tag != "" {
		t.Fatalf("status %+v", st)
	}
}

// fakeMesh is a tailnet of devices, for prune.
type fakeMesh struct {
	devices []mesh.Device
	deleted []uint64
	key     string // "" is hskey-auth-test
}

func (f *fakeMesh) Key() (string, error) {
	if f.key != "" {
		return f.key, nil
	}
	return "hskey-auth-test", nil
}
func (f *fakeMesh) Devices() []mesh.Device { return f.devices }
func (f *fakeMesh) DeleteDevice(id uint64) error {
	f.deleted = append(f.deleted, id)
	return nil
}

// TestPruneRemovesOnlyWhatNothingUses: a quiet tagged device with no node
// by its name goes, and so does an older one of a node that has a newer
// device; a device that is online, recently seen or untagged stays, and
// the newest device of a live node stays however quiet.
func TestPruneRemovesOnlyWhatNothingUses(t *testing.T) {
	old := time.Now().Add(-time.Hour)
	recent := time.Now().Add(-time.Minute)
	tag := []string{mesh.Tag}
	fm := &fakeMesh{devices: []mesh.Device{
		{ID: 8, Name: "Edge", Tags: tag, LastSeen: old},           // a node of its own: kept
		{ID: 9, Name: "edge", Tags: tag, LastSeen: old},           // another node, not a newer Edge: kept
		{ID: 1, Name: "gone", Tags: tag, LastSeen: old},           // no node: removed
		{ID: 2, Name: "node-a", Tags: tag, LastSeen: old},         // an older device of node-a: removed
		{ID: 3, Name: "node-a", Tags: tag, LastSeen: old},         // node-a's newest: kept
		{ID: 4, Name: "gone-online", Tags: tag, Online: true},     // online: kept
		{ID: 5, Name: "gone-recent", Tags: tag, LastSeen: recent}, // quiet only a minute: kept
		{ID: 6, Name: "untagged", LastSeen: old},                  // not the fleet's: kept
		{ID: 7, Name: "never-seen", Tags: tag},                    // never online, no node: removed
	}}
	p := &fakePanel{nodes: []string{"node-a", "Edge", "edge"}, page: 2}
	s, _ := setup(t, p)
	s.Mesh = fm
	s.see(seen{id: 1, tag: EndpointTag})
	if err := s.prune(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(fm.deleted); got != "[1 2 7]" {
		t.Fatalf("removed %s; want [1 2 7]", got)
	}
}

// TestPruneRemovesNothingFromAPartialList: a node missing from what was
// read would read as deleted.
func TestPruneRemovesNothingFromAPartialList(t *testing.T) {
	fm := &fakeMesh{devices: []mesh.Device{{ID: 1, Name: "node-c", Tags: []string{mesh.Tag}}}}
	p := &shrinkingPanel{fakePanel: fakePanel{nodes: []string{"node-a", "node-b", "node-c"}, page: 2}}
	s, _ := setup(t, &p.fakePanel)
	s.Mesh = fm
	s.see(seen{id: 1, tag: EndpointTag})
	if err := s.prune(context.Background(), p); err == nil || len(fm.deleted) != 0 {
		t.Fatalf("prune on a partial list: %v, removed %v", err, fm.deleted)
	}
}

// TestPruneRemovesNothingWhenTheListShifted: one node removed and another
// added between two pages keeps the total, and shifts a node past the
// read; the overlap row catches it.
func TestPruneRemovesNothingWhenTheListShifted(t *testing.T) {
	fm := &fakeMesh{devices: []mesh.Device{{ID: 1, Name: "node-c", Tags: []string{mesh.Tag}}}}
	p := &swappingPanel{fakePanel: fakePanel{nodes: []string{"node-a", "node-b", "node-c"}, ids: []uint{1, 2, 3}, page: 2}}
	s, _ := setup(t, &p.fakePanel)
	s.Mesh = fm
	s.see(seen{id: 1, tag: EndpointTag})
	if err := s.prune(context.Background(), p); err == nil || len(fm.deleted) != 0 {
		t.Fatalf("prune on a shifted list: %v, removed %v", err, fm.deleted)
	}
}

// swappingPanel, between its first page and its second, loses its first
// node and gains a fourth: the total stays three.
type swappingPanel struct {
	fakePanel
	reads int
}

func (p *swappingPanel) Get(ctx context.Context, path string, out any) error {
	p.reads++
	if p.reads == 2 {
		p.nodes = []string{"node-b", "node-c", "node-d"}
		p.ids = []uint{2, 3, 4}
	}
	return p.fakePanel.Get(ctx, path, out)
}

// shrinkingPanel loses a node between its first page and its second.
type shrinkingPanel struct {
	fakePanel
	reads int
}

func (p *shrinkingPanel) Get(ctx context.Context, path string, out any) error {
	p.reads++
	if p.reads == 2 {
		p.nodes = p.nodes[1:]
		p.ids = []uint{2, 3}
	}
	return p.fakePanel.Get(ctx, path, out)
}

// TestEachEndpointMadeHasItsOwnKey: the Idempotency-Key names the panel and
// the endpoint it replaces, so a Recreate is not answered with the first
// endpoint's replay, nor another panel's make with this one's.
func TestEachEndpointMadeHasItsOwnKey(t *testing.T) {
	p := &fakePanel{}
	s, _ := setup(t, p)
	s.PanelID = func() string { return "panel-one" }
	ctx := context.Background()
	if err := s.Once(ctx); err != nil {
		t.Fatal(err)
	}
	p.eps = nil
	if err := s.Recreate(ctx); err != nil {
		t.Fatal(err)
	}
	if len(p.keys) != 2 || p.keys[0] != "nx-mesh-endpoint-panel-one-0" || p.keys[1] != "nx-mesh-endpoint-panel-one-1" {
		t.Fatalf("keys %q", p.keys)
	}
}

// TestPruneRemovesNothingWhenDevicesAreNotNamedByNode: with a hostname of
// the admin's own on the endpoint, or no endpoint known, a device's name
// says nothing of its node, and nothing is removed for it.
func TestPruneRemovesNothingWhenDevicesAreNotNamedByNode(t *testing.T) {
	old := time.Now().Add(-time.Hour)
	fm := &fakeMesh{devices: []mesh.Device{
		{ID: 1, Name: "edge", Tags: []string{mesh.Tag}, LastSeen: old},
		{ID: 2, Name: "edge", Tags: []string{mesh.Tag}, LastSeen: old},
	}}
	p := &fakePanel{nodes: []string{"node-a"}}
	s, real := setup(t, p)
	// The endpoint made with the real tailnet, which has no devices yet.
	if err := s.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	s.Mesh = fm
	for _, v := range []seen{{}, {id: 1, missing: true}, {id: 1, hostname: true}} {
		s.see(v)
		if err := s.prune(context.Background(), p); err != nil || len(fm.deleted) != 0 {
			t.Fatalf("seen %+v: %v, removed %v", v, err, fm.deleted)
		}
	}
	// Through a sync: the admin set a hostname on the endpoint.
	key, _ := real.Key()
	fm.key = key
	p.eps[0].Config = json.RawMessage(`{"control_url":"https://mesh.example:8098","auth_key":"` + key + `","hostname":"edge"}`)
	if err := s.Once(context.Background()); err != nil || len(fm.deleted) != 0 {
		t.Fatalf("a sync with the admin's hostname: %v, removed %v", err, fm.deleted)
	}
}

// TestNothingIsPrunedBeforeTheNodesCouldReconnect: for staleAfter after Run
// starts, prune removes nothing, whatever the devices' last-seen times say.
func TestNothingIsPrunedBeforeTheNodesCouldReconnect(t *testing.T) {
	fm := &fakeMesh{devices: []mesh.Device{{ID: 1, Name: "renamed-while-down", Tags: []string{mesh.Tag}, LastSeen: time.Now().Add(-time.Hour)}}}
	p := &fakePanel{nodes: []string{"node-a"}}
	s, _ := setup(t, p)
	s.Mesh = fm
	s.see(seen{id: 1, tag: EndpointTag})
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Run does one pass and returns
	s.Run(ctx, time.Hour)
	if err := s.prune(context.Background(), p); err != nil || len(fm.deleted) != 0 {
		t.Fatalf("pruned right after the start: %v, removed %v", err, fm.deleted)
	}
	s.pruneFrom.Store(time.Now().Add(-time.Second).Unix())
	if err := s.prune(context.Background(), p); err != nil || len(fm.deleted) != 1 {
		t.Fatalf("after the grace: %v, removed %v", err, fm.deleted)
	}
}
