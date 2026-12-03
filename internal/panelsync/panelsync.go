// Package panelsync is NX Mesh's side of the panel: it keeps one
// tailscale endpoint in the panel's pool pointing the nodes at this
// Headscale with the fleet key, and removes from the tailnet the devices of
// nodes the panel no longer has.
//
// The endpoint is made once and then only corrected: NX Mesh sets its
// control URL and auth key and leaves every other field to the admin. One
// the admin deleted in the panel is not made again behind their back; the
// admin page offers to.
package panelsync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nx-panel/addon-kit/panel"
	"gorm.io/gorm"

	"github.com/nx-panel/mesh/internal/mesh"
	"github.com/nx-panel/mesh/internal/store"
)

// EndpointTag is the tag the endpoint is made with. The admin may rename
// it in the panel; NX Mesh follows it by id.
const EndpointTag = "nx-mesh"

// The values kept in the store.
const (
	keyEndpointID = "panel.endpoint_id"
	keyLastError  = "panel.last_error"
	keyLastSync   = "panel.last_sync"
)

// staleAfter is how long a device of a node the panel no longer has must
// have been offline before it is removed: a node deleted in the panel is
// stopped by it, so its device goes quiet; one that is still talking is
// left alone.
const staleAfter = 10 * time.Minute

// Panel is the part of the panel client this package calls.
type Panel interface {
	Get(ctx context.Context, path string, out any) error
	Post(ctx context.Context, path string, body any, idempotencyKey string, out any) error
	Put(ctx context.Context, path string, body any, out any) error
}

// Sync is the link to the panel.
type Sync struct {
	DB   *gorm.DB
	Mesh *mesh.Mesh
	// ControlURL is the address the endpoint points the nodes at.
	ControlURL string
	// Panel is the client while NX Mesh is registered, nil before.
	Panel func() Panel

	mu sync.Mutex
}

// Endpoint is the panel's endpoint row, as much of it as NX Mesh reads.
type Endpoint struct {
	ID     uint            `json:"id,omitempty"`
	Tag    string          `json:"tag"`
	Type   string          `json:"type"`
	Config json.RawMessage `json:"config"`
	// The rest is sent back as the panel gave it: PUT replaces the row.
	UseNodeCert   bool  `json:"useNodeCert"`
	CertificateID *uint `json:"certificateId"`
}

// Status is what the admin page shows of the link.
type Status struct {
	Registered bool
	EndpointID uint
	Tag        string
	Missing    bool // made once, since deleted in the panel
	LastSync   time.Time
	LastError  string
}

// ErrNotRegistered is a call before the panel has registered NX Mesh.
var ErrNotRegistered = errors.New("NX Mesh is not registered with a panel yet")

// Status reads the link's state; with the panel reachable it also checks
// the endpoint is still there.
func (s *Sync) Status(ctx context.Context) Status {
	st := Status{EndpointID: s.endpointID(), LastError: store.Get(s.DB, keyLastError)}
	if t, err := strconv.ParseInt(store.Get(s.DB, keyLastSync), 10, 64); err == nil && t > 0 {
		st.LastSync = time.Unix(t, 0)
	}
	p := s.Panel()
	st.Registered = p != nil
	if p == nil || st.EndpointID == 0 {
		return st
	}
	ep, err := s.find(ctx, p, st.EndpointID)
	switch {
	case err == nil && ep == nil:
		st.Missing = true
	case err == nil:
		st.Tag = ep.Tag
	}
	return st
}

func (s *Sync) endpointID() uint {
	n, _ := strconv.ParseUint(store.Get(s.DB, keyEndpointID), 10, 64)
	return uint(n)
}

// Run syncs now and then every interval until ctx ends.
func (s *Sync) Run(ctx context.Context, every time.Duration) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		if err := s.Once(ctx); err != nil && !errors.Is(err, ErrNotRegistered) {
			log.Printf("panel: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// Once corrects the endpoint (making it the first time) and removes the
// devices of nodes the panel no longer has.
func (s *Sync) Once(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.Panel()
	if p == nil {
		return ErrNotRegistered
	}
	err := errors.Join(s.endpoint(ctx, p, false), s.prune(ctx, p))
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	_ = store.Set(s.DB, keyLastError, msg)
	_ = store.Set(s.DB, keyLastSync, strconv.FormatInt(time.Now().Unix(), 10))
	return err
}

// Recreate makes the endpoint again after the admin deleted it in the
// panel (the admin page's button).
func (s *Sync) Recreate(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.Panel()
	if p == nil {
		return ErrNotRegistered
	}
	return s.endpoint(ctx, p, true)
}

// endpoint makes the endpoint when NX Mesh never made one (or remake is
// asked), and otherwise sets its control URL and key where they drifted.
func (s *Sync) endpoint(ctx context.Context, p Panel, remake bool) error {
	key, err := s.Mesh.Key()
	if err != nil {
		return err
	}
	id := s.endpointID()
	if id != 0 {
		ep, err := s.find(ctx, p, id)
		if err != nil {
			return err
		}
		if ep != nil {
			return s.correct(ctx, p, ep, key)
		}
		if !remake {
			// Deleted in the panel: the admin's choice, until they ask.
			return nil
		}
	}
	cfg, _ := json.Marshal(map[string]any{"control_url": s.ControlURL, "auth_key": key})
	tag, err := s.freeTag(ctx, p)
	if err != nil {
		return err
	}
	var made Endpoint
	body := Endpoint{Tag: tag, Type: "tailscale", Config: cfg}
	if err := p.Post(ctx, "/endpoints", body, "nx-mesh-endpoint-"+strconv.FormatUint(uint64(id), 10)+"-"+tag, &made); err != nil {
		return fmt.Errorf("making the endpoint: %w", err)
	}
	if made.ID == 0 {
		return errors.New("making the endpoint: the panel answered no id")
	}
	log.Printf("panel: made endpoint %q (id %d)", made.Tag, made.ID)
	return store.Set(s.DB, keyEndpointID, strconv.FormatUint(uint64(made.ID), 10))
}

// correct puts the control URL and key back on an endpoint where they
// drifted, keeping every other field the admin set.
func (s *Sync) correct(ctx context.Context, p Panel, ep *Endpoint, key string) error {
	cfg := map[string]any{}
	if len(ep.Config) > 0 && string(ep.Config) != "null" {
		if err := json.Unmarshal(ep.Config, &cfg); err != nil {
			return fmt.Errorf("the endpoint's config: %w", err)
		}
	}
	if cfg["control_url"] == s.ControlURL && cfg["auth_key"] == key && ep.Type == "tailscale" {
		return nil
	}
	cfg["control_url"] = s.ControlURL
	cfg["auth_key"] = key
	raw, _ := json.Marshal(cfg)
	ep.Config = raw
	ep.Type = "tailscale"
	id := ep.ID
	ep.ID = 0
	if err := p.Put(ctx, "/endpoints/"+strconv.FormatUint(uint64(id), 10), ep, nil); err != nil {
		return fmt.Errorf("correcting the endpoint: %w", err)
	}
	log.Printf("panel: set endpoint %q's control URL and key", ep.Tag)
	return nil
}

// endpoints lists the panel's endpoints.
func (s *Sync) endpoints(ctx context.Context, p Panel) ([]Endpoint, error) {
	var list struct {
		Items []Endpoint `json:"items"`
	}
	if err := p.Get(ctx, "/endpoints?limit=1000", &list); err != nil {
		return nil, fmt.Errorf("reading the endpoints: %w", err)
	}
	return list.Items, nil
}

// find is the endpoint with that id, nil when it is gone.
func (s *Sync) find(ctx context.Context, p Panel, id uint) (*Endpoint, error) {
	eps, err := s.endpoints(ctx, p)
	if err != nil {
		return nil, err
	}
	for i := range eps {
		if eps[i].ID == id {
			return &eps[i], nil
		}
	}
	return nil, nil
}

// freeTag is EndpointTag, or EndpointTag-2, -3 … when the admin already
// has an endpoint by that name.
func (s *Sync) freeTag(ctx context.Context, p Panel) (string, error) {
	eps, err := s.endpoints(ctx, p)
	if err != nil {
		return "", err
	}
	taken := map[string]bool{}
	for _, e := range eps {
		taken[strings.ToLower(e.Tag)] = true
	}
	tag := EndpointTag
	for n := 2; taken[tag]; n++ {
		tag = EndpointTag + "-" + strconv.Itoa(n)
	}
	return tag, nil
}

// prune removes the devices of nodes the panel no longer has: a tagged
// device whose name is no node's, quiet for staleAfter.
func (s *Sync) prune(ctx context.Context, p Panel) error {
	var list struct {
		Items []struct {
			Name string `json:"name"`
		} `json:"items"`
		Total int `json:"total"`
	}
	if err := p.Get(ctx, "/nodes?limit=10000", &list); err != nil {
		return fmt.Errorf("reading the nodes: %w", err)
	}
	if len(list.Items) < list.Total {
		// Not the whole fleet: a node missing from the page would read as
		// deleted.
		return nil
	}
	names := map[string]bool{}
	for _, n := range list.Items {
		names[strings.ToLower(n.Name)] = true
	}
	var errs []error
	for _, d := range s.Mesh.Devices() {
		if names[strings.ToLower(d.Name)] || !tagged(d) || d.Online || time.Since(d.LastSeen) < staleAfter {
			continue
		}
		if err := s.Mesh.DeleteDevice(d.ID); err != nil {
			errs = append(errs, err)
			continue
		}
		log.Printf("panel: removed device %q (%v): the panel has no node by that name", d.Name, d.Addresses)
	}
	return errors.Join(errs...)
}

func tagged(d mesh.Device) bool {
	for _, t := range d.Tags {
		if t == mesh.Tag {
			return true
		}
	}
	return false
}

// Client adapts the kit's client.
func Client(c *panel.Client) Panel { return c }
