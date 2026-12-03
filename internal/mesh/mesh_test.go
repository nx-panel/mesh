package mesh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/juanfont/headscale/hscontrol/state"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
	"tailscale.com/tsnet"
)

// open starts a Mesh behind an httptest server and returns it with the URL
// the nodes reach it at.
func open(t *testing.T, stun bool) (*Mesh, string) {
	t.Helper()
	srv := httptest.NewUnstartedServer(nil)
	url := "http://" + srv.Listener.Addr().String()
	opts := Options{Dir: t.TempDir(), ServerURL: url}
	if stun {
		l, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := l.LocalAddr().String()
		l.Close()
		opts.STUN, opts.STUNListen = addr, addr
	}
	m, err := Open(opts)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	srv.Config.Handler = m.Handler()
	srv.Start()
	t.Cleanup(func() {
		srv.CloseClientConnections()
		srv.Close()
		if err := m.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return m, url
}

// node starts one tailscale client logged in with the fleet key, as a node
// is with the panel's endpoint.
func node(t *testing.T, ctx context.Context, url, key, name string) *tsnet.Server {
	t.Helper()
	s := &tsnet.Server{
		Dir:        t.TempDir(),
		Hostname:   name,
		ControlURL: url,
		AuthKey:    key,
		Logf:       func(string, ...any) {},
	}
	t.Cleanup(func() { s.Close() })
	// Start, not Up: the node's sing-box endpoint starts the server and
	// does not wait for it. Up would wait for Running, which a node with no
	// relay reaches only once a peer has handshaken with it.
	if err := s.Start(); err != nil {
		t.Fatalf("%s: Start: %v", name, err)
	}
	lc, err := s.LocalClient()
	if err != nil {
		t.Fatal(err)
	}
	for {
		st, err := lc.Status(ctx)
		if err == nil && st.Self != nil && len(st.Self.TailscaleIPs) > 0 {
			return s
		}
		select {
		case <-ctx.Done():
			t.Fatalf("%s never got a tailnet address (state %v)", name, st)
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func status(t *testing.T, ctx context.Context, s *tsnet.Server) *ipnstate.Status {
	t.Helper()
	lc, err := s.LocalClient()
	if err != nil {
		t.Fatal(err)
	}
	st, err := lc.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// TestTwoNodesLinkDirectlyWithNoRelay: Headscale in this process,
// with no relay in its map (empty, or the STUN-only entry), registers two
// nodes by the fleet key, tags them, and they reach each other directly —
// a disco ping answers from an endpoint, never through a DERP region — and
// a TCP connection from one to the other's tailnet address carries bytes.
func TestTwoNodesLinkDirectlyWithNoRelay(t *testing.T) {
	for _, stun := range []bool{false, true} {
		t.Run(fmt.Sprintf("stun=%v", stun), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
			defer cancel()
			m, url := open(t, stun)
			key, err := m.Key()
			if err != nil {
				t.Fatal(err)
			}
			if again, _ := m.Key(); again != key {
				t.Fatal("Key made a second key; it must hand back the one it keeps")
			}
			a := node(t, ctx, url, key, "node-a")
			b := node(t, ctx, url, key, "node-b")

			devices := m.Devices()
			if len(devices) != 2 {
				t.Fatalf("devices: %+v", devices)
			}
			for _, d := range devices {
				if len(d.Tags) != 1 || d.Tags[0] != Tag {
					t.Fatalf("%s carries tags %v, want [%s]", d.Name, d.Tags, Tag)
				}
				if len(d.Addresses) == 0 {
					t.Fatalf("%s has no tailnet address", d.Name)
				}
			}

			bst := status(t, ctx, b)
			if len(bst.Self.TailscaleIPs) == 0 {
				t.Fatal("node-b has no tailnet address")
			}
			bip := bst.Self.TailscaleIPs[0]

			lcA, _ := a.LocalClient()
			var pong *ipnstate.PingResult
			// A disco ping waits for its pong: each try gets its own few
			// seconds, since the first may go out before the peer's
			// endpoints have reached this node.
			for range 20 {
				try, stop := context.WithTimeout(ctx, 5*time.Second)
				pong, err = lcA.Ping(try, bip, tailcfg.PingDisco)
				stop()
				if err == nil && pong.Err == "" && pong.Endpoint != "" {
					break
				}
				time.Sleep(time.Second)
			}
			if err != nil {
				t.Fatalf("ping: %v", err)
			}
			if pong.Err != "" || pong.Endpoint == "" || pong.DERPRegionID != 0 {
				t.Fatalf("ping went %+v, want a direct endpoint and no DERP region", pong)
			}

			ln, err := b.Listen("tcp", ":8080")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			go func() {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				defer c.Close()
				_, _ = io.Copy(c, c)
			}()
			// The dialer itself, as the node's sing-box endpoint dials: not
			// tsnet's Dial, which waits for Running first.
			c, err := a.Sys().Dialer.Get().UserDial(ctx, "tcp", net.JoinHostPort(bip.String(), "8080"))
			if err != nil {
				t.Fatalf("dial node-b: %v", err)
			}
			defer c.Close()
			if _, err := c.Write([]byte("over the tailnet")); err != nil {
				t.Fatal(err)
			}
			buf := make([]byte, 16)
			_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
			if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "over the tailnet" {
				t.Fatalf("echo: %q, %v", buf, err)
			}

			// A deleted device leaves the tailnet.
			for _, d := range m.Devices() {
				if strings.EqualFold(d.Name, "node-a") {
					if err := m.DeleteDevice(d.ID); err != nil {
						t.Fatalf("DeleteDevice: %v", err)
					}
				}
			}
			if got := m.Devices(); len(got) != 1 || !strings.EqualFold(got[0].Name, "node-b") {
				t.Fatalf("after delete: %+v", got)
			}
		})
	}
}

// TestNewKeyExpiresTheOldOne: a new key is a different key, and the old
// one no longer registers a node.
func TestNewKeyExpiresTheOldOne(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	m, url := open(t, false)
	old, err := m.Key()
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := m.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	if fresh == old {
		t.Fatal("NewKey handed back the old key")
	}
	if got, _ := m.Key(); got != fresh {
		t.Fatal("Key does not hand back the new key")
	}
	s := &tsnet.Server{Dir: t.TempDir(), Hostname: "late", ControlURL: url, AuthKey: old, Logf: func(string, ...any) {}}
	defer s.Close()
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	lc, _ := s.LocalClient()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if st, err := lc.Status(ctx); err == nil && st.Self != nil && len(st.Self.TailscaleIPs) > 0 {
			t.Fatal("the expired key registered a node")
		}
		time.Sleep(200 * time.Millisecond)
	}
	if n := len(m.Devices()); n != 0 {
		t.Fatalf("%d devices registered with the expired key", n)
	}
}

// TestALostKeyFileLeavesNoKeyValid: with mesh.json gone, the next key is a
// new one, and the key before it, which nothing records any more, is
// expired rather than left valid for good.
func TestALostKeyFileLeavesNoKeyValid(t *testing.T) {
	m, _ := open(t, false)
	if _, err := m.Key(); err != nil {
		t.Fatal(err)
	}
	before, err := m.readKey()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(m.keyPath()); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Key(); err != nil {
		t.Fatal(err)
	}
	if !expired(t, m, before.ID) {
		t.Fatal("the key the lost file held is still valid")
	}
}

// TestAKeyHeadscaleNoLongerHoldsIsReplaced: a key file whose key the
// database does not take (lost, reset, another backup) would have every
// node refused; Key makes a new one instead.
func TestAKeyHeadscaleNoLongerHoldsIsReplaced(t *testing.T) {
	m, _ := open(t, false)
	old, err := m.Key()
	if err != nil {
		t.Fatal(err)
	}
	k, _ := m.readKey()
	if err := m.hs.GetState().ExpirePreAuthKey(k.ID); err != nil {
		t.Fatal(err)
	}
	got, err := m.Key()
	if err != nil || got == old || got == "" {
		t.Fatalf("Key after its key was expired: %q, %v", got, err)
	}
	if again, _ := m.Key(); again != got {
		t.Fatal("the new key is not kept")
	}
}

// TestAKeyFromAnotherInstallIsReplaced: a key file whose id Headscale
// holds for a different key (a database from another install) is not
// taken for the fleet key.
func TestAKeyFromAnotherInstallIsReplaced(t *testing.T) {
	m, _ := open(t, false)
	if _, err := m.Key(); err != nil {
		t.Fatal(err)
	}
	k, _ := m.readKey()
	other := keyFile{ID: k.ID, Key: "hskey-auth-abcdefghijkl-" + strings.Repeat("0", 64), Created: k.Created}
	raw, _ := json.Marshal(other)
	if err := os.WriteFile(m.keyPath(), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := m.Key()
	if err != nil || got == other.Key {
		t.Fatalf("Key with another install's key file: %q, %v", got, err)
	}
}

// TestNewKeyMendsABrokenKeyFile: a key file that cannot be read stops Key,
// and "new key" is the way out of it.
func TestNewKeyMendsABrokenKeyFile(t *testing.T) {
	m, _ := open(t, false)
	if _, err := m.Key(); err != nil {
		t.Fatal(err)
	}
	before, _ := m.readKey()
	if err := os.WriteFile(m.keyPath(), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Key(); err == nil {
		t.Fatal("an empty key file read as a key")
	}
	k, err := m.NewKey()
	if err != nil {
		t.Fatalf("NewKey over a broken file: %v", err)
	}
	if got, err := m.Key(); err != nil || got != k {
		t.Fatalf("Key after NewKey: %q, %v", got, err)
	}
	if !expired(t, m, before.ID) {
		t.Fatal("the key before the broken file is still valid")
	}
}

func expired(t *testing.T, m *Mesh, id uint64) bool {
	t.Helper()
	keys, err := m.hs.GetState().ListPreAuthKeys()
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range keys {
		if k.ID == id {
			return k.Expiration != nil && !k.Expiration.After(time.Now())
		}
	}
	t.Fatalf("no key %d", id)
	return false
}

// TestAnEmptyPolicyIsRefused: Headscale reads an empty policy as none, and
// the next start would put the default back behind the admin's back.
func TestAnEmptyPolicyIsRefused(t *testing.T) {
	m, _ := open(t, false)
	if err := m.SetPolicy("  \n"); !errors.Is(err, ErrEmptyPolicy) {
		t.Fatalf("an empty policy: %v", err)
	}
}

// TestAPolicyRefusedAfterItWasAppliedIsUndone: Headscale applies a
// policy before its SSH rules can be checked; one refused there is taken
// back, in force as in the database.
func TestAPolicyRefusedAfterItWasAppliedIsUndone(t *testing.T) {
	m, _ := open(t, false)
	before, err := m.Policy()
	if err != nil {
		t.Fatal(err)
	}
	refuse := checkSSH
	checkSSH = func(*state.State) error { return errors.New("refused for the test") }
	defer func() { checkSSH = refuse }()
	other := strings.Replace(DefaultPolicy, `"action": "accept"`, `"action": "accept",
      "proto": "tcp"`, 1)
	if err := m.SetPolicy(other); err == nil || !strings.Contains(err.Error(), "SSH") {
		t.Fatalf("a policy whose SSH rules are refused: %v", err)
	}
	if after, _ := m.Policy(); after != before {
		t.Fatal("the stored policy changed")
	}
	// In force: applying the one before again changes nothing.
	if changed, err := m.hs.GetState().SetPolicy([]byte(before)); err != nil || changed {
		t.Fatalf("the refused policy stayed in force: changed %v, %v", changed, err)
	}
}

// TestPolicyRefusedChangesNothing: a policy Headscale cannot read is
// refused and the one in force stays.
func TestPolicyRefusedChangesNothing(t *testing.T) {
	m, _ := open(t, false)
	before, err := m.Policy()
	if err != nil || !strings.Contains(before, Tag) {
		t.Fatalf("default policy: %q, %v", before, err)
	}
	if err := m.SetPolicy(`{"acls": [{"action": "accept", "src": ["nobody@"], "dst": ["*:*"]}]`); err == nil {
		t.Fatal("a broken policy was taken")
	}
	after, _ := m.Policy()
	if after != before {
		t.Fatalf("the policy changed: %q", after)
	}
}

// TestOpenCloseTwiceLeavesNothingBehind: Headscale runs inside NX Mesh, so
// stopping it must release what it started — the database, the STUN
// socket, its goroutines — and starting it again on the same directory
// must find the same key and policy.
func TestOpenCloseTwiceLeavesNothingBehind(t *testing.T) {
	dir := t.TempDir()
	l, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	stun := l.LocalAddr().String()
	l.Close()
	opts := Options{Dir: dir, ServerURL: "http://127.0.0.1:1", STUN: stun, STUNListen: stun}
	before := runtime.NumGoroutine()
	var key string
	for i := range 2 {
		m, err := Open(opts)
		if err != nil {
			t.Fatalf("open %d: %v", i, err)
		}
		k, err := m.Key()
		if err != nil {
			t.Fatal(err)
		}
		if i == 1 && k != key {
			t.Fatal("the second start made a new key; the first one's is the fleet's")
		}
		key = k
		if err := m.Close(); err != nil {
			t.Fatalf("close %d: %v", i, err)
		}
		// The STUN port is free again.
		c, err := net.ListenPacket("udp", stun)
		if err != nil {
			t.Fatalf("after close %d the STUN port is still held: %v", i, err)
		}
		c.Close()
	}
	// Goroutines wind down asynchronously; give them a moment, then allow
	// a few for the runtime and the test's own.
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > before+3 && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > before+3 {
		buf := make([]byte, 1<<16)
		t.Fatalf("%d goroutines before, %d after two starts and stops:\n%s", before, n, buf[:runtime.Stack(buf, true)])
	}
}

// TestABrokenKeyFileDoesNotStopTheStart: a key file that cannot be read
// when NX Mesh starts leaves it running, so the admin page's "new key" —
// the way out of one — can be reached.
func TestABrokenKeyFileDoesNotStopTheStart(t *testing.T) {
	dir := t.TempDir()
	opts := Options{Dir: dir, ServerURL: "http://127.0.0.1:1"}
	m, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "mesh.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err = Open(opts)
	if err != nil {
		t.Fatalf("a broken key file stopped the start: %v", err)
	}
	defer m.Close()
	if _, err := m.Key(); err == nil {
		t.Fatal("a broken key file read as a key")
	}
	if _, err := m.NewKey(); err != nil {
		t.Fatalf("NewKey over the broken file: %v", err)
	}
	if k := m.PeekKey(); k == "" {
		t.Fatal("no key after NewKey")
	}
}
