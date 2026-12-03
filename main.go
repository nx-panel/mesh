// Command mesh is NX Mesh, the official open addon that runs Headscale for
// an NX fleet: one tailnet of the operator's own that the panel's tailscale
// endpoint points every node at, with direct links between the nodes and no
// relay. Headscale is compiled in (internal/hscontrol, UPSTREAM.md); nothing
// else is started.
//
//	mesh                                     serve (the default)
//	mesh admin reset-password [-user U] [-data DIR]   (password on stdin)
//	mesh version
//
// Configuration comes from the environment, the way the install passes it
// (internal/config): NX_OPT_PORT, NX_OPT_PUBLIC_URL, NX_OPT_HTTPS,
// NX_OPT_STUN_PORT, NX_OPT_BASE_PATH, NX_OPT_ADMIN_USERNAME,
// NX_OPT_ADMIN_PASSWORD, NX_OPT_TRUSTED_PROXIES, NX_OPT_LISTEN,
// NX_CLAIM_CODE, NX_PANEL_URL (the panel's address before registration,
// for https: panel), NX_DATA_DIR, NX_MANIFEST_FILE, NX_MESH_LOG_LEVEL
// (Headscale's), NX_HTTP_LISTEN (acme-http's port 80), NX_ACME_DIRECTORY
// and NX_ACME_INSECURE (a test CA).
package main

import (
	"bufio"
	"context"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/nx-panel/addon-kit/addon"
	"github.com/nx-panel/addon-kit/manifest"
	"github.com/nx-panel/addon-kit/panel"
	"golang.org/x/term"
	"gorm.io/gorm"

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
		return fmt.Errorf("the data directory: %w", err)
	}
	gdb, err := store.Open(filepath.Join(cfg.DataDir, "mesh.db"))
	if err != nil {
		return fmt.Errorf("the admin's database: %w", err)
	}
	if sqlDB, err := gdb.DB(); err == nil {
		defer sqlDB.Close()
	}
	raw := builtinManifest
	if cfg.ManifestFile != "" {
		if raw, err = os.ReadFile(cfg.ManifestFile); err != nil {
			return fmt.Errorf("NX_MANIFEST_FILE: %w", err)
		}
	}
	stunPublic, stunListen := cfg.STUN()
	m, err := mesh.Open(mesh.Options{
		Dir:        filepath.Join(cfg.DataDir, "headscale"),
		ServerURL:  cfg.PublicURL,
		STUN:       stunPublic,
		STUNListen: stunListen,
		LogLevel:   cfg.LogLevel,
	})
	if err != nil {
		return err
	}
	defer m.Close()
	// Healthy is Headscale's database answering: the panel's health check
	// then says whether a node could register, not only that the port is up.
	healthy := func() error {
		_, err := m.Policy()
		return err
	}
	a, err := addon.New(addon.Config{Manifest: raw, DataDir: cfg.DataDir, Healthy: healthy}.FromEnv())
	if err != nil {
		return fmt.Errorf("the addon: %w", err)
	}
	if err := firstAdmin(gdb, a, cfg); err != nil {
		return err
	}
	ps := &panelsync.Sync{
		DB: gdb, Mesh: m, ControlURL: cfg.PublicURL,
		Panel: func() panelsync.Panel {
			c := a.Credentials()
			if c == nil || c.Token == "" {
				return nil
			}
			return &panel.Client{Base: c.Panel.URL, Token: c.Token}
		},
		PanelID: func() string {
			if c := a.Credentials(); c != nil {
				return c.Panel.ID
			}
			return ""
		},
		ForgetCredentials: a.Forget,
	}
	bg, stopBg := context.WithCancel(context.Background())
	defer stopBg()
	a.OnEventErr(func(e addon.Event) error {
		// The panel says goodbye before it deletes the token: forget the
		// credentials so NX Mesh can be registered again, and the endpoint,
		// which is a row of that panel's pool. An error has the panel
		// deliver the event again.
		if e.Event != "panel.addon_removed" {
			return nil
		}
		return ps.ForgetPanel()
	})
	// Registered: make the endpoint at once rather than at the next tick.
	a.OnSetup(func(addon.Credentials) { ps.Kick() })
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

// firstAdmin makes the first admin from the install's answers. A new
// install over the data an earlier one kept (another claim code) gives the
// install's password to its admin instead — it would otherwise go unused
// beside the earlier admin — and drops the earlier registration's
// endpoint id, which the kit has dropped the registration of.
func firstAdmin(gdb *gorm.DB, a *addon.Addon, cfg config.Config) error {
	if a.NewInstall() {
		if cfg.AdminPassword != "" {
			// config.Load names "admin" when the install gave no name. The
			// admin of that name gets the install's password (made when
			// there is none); every session ends, any admin's: whoever
			// installs again owns NX Mesh now.
			if err := store.ResetPassword(gdb, cfg.AdminUsername, cfg.AdminPassword); err != nil {
				return fmt.Errorf("the admin of the new install: %w", err)
			}
			if err := store.EndAllSessions(gdb); err != nil {
				return fmt.Errorf("the new install: %w", err)
			}
			log.Printf("a new install over kept data: %q has the install's password; every session is ended", cfg.AdminUsername)
		}
		if err := panelsync.ForgetEndpoint(gdb); err != nil {
			return fmt.Errorf("the new install: %w", err)
		}
		if err := a.NewInstallApplied(); err != nil {
			return fmt.Errorf("the new install: %w", err)
		}
		return nil
	}
	made, err := store.EnsureFirst(gdb, cfg.AdminUsername, cfg.AdminPassword)
	switch {
	case err != nil:
		return fmt.Errorf("the first admin: %w", err)
	case made:
		log.Printf("made the first admin, %q, from the install's answers", cfg.AdminUsername)
	default:
		if names, err := store.AdminNames(gdb); err == nil && len(names) == 0 {
			log.Printf("there is no admin and the install gave no admin_password: run `mesh admin reset-password` to make one")
		}
	}
	return nil
}

// adminUsage is how the recovery command is run.
const adminUsage = `usage: mesh admin reset-password [-user U] [-data DIR]
The new password is read from standard input, never from the command line.
-user may be left out when there is one admin, or none (then "admin" is made).
  installed by script: cd /opt/nx-addons/mesh && sudo -u nx-mesh bin/mesh admin reset-password -data data
  in docker:           docker exec -it nx-mesh mesh admin reset-password`

// adminCmd is the recovery path: set an admin's password (making the
// account if it is not there) and end its sessions.
func adminCmd(args []string) error {
	if len(args) == 0 || args[0] != "reset-password" {
		return errors.New(adminUsage)
	}
	fl := flag.NewFlagSet("reset-password", flag.ContinueOnError)
	user := fl.String("user", "", "the admin's username; left out, the only admin's")
	dir := fl.String("data", os.Getenv("NX_DATA_DIR"), "NX Mesh's data directory (NX_DATA_DIR)")
	if err := fl.Parse(args[1:]); err != nil {
		return err
	}
	if *dir == "" {
		return errors.New("name the data directory with -data or NX_DATA_DIR\n" + adminUsage)
	}
	path := filepath.Join(*dir, "mesh.db")
	// A wrong directory would otherwise get a database of its own, and the
	// command would report success on a password nothing reads.
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("no NX Mesh database at %s: %w", path, err)
	}
	pass, err := readPassword()
	if err != nil {
		return err
	}
	gdb, err := store.Open(path)
	if err != nil {
		return err
	}
	if *user == "" {
		names, err := store.AdminNames(gdb)
		if err != nil {
			return err
		}
		switch len(names) {
		case 0:
			*user = "admin"
		case 1:
			*user = names[0]
		default:
			return fmt.Errorf("there are %d admins (%s): name one with -user", len(names), strings.Join(names, ", "))
		}
	}
	if err := store.ResetPassword(gdb, *user, pass); err != nil {
		return err
	}
	fmt.Printf("the password of %q is set and its sessions ended\n", *user)
	return nil
}

// readPassword reads the new password from standard input: typed, without
// echo, at a terminal, or the first line of a pipe.
func readPassword() (string, error) {
	fd := int(os.Stdin.Fd())
	if term.IsTerminal(fd) {
		fmt.Fprint(os.Stderr, "new password: ")
		raw, err := term.ReadPassword(fd)
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return "", err
		}
		return string(raw), nil
	}
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	if line = strings.TrimRight(line, "\r\n"); line == "" {
		return "", errors.New("no password on standard input")
	}
	return line, nil
}
