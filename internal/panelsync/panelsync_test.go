package panelsync

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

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
}

func (f *fakePanel) Get(_ context.Context, path string, out any) error {
	switch {
	case strings.HasPrefix(path, "/endpoints"):
		raw, _ := json.Marshal(map[string]any{"items": f.eps, "total": len(f.eps)})
		return json.Unmarshal(raw, out)
	case strings.HasPrefix(path, "/nodes"):
		items := []map[string]any{}
		for _, n := range f.nodes {
			items = append(items, map[string]any{"name": n})
		}
		raw, _ := json.Marshal(map[string]any{"items": items, "total": len(items)})
		return json.Unmarshal(raw, out)
	}
	return &panel.Error{Status: 404, Message: "no route"}
}

func (f *fakePanel) Post(_ context.Context, path string, body any, _ string, out any) error {
	if path != "/endpoints" {
		return &panel.Error{Status: 404}
	}
	f.nextID++
	e := body.(Endpoint)
	e.ID = f.nextID
	f.eps = append(f.eps, e)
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
	if st := s.Status(ctx); !st.Missing || !st.Registered {
		t.Fatalf("status %+v; want missing", st)
	}
	if err := s.Recreate(ctx); err != nil || len(p.eps) != 1 {
		t.Fatalf("Recreate: %v, %d endpoints", err, len(p.eps))
	}
	if st := s.Status(ctx); st.Missing || st.EndpointID != p.eps[0].ID {
		t.Fatalf("status after recreate %+v", st)
	}
}

func TestNothingBeforeRegistration(t *testing.T) {
	s, _ := setup(t, nil)
	if err := s.Once(context.Background()); !errors.Is(err, ErrNotRegistered) {
		t.Fatalf("Once before registration: %v", err)
	}
	if st := s.Status(context.Background()); st.Registered {
		t.Fatal("registered before registration")
	}
}
