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
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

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
	// keyEndpointPanel names the panel the endpoint id is one of: an id
	// is a row of one panel's pool, and the same number in another panel
	// is someone else's endpoint.
	keyEndpointPanel = "panel.endpoint_panel"
	keyLastError     = "panel.last_error"
	keyRefused       = "panel.refused"
	keyLastSync      = "panel.last_sync"
)

// pageSize is the panel's largest page.
const pageSize = 1000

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

// Mesh is the part of the tailnet this package uses.
type Mesh interface {
	Key() (string, error)
	Devices() []mesh.Device
	DeleteDevice(id uint64) error
}

// Sync is the link to the panel.
type Sync struct {
	DB   *gorm.DB
	Mesh Mesh
	// ControlURL is the address the endpoint points the nodes at.
	ControlURL string
	// Panel is the client while NX Mesh is registered, nil before.
	Panel func() Panel
	// PanelID names the panel Panel talks to; nil or "" when it names none.
	PanelID func() string
	// ForgetCredentials drops the registration (the kit's Forget); nil in
	// tests.
	ForgetCredentials func() error

	mu sync.Mutex // one sync at a time

	kick     chan struct{} // Kick's, made once (kickOnce)
	kickOnce sync.Once

	// pruneFrom is when Run lets prune remove devices: staleAfter after it
	// starts. Headscale records a device's last-seen time when it goes,
	// not while it is connected, so after a stop that was not clean, or one
	// longer than staleAfter, every device reads as long gone until the
	// nodes have had the time to reconnect — and one whose node was renamed
	// meanwhile would be removed for a name it has not had the chance to
	// change.
	pruneFrom atomic.Int64

	seenMu sync.Mutex
	seen   seen
}

// seen is what the last sync found of the endpoint, for the admin page,
// which does not ask the panel on every load.
type seen struct {
	id      uint
	tag     string
	missing bool
	// hostname is the endpoint's own: every node then joins under it,
	// and a device's name says nothing of its node.
	hostname bool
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
	// Refused is the last sync's panel refusing NX Mesh's token
	// (ErrRefused), which the page says in the admin's language.
	Refused   bool
	LastSync  time.Time
	LastError string
}

// ErrNotRegistered is a call before the panel has registered NX Mesh.
var ErrNotRegistered = errors.New("NX Mesh is not registered with a panel yet")

// Status is the link's state as the last sync found it.
func (s *Sync) Status() Status {
	st := Status{LastError: store.Get(s.DB, keyLastError), Refused: store.Get(s.DB, keyRefused) != ""}
	if t, err := strconv.ParseInt(store.Get(s.DB, keyLastSync), 10, 64); err == nil && t > 0 {
		st.LastSync = time.Unix(t, 0)
	}
	st.Registered = s.Panel() != nil
	if id, err := s.endpointID(); err == nil {
		st.EndpointID = id
	}
	s.seenMu.Lock()
	if s.seen.id == st.EndpointID {
		st.Tag, st.Missing = s.seen.tag, s.seen.missing
	}
	s.seenMu.Unlock()
	return st
}

func (s *Sync) see(v seen) {
	s.seenMu.Lock()
	s.seen = v
	s.seenMu.Unlock()
}

func (s *Sync) panelID() string {
	if s.PanelID == nil {
		return ""
	}
	return s.PanelID()
}

// endpointID is the endpoint NX Mesh made in this panel, 0 when it made
// none here.
func (s *Sync) endpointID() (uint, error) {
	raw, err := store.Lookup(s.DB, keyEndpointID)
	if err != nil || raw == "" {
		return 0, err
	}
	owner, err := store.Lookup(s.DB, keyEndpointPanel)
	if err != nil {
		return 0, err
	}
	if owner != s.panelID() {
		return 0, nil
	}
	n, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("the stored endpoint id %q: %w", raw, err)
	}
	return uint(n), nil
}

func (s *Sync) keepEndpoint(id uint) error {
	return errors.Join(
		store.Set(s.DB, keyEndpointID, strconv.FormatUint(uint64(id), 10)),
		store.Set(s.DB, keyEndpointPanel, s.panelID()),
	)
}

// ForgetPanel drops the registration and what NX Mesh knows of the
// panel's pool: the panel removed NX Mesh (its event, or the admin's
// button when the event never came), and the endpoint id means nothing to
// the next panel.
func (s *Sync) ForgetPanel() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.see(seen{})
	err := ForgetEndpoint(s.DB)
	if s.ForgetCredentials != nil {
		err = errors.Join(err, s.ForgetCredentials())
	}
	return err
}

// ForgetEndpoint drops the stored endpoint id, its panel and the last
// error, for a registration that is gone.
func ForgetEndpoint(gdb *gorm.DB) error {
	return errors.Join(
		store.Set(gdb, keyEndpointID, ""), store.Set(gdb, keyEndpointPanel, ""),
		store.Set(gdb, keyLastError, ""), store.Set(gdb, keyRefused, ""),
	)
}

// Kick asks Run for a sync now rather than at the next tick.
func (s *Sync) Kick() {
	select {
	case s.kicks() <- struct{}{}:
	default:
	}
}

func (s *Sync) kicks() chan struct{} {
	s.kickOnce.Do(func() { s.kick = make(chan struct{}, 1) })
	return s.kick
}

// Run syncs now, then every interval and at each Kick, until ctx ends.
func (s *Sync) Run(ctx context.Context, every time.Duration) {
	s.pruneFrom.Store(time.Now().Add(staleAfter).Unix())
	tick := time.NewTicker(every)
	defer tick.Stop()
	kick := s.kicks()
	for {
		if err := s.Once(ctx); err != nil && !errors.Is(err, ErrNotRegistered) {
			log.Printf("panel: %s", Truncate(err.Error(), 1000))
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-kick:
		}
	}
}

// ErrRefused is the panel refusing NX Mesh's token: NX Mesh is suspended
// there, or was removed while it could not be told. Only the admin knows
// which, so nothing is forgotten on it; the admin page offers to.
var ErrRefused = errors.New("the panel refuses NX Mesh's token: it is suspended there, or was removed from the panel; if it was removed, forget the panel on the overview to register again")

// Once corrects the endpoint (making it the first time) and removes the
// devices of nodes the panel no longer has.
func (s *Sync) Once(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.Panel()
	if p == nil {
		return ErrNotRegistered
	}
	return s.record(errors.Join(s.endpoint(ctx, p, false), s.prune(ctx, p)))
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
	return s.record(s.endpoint(ctx, p, true))
}

// record keeps a sync's outcome for the admin page, saying so plainly when
// the panel refused the token.
func (s *Sync) record(err error) error {
	if panel.IsStatus(err, http.StatusUnauthorized) {
		err = fmt.Errorf("%w (%w)", ErrRefused, err)
	}
	msg, refused := "", ""
	if err != nil {
		// An answer the panel's proxy sent as a whole HTML page is no
		// message: kept short for the database, the page and the log.
		msg = Truncate(err.Error(), 1000)
	}
	if errors.Is(err, ErrRefused) {
		refused = "1"
	}
	_ = store.Set(s.DB, keyLastError, msg)
	_ = store.Set(s.DB, keyRefused, refused)
	_ = store.Set(s.DB, keyLastSync, strconv.FormatInt(time.Now().Unix(), 10))
	return err
}

// endpoint makes the endpoint when NX Mesh never made one in this panel
// (or remake is asked), and otherwise sets its control URL and key where
// they drifted. Before making one it takes back one it made already: an
// earlier POST whose answer was lost, or an id the store lost.
func (s *Sync) endpoint(ctx context.Context, p Panel, remake bool) error {
	key, err := s.Mesh.Key()
	if err != nil {
		return err
	}
	id, err := s.endpointID()
	if err != nil {
		return fmt.Errorf("reading the endpoint's id: %w", err)
	}
	eps, err := s.endpoints(ctx, p)
	if err != nil {
		return err
	}
	if id != 0 {
		if ep := byID(eps, id); ep != nil && ep.Type == "tailscale" {
			s.see(seen{id: id, tag: ep.Tag, hostname: hasHostname(ep)})
			return s.correct(ctx, p, ep, key)
		}
	}
	// None by the stored id: take back one NX Mesh made already — a POST
	// whose answer was lost, a Recreate's among them — before deciding.
	if ep := s.ours(eps); ep != nil {
		if err := s.keepEndpoint(ep.ID); err != nil {
			return err
		}
		log.Printf("panel: took back endpoint %q (id %d)", ep.Tag, ep.ID)
		s.see(seen{id: ep.ID, tag: ep.Tag, hostname: hasHostname(ep)})
		return s.correct(ctx, p, ep, key)
	}
	if id != 0 && !remake {
		// Deleted in the panel, or made into another kind of endpoint:
		// the admin's choice, until they ask.
		s.see(seen{id: id, missing: true})
		return nil
	}
	cfg, _ := json.Marshal(map[string]any{"control_url": s.ControlURL, "auth_key": key})
	var made Endpoint
	body := Endpoint{Tag: freeTag(eps), Type: "tailscale", Config: cfg}
	// One key per endpoint made in this panel. The panel replays a retry
	// with the same body; one whose tag or key moved meanwhile it refuses
	// (409), and the next sync takes the endpoint back by ours instead.
	idem := "nx-mesh-endpoint-" + s.panelID() + "-" + strconv.FormatUint(uint64(id), 10)
	if err := p.Post(ctx, "/endpoints", body, idem, &made); err != nil {
		return fmt.Errorf("making the endpoint: %w", err)
	}
	if made.ID == 0 {
		return errors.New("making the endpoint: the panel answered no id")
	}
	log.Printf("panel: made endpoint %q (id %d)", made.Tag, made.ID)
	s.see(seen{id: made.ID, tag: made.Tag})
	return s.keepEndpoint(made.ID)
}

// ours is an endpoint NX Mesh made in this panel and no longer has the id
// of: a tailscale endpoint by its tag, pointing at this control URL. The
// lowest id wins.
func (s *Sync) ours(eps []Endpoint) *Endpoint {
	var best *Endpoint
	for i := range eps {
		e := &eps[i]
		if e.Type != "tailscale" || !ourTag(e.Tag) {
			continue
		}
		var cfg struct {
			ControlURL string `json:"control_url"`
		}
		if json.Unmarshal(e.Config, &cfg) != nil || strings.TrimRight(cfg.ControlURL, "/") != s.ControlURL {
			continue
		}
		if best == nil || e.ID < best.ID {
			best = e
		}
	}
	return best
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
	if cfg["control_url"] == s.ControlURL && cfg["auth_key"] == key {
		return nil
	}
	cfg["control_url"] = s.ControlURL
	cfg["auth_key"] = key
	raw, _ := json.Marshal(cfg)
	ep.Config = raw
	id := ep.ID
	ep.ID = 0
	if err := p.Put(ctx, "/endpoints/"+strconv.FormatUint(uint64(id), 10), ep, nil); err != nil {
		return fmt.Errorf("correcting the endpoint: %w", err)
	}
	log.Printf("panel: set endpoint %q's control URL and key", ep.Tag)
	return nil
}

// ourTag is a tag freeTag hands out.
func ourTag(tag string) bool {
	tag = strings.ToLower(tag)
	return tag == EndpointTag || strings.HasPrefix(tag, EndpointTag+"-")
}

// endpoints lists the panel's endpoints, every page of them.
func (s *Sync) endpoints(ctx context.Context, p Panel) ([]Endpoint, error) {
	eps, complete, err := list(ctx, p, "/endpoints", func(e Endpoint) uint { return e.ID })
	if err != nil {
		return nil, fmt.Errorf("reading the endpoints: %w", err)
	}
	if !complete {
		return nil, errors.New("reading the endpoints: the pool changed while it was read; it is read again at the next sync")
	}
	return eps, nil
}

// list reads every page of a list (the panel orders it by id), and
// whether what it read is the whole list. A row added or removed between
// two pages shifts the rest: each page after the first starts one row
// early, on the last row read, and a page that does not start there — or
// a total that moved — marks the read as partial.
func list[T any](ctx context.Context, p Panel, path string, id func(T) uint) ([]T, bool, error) {
	var all []T
	total := -1
	for {
		offset := len(all)
		overlap := offset > 0
		if overlap {
			offset--
		}
		var page struct {
			Items []T `json:"items"`
			Total int `json:"total"`
		}
		q := path + "?limit=" + strconv.Itoa(pageSize) + "&offset=" + strconv.Itoa(offset)
		if err := p.Get(ctx, q, &page); err != nil {
			return nil, false, err
		}
		if total >= 0 && page.Total != total {
			return all, false, nil
		}
		total = page.Total
		items := page.Items
		if overlap {
			if len(items) == 0 || id(items[0]) != id(all[len(all)-1]) {
				return all, false, nil
			}
			items = items[1:]
		}
		all = append(all, items...)
		if len(items) == 0 || len(all) >= total {
			return all, len(all) == total, nil
		}
	}
}

func byID(eps []Endpoint, id uint) *Endpoint {
	for i := range eps {
		if eps[i].ID == id {
			return &eps[i]
		}
	}
	return nil
}

// freeTag is EndpointTag, or EndpointTag-2, -3 … when the admin already
// has an endpoint by that name.
func freeTag(eps []Endpoint) string {
	taken := map[string]bool{}
	for _, e := range eps {
		taken[strings.ToLower(e.Tag)] = true
	}
	tag := EndpointTag
	for n := 2; taken[tag]; n++ {
		tag = EndpointTag + "-" + strconv.Itoa(n)
	}
	return tag
}

// prune removes from the tailnet the devices nothing will use again, once
// they have been offline for staleAfter:
//   - a tagged device whose name is no node's: the panel deleted the node;
//   - an older device by the name of a node that has a newer one: the node
//     logged in again as a new device, after a new key or with its cache
//     gone, and the old one would otherwise keep its name and address for
//     good.
func (s *Sync) prune(ctx context.Context, p Panel) error {
	if time.Now().Unix() < s.pruneFrom.Load() {
		return nil
	}
	// Devices are named after their nodes only when NX Mesh knows its
	// endpoint and the admin gave it no hostname of its own; otherwise a
	// name matches no node, and every quiet device would read as gone.
	s.seenMu.Lock()
	byNode := s.seen.id != 0 && !s.seen.missing && !s.seen.hostname
	s.seenMu.Unlock()
	if !byNode {
		return nil
	}
	type node struct {
		ID   uint   `json:"id"`
		Name string `json:"name"`
	}
	nodes, complete, err := list(ctx, p, "/nodes", func(n node) uint { return n.ID })
	if err != nil {
		return fmt.Errorf("reading the nodes: %w", err)
	}
	if !complete {
		// A node missing from what was read would read as deleted.
		return errors.New("reading the nodes: the list changed while it was read; devices are checked again at the next sync")
	}
	// Names as written: the panel's are unique as written, "Edge" and
	// "edge" two nodes, and Headscale keeps the hostname a node sent.
	names := map[string]bool{}
	for _, n := range nodes {
		names[n.Name] = true
	}
	devices := s.Mesh.Devices()
	newest := map[string]uint64{}
	for _, d := range devices {
		if tagged(d) && d.ID > newest[d.Name] {
			newest[d.Name] = d.ID
		}
	}
	var errs []error
	for _, d := range devices {
		if !tagged(d) || d.Online || time.Since(d.LastSeen) < staleAfter {
			continue
		}
		name := d.Name
		why := ""
		switch {
		case !names[name]:
			why = "the panel has no node by that name"
		case d.ID != newest[name]:
			why = "the node has a newer device"
		default:
			continue
		}
		if err := s.Mesh.DeleteDevice(d.ID); err != nil {
			errs = append(errs, err)
			continue
		}
		log.Printf("panel: removed device %q (%v): %s", d.Name, d.Addresses, why)
	}
	return errors.Join(errs...)
}

// hasHostname reports an endpoint whose config names a hostname.
func hasHostname(ep *Endpoint) bool {
	var cfg struct {
		Hostname string `json:"hostname"`
	}
	return json.Unmarshal(ep.Config, &cfg) == nil && strings.TrimSpace(cfg.Hostname) != ""
}

func tagged(d mesh.Device) bool { return slices.Contains(d.Tags, mesh.Tag) }

// Truncate cuts s to at most n bytes on a character boundary, marking the
// cut: an error text kept for a page or a log.
func Truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}
