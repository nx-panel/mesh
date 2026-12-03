package store

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/nx-panel/addon-kit/auth"
	"gorm.io/gorm"
)

func testDB(t *testing.T) *gorm.DB {
	t.Helper()
	gdb, err := Open(filepath.Join(t.TempDir(), "mesh.db"))
	if err != nil {
		t.Fatal(err)
	}
	return gdb
}

// TestTheFirstAdminIsMadeOnceAndOnlyWithAPassword.
func TestTheFirstAdminIsMadeOnceAndOnlyWithAPassword(t *testing.T) {
	gdb := testDB(t)
	if made, err := EnsureFirst(gdb, "root", ""); made || err != nil {
		t.Fatalf("no password made an admin: %v, %v", made, err)
	}
	if made, err := EnsureFirst(gdb, "root", "a-long-password"); !made || err != nil {
		t.Fatalf("the first admin: %v, %v", made, err)
	}
	if made, _ := EnsureFirst(gdb, "other", "a-long-password"); made {
		t.Fatal("a second first admin was made")
	}
	if names, _ := AdminNames(gdb); len(names) != 1 || names[0] != "root" {
		t.Fatalf("admins %v", names)
	}
}

// TestResetPasswordEndsEverySession: the way back in also signs out
// whoever held the account.
func TestResetPasswordEndsEverySession(t *testing.T) {
	gdb := testDB(t)
	if _, err := EnsureFirst(gdb, "admin", "a-long-password"); err != nil {
		t.Fatal(err)
	}
	a, _, _ := AdminByName(gdb, "admin")
	tok, err := StartSession(gdb, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := ResetPassword(gdb, "admin", "another-long-one"); err != nil {
		t.Fatal(err)
	}
	if _, err := AdminOf(gdb, tok); !errors.Is(err, ErrSignedOut) {
		t.Fatalf("a session survived the reset: %v", err)
	}
	a, _, _ = AdminByName(gdb, "admin")
	if !auth.CheckPassword(a.PasswordHash, "another-long-one") {
		t.Fatal("the password was not set")
	}
}

// TestChangePasswordKeepsOnlyTheCallersSession, and a password the kit
// refuses changes nothing.
func TestChangePasswordKeepsOnlyTheCallersSession(t *testing.T) {
	gdb := testDB(t)
	if _, err := EnsureFirst(gdb, "admin", "a-long-password"); err != nil {
		t.Fatal(err)
	}
	a, _, _ := AdminByName(gdb, "admin")
	mine, _ := StartSession(gdb, a.ID)
	other, _ := StartSession(gdb, a.ID)
	if err := ChangePassword(gdb, a.ID, "short", mine); !errors.Is(err, auth.ErrShortPassword) {
		t.Fatalf("a short password: %v", err)
	}
	if _, err := AdminOf(gdb, other); err != nil {
		t.Fatal("a refused change ended a session")
	}
	if err := ChangePassword(gdb, a.ID, "another-long-one", mine); err != nil {
		t.Fatal(err)
	}
	if _, err := AdminOf(gdb, mine); err != nil {
		t.Fatal("the caller's session was ended")
	}
	if _, err := AdminOf(gdb, other); !errors.Is(err, ErrSignedOut) {
		t.Fatal("another session survived the change")
	}
}

// TestAnExpiredSessionSignsNobodyIn, before any sweep, and the sweep
// removes one.
func TestAnExpiredSessionSignsNobodyIn(t *testing.T) {
	gdb := testDB(t)
	if _, err := EnsureFirst(gdb, "admin", "a-long-password"); err != nil {
		t.Fatal(err)
	}
	a, _, _ := AdminByName(gdb, "admin")
	expired, _ := StartSession(gdb, a.ID)
	if err := gdb.Model(&Session{}).Where("token_hash = ?", auth.HashToken(expired)).Update("expires_at", time.Now().Unix()).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := AdminOf(gdb, expired); !errors.Is(err, ErrSignedOut) {
		t.Fatal("a session at its expiry still signs in")
	}
	tok, _ := StartSession(gdb, a.ID)
	if _, err := AdminOf(gdb, tok); err != nil {
		t.Fatal("a live session does not sign in")
	}
	if err := SweepSessions(gdb, time.Now().Add(SessionTTL+time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := AdminOf(gdb, tok); !errors.Is(err, ErrSignedOut) {
		t.Fatal("a swept session still signs in")
	}
	if _, err := AdminOf(gdb, ""); !errors.Is(err, ErrSignedOut) {
		t.Fatal("no token signed in")
	}
}

// TestLookupTellsNothingFromAFailure: a value that is not there is "", and
// a database that cannot be read is an error, not "".
func TestLookupTellsNothingFromAFailure(t *testing.T) {
	gdb := testDB(t)
	if v, err := Lookup(gdb, "k"); v != "" || err != nil {
		t.Fatalf("absent: %q, %v", v, err)
	}
	if err := Set(gdb, "k", "v"); err != nil {
		t.Fatal(err)
	}
	if v, _ := Lookup(gdb, "k"); v != "v" {
		t.Fatalf("kept %q", v)
	}
	sqlDB, _ := gdb.DB()
	_ = sqlDB.Close()
	if _, err := Lookup(gdb, "k"); err == nil {
		t.Fatal("a closed database read as an absent value")
	}
}
