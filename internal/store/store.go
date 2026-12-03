// Package store is NX Mesh's own database: its admins, their sessions, and
// the few values it keeps about the panel (the endpoint it made there).
// Headscale keeps its own database beside it (internal/mesh).
package store

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/nx-panel/addon-kit/auth"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// SessionTTL is how long a sign-in lasts.
const SessionTTL = 7 * 24 * time.Hour

// Admin is one admin account.
type Admin struct {
	ID           uint   `gorm:"primaryKey"`
	Username     string `gorm:"uniqueIndex;not null"`
	PasswordHash string `gorm:"not null"`
	CreatedAt    int64  `gorm:"autoCreateTime"`
}

// Session is one sign-in, kept as the hash of its token.
type Session struct {
	ID        uint   `gorm:"primaryKey"`
	TokenHash string `gorm:"uniqueIndex;not null"`
	AdminID   uint   `gorm:"index;not null"`
	ExpiresAt int64  `gorm:"not null"`
}

// Value is one named value NX Mesh keeps.
type Value struct {
	Key   string `gorm:"primaryKey"`
	Value string `gorm:"not null;default:''"`
}

// Open opens (and migrates) the database file.
func Open(path string) (*gorm.DB, error) {
	gdb, err := gorm.Open(sqlite.Open(path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(10000)&_pragma=foreign_keys(1)"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := gdb.AutoMigrate(&Admin{}, &Session{}, &Value{}); err != nil {
		if sqlDB, derr := gdb.DB(); derr == nil {
			_ = sqlDB.Close()
		}
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return gdb, nil
}

// Get is a kept value, "" when there is none or it cannot be read: for
// what is only shown. A value something is decided on is read with Lookup.
func Get(gdb *gorm.DB, key string) string {
	v, _ := Lookup(gdb, key)
	return v
}

// Lookup is a kept value, "" when there is none, and an error when the
// database cannot be read.
func Lookup(gdb *gorm.DB, key string) (string, error) {
	var v Value
	if err := gdb.Where("key = ?", key).Limit(1).Find(&v).Error; err != nil {
		return "", fmt.Errorf("reading %s: %w", key, err)
	}
	return v.Value, nil
}

// Set keeps a value; "" deletes it.
func Set(gdb *gorm.DB, key, value string) error {
	var err error
	if value == "" {
		err = gdb.Where("key = ?", key).Delete(&Value{}).Error
	} else {
		err = gdb.Save(&Value{Key: key, Value: value}).Error
	}
	if err != nil {
		return fmt.Errorf("keeping %s: %w", key, err)
	}
	return nil
}

// EnsureFirst makes the first admin from the install's answers when there
// is none, and reports whether it did. Without a password it makes nobody:
// `mesh admin reset-password` is then the way in.
func EnsureFirst(gdb *gorm.DB, username, password string) (bool, error) {
	var n int64
	if err := gdb.Model(&Admin{}).Count(&n).Error; err != nil {
		return false, fmt.Errorf("counting the admins: %w", err)
	}
	if n > 0 || password == "" {
		return false, nil
	}
	username = strings.TrimSpace(username)
	if username == "" {
		username = "admin"
	}
	hash, err := auth.HashPassword(password)
	if err != nil {
		return false, err
	}
	if err := gdb.Create(&Admin{Username: username, PasswordHash: hash}).Error; err != nil {
		return false, fmt.Errorf("making the first admin: %w", err)
	}
	return true, nil
}

// ResetPassword sets an admin's password, making the account when it is
// not there, and ends its sessions.
func ResetPassword(gdb *gorm.DB, username, password string) error {
	hash, err := auth.HashPassword(password)
	if err != nil {
		return err
	}
	err = gdb.Transaction(func(tx *gorm.DB) error {
		var a Admin
		err := tx.Where("username = ?", username).First(&a).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return tx.Create(&Admin{Username: username, PasswordHash: hash}).Error
		}
		if err != nil {
			return err
		}
		if err := tx.Model(&a).Update("password_hash", hash).Error; err != nil {
			return err
		}
		return tx.Where("admin_id = ?", a.ID).Delete(&Session{}).Error
	})
	if err != nil {
		return fmt.Errorf("setting %s's password: %w", username, err)
	}
	return nil
}

// StartSession records a session and returns its token.
func StartSession(gdb *gorm.DB, adminID uint) (string, error) {
	tok := auth.RandomToken()
	err := gdb.Create(&Session{
		TokenHash: auth.HashToken(tok), AdminID: adminID, ExpiresAt: time.Now().Add(SessionTTL).Unix(),
	}).Error
	return tok, err
}

// AdminNames lists every admin's username.
func AdminNames(gdb *gorm.DB) ([]string, error) {
	var names []string
	if err := gdb.Model(&Admin{}).Order("username").Pluck("username", &names).Error; err != nil {
		return nil, fmt.Errorf("reading the admins: %w", err)
	}
	return names, nil
}

// AdminByName is the admin with that username, and whether there is one.
func AdminByName(gdb *gorm.DB, username string) (Admin, bool, error) {
	var a Admin
	err := gdb.Where("username = ?", username).First(&a).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return Admin{}, false, nil
	}
	if err != nil {
		return Admin{}, false, fmt.Errorf("reading the admin: %w", err)
	}
	return a, true, nil
}

// ChangePassword sets an admin's password and ends every other session of
// theirs but keep's. A password the kit refuses (auth.ErrShortPassword,
// auth.ErrLongPassword) changes nothing.
func ChangePassword(gdb *gorm.DB, adminID uint, password, keep string) error {
	hash, err := auth.HashPassword(password)
	if err != nil {
		return err
	}
	return gdb.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&Admin{}).Where("id = ?", adminID).Update("password_hash", hash).Error; err != nil {
			return err
		}
		return EndOtherSessions(tx, adminID, keep)
	})
}

// ErrSignedOut is a missing, unknown or expired session.
var ErrSignedOut = errors.New("not signed in")

// AdminOf is the admin a session token signs in.
// A database that cannot be read is an error of its own, not a sign-out.
func AdminOf(gdb *gorm.DB, token string) (Admin, error) {
	if token == "" {
		return Admin{}, ErrSignedOut
	}
	var s Session
	err := gdb.Where("token_hash = ?", auth.HashToken(token)).First(&s).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return Admin{}, ErrSignedOut
	}
	if err != nil {
		return Admin{}, fmt.Errorf("reading the session: %w", err)
	}
	if time.Now().Unix() >= s.ExpiresAt {
		// The sweep removes it too; a failure here only leaves it to that.
		_ = gdb.Delete(&s).Error
		return Admin{}, ErrSignedOut
	}
	var a Admin
	err = gdb.First(&a, s.AdminID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return Admin{}, ErrSignedOut
	}
	if err != nil {
		return Admin{}, fmt.Errorf("reading the session's admin: %w", err)
	}
	return a, nil
}

// EndSession deletes a session.
func EndSession(gdb *gorm.DB, token string) error {
	return gdb.Where("token_hash = ?", auth.HashToken(token)).Delete(&Session{}).Error
}

// EndOtherSessions ends every session of an admin but the one with keep's
// token.
func EndOtherSessions(gdb *gorm.DB, adminID uint, keep string) error {
	return gdb.Where("admin_id = ? AND token_hash <> ?", adminID, auth.HashToken(keep)).Delete(&Session{}).Error
}

// EndAllSessions ends every admin's every session.
func EndAllSessions(gdb *gorm.DB) error {
	if err := gdb.Where("1 = 1").Delete(&Session{}).Error; err != nil {
		return fmt.Errorf("ending the sessions: %w", err)
	}
	return nil
}

// SweepSessions deletes every session past its expiry.
func SweepSessions(gdb *gorm.DB, now time.Time) error {
	return gdb.Where("expires_at <= ?", now.Unix()).Delete(&Session{}).Error
}
