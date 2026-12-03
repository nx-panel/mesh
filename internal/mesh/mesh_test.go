package mesh

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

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

			// A node the panel deleted leaves the tailnet by its name.
			if n, err := m.DeleteByName("node-a"); err != nil || n != 1 {
				t.Fatalf("DeleteByName: %d, %v", n, err)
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

func TestServerURLMustBeARoot(t *testing.T) {
	for _, bad := range []string{"", "mesh.example", "https://mesh.example/admin", "ftp://x"} {
		if err := checkServerURL(bad); err == nil {
			t.Errorf("%q taken", bad)
		}
	}
	for _, good := range []string{"https://mesh.example", "https://mesh.example/", "http://10.0.0.1:8443"} {
		if err := checkServerURL(good); err != nil {
			t.Errorf("%q: %v", good, err)
		}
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
