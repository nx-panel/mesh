// Command mesh is NX Mesh, the official open addon that runs Headscale for
// an NX fleet: one tailnet of the operator's own that the panel's tailscale
// endpoint points every node at, with direct links between the nodes and no
// relay. Headscale is compiled in (internal/hscontrol, UPSTREAM.md); nothing
// else is started.
//
//	mesh                                     serve (the default)
//	mesh admin reset-password -user U -pass P
//	mesh version
//
// Configuration comes from the environment, the way the install passes it
// (internal/config): NX_OPT_PORT, NX_OPT_PUBLIC_URL, NX_OPT_HTTPS,
// NX_OPT_STUN_PORT, NX_OPT_BASE_PATH, NX_OPT_ADMIN_USERNAME,
// NX_OPT_ADMIN_PASSWORD, NX_OPT_TRUSTED_PROXIES, NX_OPT_LISTEN,
// NX_CLAIM_CODE, NX_DATA_DIR, NX_MANIFEST_FILE.
package main

import (
	"context"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/nx-panel/addon-kit/addon"
	"github.com/nx-panel/addon-kit/manifest"
	"github.com/nx-panel/addon-kit/panel"

	"github.com/nx-panel/mesh/internal/config"
	"github.com/nx-panel/mesh/internal/mesh"
	"github.com/nx-panel/mesh/internal/panelsync"
	"github.com/nx-panel/mesh/internal/store"
	"github.com/nx-panel/mesh/internal/web"
)

//go:embed nx-addon.json
var builtinManifest []byte

// syncEvery is how often the endpoint is checked and stale devices removed.
const syncEvery = 5 * time.Minute

func main() {
	log.SetFlags(log.LstdFlags)
	cmd := "run"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	var err error
	switch cmd {
	case "run":
		err = run()
	case "admin":
		err = adminCmd(os.Args[2:])
	case "version", "-v", "--version":
		fmt.Println("mesh", version())
	default:
		err = fmt.Errorf("unknown command %q: run, admin reset-password, version", cmd)
	}
	if err != nil {
		log.Fatal(err)
	}
}

// version is the manifest's, read without addon.New, which would draw a
// claim code into the data directory as a side effect.
func version() string {
	m, err := manifest.Parse(builtinManifest)
	if err != nil {
		return "unknown"
	}
	return m.Version
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return err
	}
	gdb, err := store.Open(filepath.Join(cfg.DataDir, "mesh.db"))
	if err != nil {
		return err
	}
	raw := builtinManifest
	if cfg.ManifestFile != "" {
		if raw, err = os.ReadFile(cfg.ManifestFile); err != nil {
			return fmt.Errorf("NX_MANIFEST_FILE: %w", err)
		}
	}
	stunPublic, stunListen := cfg.STUN()
	m, err := mesh.Open(mesh.Options{
		Dir:            filepath.Join(cfg.DataDir, "headscale"),
		ServerURL:      cfg.PublicURL,
		STUN:           stunPublic,
		STUNListen:     stunListen,
		TrustedProxies: web.TrustedProxies(cfg.TrustedProxies),
		LogLevel:       cfg.LogLevel,
	})
	if err != nil {
		return err
	}
	defer m.Close()
	a, err := addon.New(addon.Config{Manifest: raw, DataDir: cfg.DataDir}.FromEnv())
	if err != nil {
		return err
	}
	if made, err := store.EnsureFirst(gdb, cfg.AdminUsername, cfg.AdminPassword); err != nil {
		return fmt.Errorf("the first admin: %w", err)
	} else if made {
		log.Printf("made the first admin, %q, from the install's answers", cfg.AdminUsername)
	}
	ps := &panelsync.Sync{DB: gdb, Mesh: m, ControlURL: cfg.PublicURL, Panel: func() panelsync.Panel {
		c := a.Credentials()
		if c == nil || c.Token == "" {
			return nil
		}
		return &panel.Client{Base: c.Panel.URL, Token: c.Token}
	}}
	bg, stopBg := context.WithCancel(context.Background())
	defer stopBg()
	a.OnEvent(func(e addon.Event) {
		// The panel says goodbye before it deletes the token: forget the
		// credentials so NX Mesh can be registered again.
		if e.Event == "panel.addon_removed" {
			if err := a.Forget(); err != nil {
				log.Printf("forget: %v", err)
			}
		}
	})
	// Registered: make the endpoint at once rather than at the next tick.
	a.OnSetup(func(addon.Credentials) {
		go func() {
			if err := ps.Once(bg); err != nil {
				log.Printf("panel: %v", err)
			}
		}()
	})
	var work sync.WaitGroup
	work.Go(func() { ps.Run(bg, syncEvery) })
	work.Go(func() {
		t := time.NewTicker(time.Hour)
		defer t.Stop()
		for {
			select {
			case <-bg.Done():
				return
			case <-t.C:
				_ = store.SweepSessions(gdb, time.Now())
			}
		}
	})

	app := &web.Server{DB: gdb, Addon: a, Mesh: m, Sync: ps, Cfg: cfg, Version: a.Manifest().Version}
	srv := &http.Server{
		Addr: cfg.Addr(), Handler: app.Handler(),
		ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 2 * time.Minute, IdleTimeout: 2 * time.Minute,
	}
	log.Printf("nx mesh %s on %s; control server %s", a.Manifest().Version, cfg.Addr(), cfg.PublicURL)
	httpsCtx, stopHTTPS := context.WithCancel(context.Background())
	defer stopHTTPS()
	errs := make(chan error, 1)
	if app.HTTPS() {
		go func() { errs <- app.ServeHTTPS(httpsCtx) }()
	} else {
		go func() { errs <- srv.ListenAndServe() }()
	}
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	select {
	case err := <-errs:
		stopBg()
		work.Wait()
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-stop:
		var err error
		if app.HTTPS() {
			stopHTTPS()
			select {
			case err = <-errs:
				if errors.Is(err, http.ErrServerClosed) {
					err = nil
				}
			case <-time.After(11 * time.Second):
			}
		} else {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			// The nodes' map streams are long polls: Shutdown waits for
			// them only as long as the context allows.
			err = srv.Shutdown(ctx)
			if errors.Is(err, context.DeadlineExceeded) {
				err = srv.Close()
			}
		}
		stopBg()
		work.Wait()
		return err
	}
	return nil
}

// adminCmd is the recovery path: set an admin's password (making the
// account if it is not there) and end its sessions.
func adminCmd(args []string) error {
	if len(args) == 0 || args[0] != "reset-password" {
		return errors.New("usage: mesh admin reset-password -user U -pass P")
	}
	fl := flag.NewFlagSet("reset-password", flag.ContinueOnError)
	user := fl.String("user", "admin", "the admin's username")
	pass := fl.String("pass", "", "the new password (at least 10 characters)")
	if err := fl.Parse(args[1:]); err != nil {
		return err
	}
	if *pass == "" {
		return errors.New("-pass is required")
	}
	dir := os.Getenv("NX_DATA_DIR")
	if dir == "" {
		dir = "data"
	}
	gdb, err := store.Open(filepath.Join(dir, "mesh.db"))
	if err != nil {
		return err
	}
	if err := store.ResetPassword(gdb, *user, *pass); err != nil {
		return err
	}
	fmt.Printf("the password of %q is set and its sessions ended\n", *user)
	return nil
}
