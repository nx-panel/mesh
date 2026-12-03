package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nx-panel/addon-kit/addon"
	"github.com/nx-panel/addon-kit/auth"

	"github.com/nx-panel/mesh/internal/config"
	"github.com/nx-panel/mesh/internal/store"
)

// TestResetPasswordRefusesAWrongDirectory: a directory with no NX Mesh
// database is refused rather than given a new one, so the command never
// reports success on a password nothing reads.
func TestResetPasswordRefusesAWrongDirectory(t *testing.T) {
	dir := t.TempDir()
	err := adminCmd([]string{"reset-password", "-data", dir})
	if err == nil || !strings.Contains(err.Error(), "no NX Mesh database") {
		t.Fatalf("a directory with no database: %v", err)
	}
	if err := adminCmd([]string{"reset-password"}); err == nil {
		t.Fatal("no data directory was taken")
	}
	if err := adminCmd([]string{"rename"}); err == nil || !strings.Contains(err.Error(), "usage") {
		t.Fatalf("an unknown admin command: %v", err)
	}
}

// TestResetPasswordNeedsAUserAmongSeveral: with one admin it is that one;
// with two it will not guess.
func TestResetPasswordNeedsAUserAmongSeveral(t *testing.T) {
	dir := t.TempDir()
	gdb, err := store.Open(filepath.Join(dir, "mesh.db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range []string{"alice", "bob"} {
		if err := store.ResetPassword(gdb, u, "a-long-password"); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("NX_DATA_DIR", dir)
	stdinLine(t, "another-long-one\n")
	if err := adminCmd([]string{"reset-password"}); err == nil || !strings.Contains(err.Error(), "-user") {
		t.Fatalf("two admins and no -user: %v", err)
	}
}

// stdinLine makes standard input a pipe holding text for the test.
func stdinLine(t *testing.T, text string) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.WriteString(text); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	old := os.Stdin
	os.Stdin = r
	t.Cleanup(func() {
		os.Stdin = old
		_ = r.Close()
	})
}

// TestANewInstallOverKeptDataSetsItsPassword: installed again over the
// data an earlier install kept (another claim code), the admin gets the new
// install's password, the earlier endpoint id is dropped, and the next
// start is not a new install again.
func TestANewInstallOverKeptDataSetsItsPassword(t *testing.T) {
	dir := t.TempDir()
	gdb, err := store.Open(filepath.Join(dir, "mesh.db"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{AdminUsername: "admin", AdminPassword: "the-first-password"}
	first, err := addon.New(addon.Config{Manifest: builtinManifest, DataDir: dir, ClaimCode: "FIRST-CODE"})
	if err != nil {
		t.Fatal(err)
	}
	if err := firstAdmin(gdb, first, cfg); err != nil {
		t.Fatal(err)
	}
	if err := store.Set(gdb, "panel.endpoint_id", "7"); err != nil {
		t.Fatal(err)
	}
	a0, _, _ := store.AdminByName(gdb, "admin")
	oldSession, err := store.StartSession(gdb, a0.ID)
	if err != nil {
		t.Fatal(err)
	}
	cfg.AdminPassword = "the-second-password"
	again, err := addon.New(addon.Config{Manifest: builtinManifest, DataDir: dir, ClaimCode: "SECOND-CODE"})
	if err != nil {
		t.Fatal(err)
	}
	if !again.NewInstall() {
		t.Fatal("another claim code over kept data is not a new install")
	}
	if err := firstAdmin(gdb, again, cfg); err != nil {
		t.Fatal(err)
	}
	a, _, _ := store.AdminByName(gdb, "admin")
	if !auth.CheckPassword(a.PasswordHash, "the-second-password") {
		t.Fatal("the new install's password was not set")
	}
	if _, err := store.AdminOf(gdb, oldSession); err == nil {
		t.Fatal("a session from before the new install survived it")
	}
	if v, _ := store.Lookup(gdb, "panel.endpoint_id"); v != "" {
		t.Fatalf("the earlier endpoint id %q was kept", v)
	}
	restart, err := addon.New(addon.Config{Manifest: builtinManifest, DataDir: dir, ClaimCode: "SECOND-CODE"})
	if err != nil {
		t.Fatal(err)
	}
	if restart.NewInstall() {
		t.Fatal("a restart after the new install is a new install again")
	}
}
