// Package mesh is Headscale run inside NX Mesh: the control server the
// panel's tailscale endpoint points its nodes at, with no relay of any kind
// and, when asked, a STUN responder of its own so a node behind 1:1 NAT
// learns its public address.
//
// Everything Headscale keeps lives in the data directory: its SQLite
// database, its Noise key, and mesh.json, the fleet's pre-auth key (which
// Headscale keeps only as a hash, so it cannot be read back from it).
package mesh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/juanfont/headscale/hscontrol/types"
	"github.com/rs/zerolog"
	"github.com/spf13/viper"
	"tailscale.com/net/stunserver"
	"tailscale.com/tailcfg"

	"github.com/nx-panel/mesh/internal/hscontrol"
)

// Tag is the tag every node the fleet key registers carries.
const Tag = "tag:nx-node"

// DefaultPolicy lets the fleet's nodes reach each other on every port and
// puts nothing else on the tailnet.
const DefaultPolicy = `{
  "tagOwners": {
    "tag:nx-node": []
  },
  "acls": [
    {
      "action": "accept",
      "src": ["tag:nx-node"],
      "dst": ["tag:nx-node:*"]
    }
  ]
}
`

// stunRegion is the region id of the STUN-only entry: outside the ids
// Tailscale's own map uses, so a log line that names it is ours.
const stunRegion = 901

// Options is how one Mesh runs.
type Options struct {
	// Dir is the data directory.
	Dir string
	// ServerURL is the address the nodes reach this program at: the
	// control URL the panel's endpoint carries.
	ServerURL string
	// STUN is the public host:port of the STUN responder, empty for none.
	// STUNListen is where it listens, ":<port>" when empty.
	STUN       string
	STUNListen string
	// PrefixV4 and PrefixV6 are the tailnet's ranges; zero values are
	// Headscale's defaults, 100.64.0.0/10 and fd7a:115c:a1e0::/48.
	PrefixV4, PrefixV6 netip.Prefix
	// TrustedProxies are the reverse proxies whose X-Forwarded-For
	// Headscale reads a client's address from.
	TrustedProxies []netip.Prefix
	// LogLevel is Headscale's (zerolog's) level; "" is "warn".
	LogLevel string
}

// Mesh is one running Headscale.
type Mesh struct {
	opts Options
	hs   *hscontrol.Headscale
	stun *stunserver.STUNServer
	stop context.CancelFunc
	wg   sync.WaitGroup
	mu   sync.Mutex // the fleet key and its file
}

// configMu: Headscale reads its configuration through viper's global
// instance, so two Meshes in one process (tests) take turns building one.
var configMu sync.Mutex

// Open builds Headscale's configuration, opens its database and starts it,
// and the STUN responder when one is asked for. The handler is not served
// until the caller mounts it.
func Open(opts Options) (*Mesh, error) {
	if opts.Dir == "" {
		return nil, errors.New("mesh: no data directory")
	}
	if err := checkServerURL(opts.ServerURL); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(opts.Dir, 0o700); err != nil {
		return nil, err
	}
	cfg, err := config(opts)
	if err != nil {
		return nil, err
	}
	hs, err := hscontrol.NewHeadscale(cfg)
	if err != nil {
		return nil, fmt.Errorf("mesh: %w", err)
	}
	m := &Mesh{opts: opts, hs: hs}
	derpMap := &tailcfg.DERPMap{OmitDefaultRegions: true, Regions: map[tailcfg.DERPRegionID]*tailcfg.DERPRegion{}}
	if opts.STUN != "" {
		region, err := stunOnly(opts.STUN)
		if err != nil {
			_ = hs.Stop()
			return nil, err
		}
		derpMap.Regions[region.RegionID] = region
	}
	if err := hs.Start(derpMap); err != nil {
		_ = hs.Stop()
		return nil, fmt.Errorf("mesh: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.stop = cancel
	if opts.STUN != "" {
		listen := opts.STUNListen
		if listen == "" {
			_, port, _ := net.SplitHostPort(opts.STUN)
			listen = ":" + port
		}
		m.stun = stunserver.New(ctx)
		if err := m.stun.Listen(listen); err != nil {
			m.Close()
			return nil, fmt.Errorf("mesh: STUN on %s: %w", listen, err)
		}
		m.wg.Go(func() { _ = m.stun.Serve() })
	}
	if err := m.ensurePolicy(); err != nil {
		m.Close()
		return nil, err
	}
	return m, nil
}

// checkServerURL takes an absolute http(s) URL with no path: the nodes ask
// for /key and /ts2021 at its root.
func checkServerURL(raw string) error {
	if raw == "" {
		return errors.New("mesh: no public address")
	}
	if !strings.HasPrefix(raw, "https://") && !strings.HasPrefix(raw, "http://") {
		return fmt.Errorf("mesh: the public address %q is not an http(s) URL", raw)
	}
	rest := raw[strings.Index(raw, "://")+3:]
	if i := strings.IndexAny(rest, "/?#"); i >= 0 && strings.Trim(rest[i:], "/") != "" {
		return fmt.Errorf("mesh: the public address %q has a path; the nodes reach Headscale at the root", raw)
	}
	return nil
}

// config is Headscale's own configuration, built through its own loader so
// every default is upstream's.
func config(opts Options) (*types.Config, error) {
	configMu.Lock()
	defer configMu.Unlock()
	viper.Reset()
	// No file: an empty directory, so the loader finds none and keeps its
	// defaults; what NX Mesh needs is set on top of them.
	empty, err := os.MkdirTemp("", "nx-mesh-config")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(empty)
	if err := types.LoadConfig(empty, false); err != nil {
		return nil, err
	}
	level := opts.LogLevel
	if level == "" {
		level = "warn"
	}
	set := map[string]any{
		"server_url":                      strings.TrimRight(opts.ServerURL, "/"),
		"listen_addr":                     "127.0.0.1:0",
		"metrics_listen_addr":             "",
		"noise.private_key_path":          filepath.Join(opts.Dir, "noise_private.key"),
		"prefixes.allocation":             "sequential",
		"database.type":                   types.DatabaseSqlite,
		"database.sqlite.path":            filepath.Join(opts.Dir, "headscale.db"),
		"database.sqlite.write_ahead_log": true,
		"policy.mode":                     types.PolicyModeDB,
		"dns.magic_dns":                   false,
		"dns.override_local_dns":          false,
		"dns.base_domain":                 "",
		"derp.server.enabled":             false,
		"derp.urls":                       []string{},
		"derp.paths":                      []string{},
		"derp.auto_update_enabled":        false,
		"taildrop.enabled":                false,
		"logtail.enabled":                 false,
		"node.expiry":                     "0",
		"log.level":                       level,
		"disable_check_updates":           true,
	}
	v4, v6 := opts.PrefixV4, opts.PrefixV6
	if !v4.IsValid() {
		v4 = netip.MustParsePrefix("100.64.0.0/10")
	}
	if !v6.IsValid() {
		v6 = netip.MustParsePrefix("fd7a:115c:a1e0::/48")
	}
	set["prefixes.v4"] = v4.String()
	set["prefixes.v6"] = v6.String()
	if len(opts.TrustedProxies) > 0 {
		list := make([]string, 0, len(opts.TrustedProxies))
		for _, p := range opts.TrustedProxies {
			list = append(list, p.String())
		}
		set["trusted_proxies"] = list
	}
	for k, v := range set {
		viper.Set(k, v)
	}
	cfg, err := types.LoadServerConfig()
	if err != nil {
		return nil, fmt.Errorf("mesh: the configuration: %w", err)
	}
	if l, err := zerolog.ParseLevel(level); err == nil {
		zerolog.SetGlobalLevel(l)
	}
	return cfg, nil
}

// stunOnly is the DERP map's one entry: a STUN server and nothing else, so
// a node learns its public address and never relays through it.
func stunOnly(hostport string) (*tailcfg.DERPRegion, error) {
	host, port, err := net.SplitHostPort(hostport)
	if err != nil {
		return nil, fmt.Errorf("mesh: the STUN address %q: %w", hostport, err)
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return nil, fmt.Errorf("mesh: the STUN port %q", port)
	}
	node := &tailcfg.DERPNode{
		Name:     "nx-stun",
		RegionID: stunRegion,
		HostName: host,
		STUNOnly: true,
		STUNPort: n,
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip.Is4() {
			node.IPv4 = ip.String()
		} else {
			node.IPv6 = ip.String()
		}
	}
	return &tailcfg.DERPRegion{
		RegionID:   stunRegion,
		RegionCode: "nx-stun",
		RegionName: "NX Mesh STUN",
		Nodes:      []*tailcfg.DERPNode{node},
	}, nil
}

// Handler serves the control protocol.
func (m *Mesh) Handler() http.Handler { return m.hs.Handler() }

// Close stops the STUN responder and Headscale and closes its database.
func (m *Mesh) Close() error {
	if m.stop != nil {
		m.stop()
	}
	m.wg.Wait()
	return m.hs.Stop()
}

// ensurePolicy writes the default policy when none is stored yet, so the
// tag the fleet key carries exists before the first node registers.
func (m *Mesh) ensurePolicy() error {
	st := m.hs.GetState()
	if p, err := st.GetPolicy(); err == nil && p != nil && strings.TrimSpace(p.Data) != "" {
		return nil
	}
	return m.SetPolicy(DefaultPolicy)
}

// Policy is the policy in force.
func (m *Mesh) Policy() (string, error) {
	p, err := m.hs.GetState().GetPolicy()
	if err != nil {
		return "", err
	}
	return p.Data, nil
}

// SetPolicy checks a policy, applies it and stores it, the way Headscale's
// own API does; a policy Headscale refuses changes nothing.
func (m *Mesh) SetPolicy(policy string) error {
	st := m.hs.GetState()
	if _, err := st.SetPolicy([]byte(policy)); err != nil {
		return fmt.Errorf("the policy: %w", err)
	}
	if nodes := st.ListNodes(); nodes.Len() > 0 {
		if _, err := st.SSHPolicy(nodes.At(0)); err != nil {
			return fmt.Errorf("the policy's SSH rules: %w", err)
		}
	}
	if _, err := st.SetPolicyInDB(policy); err != nil {
		return err
	}
	cs, err := st.ReloadPolicy()
	if err != nil {
		return fmt.Errorf("reloading the policy: %w", err)
	}
	m.hs.Change(cs...)
	return nil
}

// keyFile is the fleet key as NX Mesh keeps it.
type keyFile struct {
	ID      uint64    `json:"id"`
	Key     string    `json:"key"`
	Created time.Time `json:"created"`
}

func (m *Mesh) keyPath() string { return filepath.Join(m.opts.Dir, "mesh.json") }

// Key is the fleet's reusable, tagged pre-auth key, made the first time it
// is asked for. It never expires and is never replaced on its own: a new
// key makes every node a new device with a new address (NewKey).
func (m *Mesh) Key() (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if k, err := m.readKey(); err == nil {
		return k.Key, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	k, err := m.newKey()
	if err != nil {
		return "", err
	}
	return k.Key, nil
}

// NewKey makes a new fleet key and expires the old one. Every node that
// logs in with the new key is a new device with a new address; the
// devices already registered keep working until they are removed.
func (m *Mesh) NewKey() (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	old, err := m.readKey()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	k, err := m.newKey()
	if err != nil {
		return "", err
	}
	if old.ID != 0 {
		if err := m.hs.GetState().ExpirePreAuthKey(old.ID); err != nil {
			return k.Key, fmt.Errorf("the new key is in place, but the old one could not be expired: %w", err)
		}
	}
	return k.Key, nil
}

func (m *Mesh) readKey() (keyFile, error) {
	var k keyFile
	raw, err := os.ReadFile(m.keyPath())
	if err != nil {
		return k, err
	}
	if err := json.Unmarshal(raw, &k); err != nil {
		return k, fmt.Errorf("%s: %w", m.keyPath(), err)
	}
	if k.Key == "" {
		return k, fmt.Errorf("%s holds no key", m.keyPath())
	}
	return k, nil
}

func (m *Mesh) newKey() (keyFile, error) {
	made, err := m.hs.GetState().CreatePreAuthKey(nil, true, false, nil, []string{Tag})
	if err != nil {
		return keyFile{}, fmt.Errorf("the fleet key: %w", err)
	}
	k := keyFile{ID: made.ID, Key: made.Key, Created: time.Now().UTC()}
	raw, _ := json.MarshalIndent(k, "", "  ")
	tmp := m.keyPath() + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return keyFile{}, err
	}
	if err := os.Rename(tmp, m.keyPath()); err != nil {
		return keyFile{}, err
	}
	return k, nil
}

// Device is one registered node as the admin page shows it.
type Device struct {
	ID        uint64
	Name      string // the hostname the node gave: the panel's node name
	Addresses []string
	Endpoints []string
	Tags      []string
	Online    bool
	LastSeen  time.Time
}

// Devices lists every registered device by name.
func (m *Mesh) Devices() []Device {
	nodes := m.hs.GetState().ListNodes()
	out := make([]Device, 0, nodes.Len())
	for _, n := range nodes.All() {
		d := Device{ID: uint64(n.ID()), Name: n.Hostname()}
		for _, ip := range n.IPs() {
			d.Addresses = append(d.Addresses, ip.String())
		}
		for _, ep := range n.Endpoints().All() {
			d.Endpoints = append(d.Endpoints, ep.String())
		}
		d.Tags = n.Tags().AsSlice()
		if on, ok := n.IsOnline().GetOk(); ok {
			d.Online = on
		}
		if seen, ok := n.LastSeen().GetOk(); ok {
			d.LastSeen = seen
		}
		out = append(out, d)
	}
	slices.SortFunc(out, func(a, b Device) int {
		if c := strings.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return int(a.ID) - int(b.ID)
	})
	return out
}

// DeleteDevice removes one device: it leaves the tailnet, and its address
// is free again.
func (m *Mesh) DeleteDevice(id uint64) error {
	st := m.hs.GetState()
	node, ok := st.GetNodeByID(types.NodeID(id))
	if !ok {
		return nil
	}
	changes, err := st.DeleteNode(node)
	m.hs.Change(changes...)
	return err
}

// DeleteByName removes every device whose hostname is name — a node the
// panel deleted, and the earlier devices it left behind if it ever logged
// in again. It answers how many went.
func (m *Mesh) DeleteByName(name string) (int, error) {
	if name == "" {
		return 0, nil
	}
	gone := 0
	var errs []error
	for _, d := range m.Devices() {
		if !strings.EqualFold(d.Name, name) {
			continue
		}
		if err := m.DeleteDevice(d.ID); err != nil {
			errs = append(errs, err)
			continue
		}
		gone++
	}
	return gone, errors.Join(errs...)
}
