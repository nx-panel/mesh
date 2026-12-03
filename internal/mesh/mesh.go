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
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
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

	"github.com/juanfont/headscale/hscontrol/state"
	"github.com/juanfont/headscale/hscontrol/types"
	"github.com/rs/zerolog"
	"github.com/spf13/viper"
	"tailscale.com/net/stunserver"
	"tailscale.com/tailcfg"

	"github.com/nx-panel/mesh/internal/controlurl"
	"github.com/nx-panel/mesh/internal/hscontrol"
)

// Tag is the tag every node the fleet key registers carries.
const Tag = "tag:nx-node"

// DefaultPolicy lets the fleet's nodes reach each other on every port and
// puts nothing else on the tailnet.
const DefaultPolicy = `{
  "tagOwners": {
    "` + Tag + `": []
  },
  "acls": [
    {
      "action": "accept",
      "src": ["` + Tag + `"],
      "dst": ["` + Tag + `:*"]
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
	// policyMu keeps two policy changes from undoing each other.
	policyMu sync.Mutex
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
	if err := controlurl.Check(opts.ServerURL); err != nil {
		return nil, fmt.Errorf("mesh: %w", err)
	}
	if err := os.MkdirAll(opts.Dir, 0o700); err != nil {
		return nil, fmt.Errorf("mesh: the data directory: %w", err)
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
	// The fleet key from the start, checked against the database, so a
	// page that only shows it (PeekKey) has one to show. A key file that
	// cannot be read does not stop the start: the admin page's "new key"
	// is the way out of one, and it needs NX Mesh running.
	if _, err := m.Key(); err != nil {
		log.Printf("mesh: the fleet key: %v; make a new key on the admin's overview", err)
	}
	return m, nil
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
		return nil, fmt.Errorf("mesh: the configuration: %w", err)
	}
	defer os.RemoveAll(empty)
	if err := types.LoadConfig(empty, false); err != nil {
		return nil, fmt.Errorf("mesh: Headscale's defaults: %w", err)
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
	// Headscale's own ranges, set rather than left to the loader so a
	// change of its default never moves a tailnet that already has nodes.
	set["prefixes.v4"] = "100.64.0.0/10"
	set["prefixes.v6"] = "fd7a:115c:a1e0::/48"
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
// tag the fleet key carries exists before the first node registers. Any
// other error reading it stops the start: writing the default over a
// policy that could not be read would replace the admin's.
func (m *Mesh) ensurePolicy() error {
	p, err := m.hs.GetState().GetPolicy()
	switch {
	case errors.Is(err, types.ErrPolicyNotFound):
	case err != nil:
		return fmt.Errorf("mesh: reading the policy: %w", err)
	case p != nil && strings.TrimSpace(p.Data) != "":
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

// checkSSH asks Headscale for the SSH rules the policy gives a node, which
// it can only check once applied. A variable so a test can make it refuse.
var checkSSH = func(st *state.State) error {
	if nodes := st.ListNodes(); nodes.Len() > 0 {
		_, err := st.SSHPolicy(nodes.At(0))
		return err
	}
	return nil
}

// ErrEmptyPolicy is a policy with nothing in it: Headscale would read it as
// no policy at all, and the next start would put the default back.
var ErrEmptyPolicy = errors.New("the policy is empty")

// SetPolicy checks a policy, applies it and stores it, the way Headscale's
// own API does; a policy Headscale refuses changes nothing. Headscale
// applies a policy before its SSH rules can be checked against a node, so
// one refused there, or one the database does not take, is undone by
// applying the one before it again.
func (m *Mesh) SetPolicy(policy string) error {
	if strings.TrimSpace(policy) == "" {
		return ErrEmptyPolicy
	}
	m.policyMu.Lock()
	defer m.policyMu.Unlock()
	st := m.hs.GetState()
	prev := ""
	if p, err := st.GetPolicy(); err == nil && p != nil {
		prev = p.Data
	} else if err != nil && !errors.Is(err, types.ErrPolicyNotFound) {
		return fmt.Errorf("reading the policy in force: %w", err)
	}
	if _, err := st.SetPolicy([]byte(policy)); err != nil {
		return fmt.Errorf("the policy: %w", err)
	}
	undo := func(cause error) error {
		if _, err := st.SetPolicy([]byte(prev)); err != nil {
			return errors.Join(cause, fmt.Errorf("putting the policy before it back: %w", err))
		}
		return cause
	}
	if err := checkSSH(st); err != nil {
		return undo(fmt.Errorf("the policy's SSH rules: %w", err))
	}
	if _, err := st.SetPolicyInDB(policy); err != nil {
		return undo(fmt.Errorf("storing the policy: %w", err))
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
	k, err := m.readKey()
	switch {
	case err == nil:
		valid, err := m.valid(k)
		if err != nil {
			return "", err
		}
		if valid {
			// A key made when the file was lost may have left the one
			// before it valid when expiring it failed: tried again here,
			// on every call, until it is done.
			if err := m.expireOthers(k.ID); err != nil {
				log.Printf("mesh: %v", err)
			}
			return k.Key, nil
		}
		// Headscale's database no longer holds it — lost, reset, or from
		// another backup than the key file — and every node would be
		// refused with it: a new one, which the next sync hands the panel.
	case !errors.Is(err, os.ErrNotExist):
		return "", err
	}
	// No key file, or one Headscale no longer takes: the first start, or a
	// file that was lost. A key made before it would still be valid, and
	// nothing would ever expire it.
	k, err = m.newKey()
	if err != nil {
		return "", err
	}
	if err := m.expireOthers(k.ID); err != nil {
		return k.Key, err
	}
	return k.Key, nil
}

// valid reports whether Headscale holds this key, unexpired: by its id,
// and by the prefix the key's text carries, so a database from another
// install whose key happens to have the same id does not pass. A failure
// to read is an error, never "not valid": that would replace a good key.
func (m *Mesh) valid(k keyFile) (bool, error) {
	keys, err := m.hs.GetState().ListPreAuthKeys()
	if err != nil {
		return false, fmt.Errorf("the fleet key: %w", err)
	}
	for _, held := range keys {
		if held.ID != k.ID {
			continue
		}
		if held.Prefix != "" && !strings.HasPrefix(k.Key, keyPrefix+held.Prefix+"-") {
			return false, nil
		}
		return held.Expiration == nil || held.Expiration.After(time.Now()), nil
	}
	return false, nil
}

// keyPrefix begins every pre-auth key Headscale makes; the key's own
// prefix, which Headscale keeps beside the key's hash, follows it.
const keyPrefix = "hskey-auth-"

// PeekKey is the fleet key as the key file holds it, "" when there is
// none: for a page to show, which must not make or replace one.
func (m *Mesh) PeekKey() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	k, err := m.readKey()
	if err != nil {
		return ""
	}
	return k.Key
}

// NewKey makes a new fleet key and expires every other one. Every node
// that logs in with the new key is a new device with a new address; the
// devices already registered keep working until they are removed. A key
// file that cannot be read is replaced too: this is the way out of one.
func (m *Mesh) NewKey() (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k, err := m.newKey()
	if err != nil {
		return "", err
	}
	if err := m.expireOthers(k.ID); err != nil {
		return k.Key, err
	}
	return k.Key, nil
}

// expireOthers expires every unexpired fleet key but keep. The fleet has
// one key; any other is one a lost or replaced key file left behind.
func (m *Mesh) expireOthers(keep uint64) error {
	st := m.hs.GetState()
	keys, err := st.ListPreAuthKeys()
	if err != nil {
		return fmt.Errorf("the new key is in place, but the old ones could not be listed: %w", err)
	}
	var errs []error
	for _, k := range keys {
		if k.ID == keep || !slices.Contains(k.Tags, Tag) || (k.Expiration != nil && !k.Expiration.After(time.Now())) {
			continue
		}
		if err := st.ExpirePreAuthKey(k.ID); err != nil {
			errs = append(errs, err)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("the new key is in place, but an old one could not be expired: %w", err)
	}
	return nil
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
	if err := writeFileSynced(m.keyPath(), raw); err != nil {
		// A key nothing records could never be expired: expire it now.
		if xerr := m.hs.GetState().ExpirePreAuthKey(made.ID); xerr != nil {
			err = errors.Join(err, fmt.Errorf("expiring the key that was not kept: %w", xerr))
		}
		return keyFile{}, fmt.Errorf("keeping the fleet key: %w", err)
	}
	return k, nil
}

// writeFileSynced replaces path with data through a synced temporary file,
// so a power loss leaves the old file or the new one, never an empty one.
func writeFileSynced(path string, data []byte) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if serr := f.Sync(); err == nil {
		err = serr
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if d, err := os.Open(filepath.Dir(path)); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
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
		return cmp.Compare(a.ID, b.ID)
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
