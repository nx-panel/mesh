// Package store is NX Mesh's own database: its admins, their sessions, and
// the few values it keeps about the panel (the endpoint it made there).
// Headscale keeps its own database beside it (internal/mesh).
package store

import (
	"errors"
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
	LastLoginAt  int64  `gorm:"not null;default:0"`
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
		return nil, err
	}
	if err := gdb.AutoMigrate(&Admin{}, &Session{}, &Value{}); err != nil {
		return nil, err
	}
	return gdb, nil
}

// Get is a kept value, "" when there is none.
func Get(gdb *gorm.DB, key string) string {
	var v Value
	if gdb.Where("key = ?", key).Limit(1).Find(&v).Error != nil {
		return ""
	}
	return v.Value
}

// Set keeps a value; "" deletes it.
func Set(gdb *gorm.DB, key, value string) error {
	if value == "" {
		return gdb.Where("key = ?", key).Delete(&Value{}).Error
	}
	return gdb.Save(&Value{Key: key, Value: value}).Error
}

// EnsureFirst makes the first admin from the install's answers when there
// is none, and reports whether it did. Without a password it makes nobody:
// `mesh admin reset-password` is then the way in.
func EnsureFirst(gdb *gorm.DB, username, password string) (bool, error) {
	var n int64
	if err := gdb.Model(&Admin{}).Count(&n).Error; err != nil {
		return false, err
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
	return true, gdb.Create(&Admin{Username: username, PasswordHash: hash}).Error
}

// ResetPassword sets an admin's password, making the account when it is
// not there, and ends its sessions.
func ResetPassword(gdb *gorm.DB, username, password string) error {
	hash, err := auth.HashPassword(password)
	if err != nil {
		return err
	}
	return gdb.Transaction(func(tx *gorm.DB) error {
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
}

// StartSession records a session and returns its token.
func StartSession(gdb *gorm.DB, adminID uint) (string, error) {
	tok := auth.RandomToken()
	err := gdb.Create(&Session{
		TokenHash: auth.HashToken(tok), AdminID: adminID, ExpiresAt: time.Now().Add(SessionTTL).Unix(),
	}).Error
	if err == nil {
		gdb.Model(&Admin{}).Where("id = ?", adminID).Update("last_login_at", time.Now().Unix())
	}
	return tok, err
}

// ErrSignedOut is a missing, unknown or expired session.
var ErrSignedOut = errors.New("not signed in")

// AdminOf is the admin a session token signs in.
func AdminOf(gdb *gorm.DB, token string) (Admin, error) {
	var s Session
	if token == "" || gdb.Where("token_hash = ?", auth.HashToken(token)).First(&s).Error != nil {
		return Admin{}, ErrSignedOut
	}
	if time.Now().Unix() >= s.ExpiresAt {
		gdb.Delete(&s)
		return Admin{}, ErrSignedOut
	}
	var a Admin
	if err := gdb.First(&a, s.AdminID).Error; err != nil {
		return Admin{}, ErrSignedOut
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

// SweepSessions deletes every session past its expiry.
func SweepSessions(gdb *gorm.DB, now time.Time) error {
	return gdb.Where("expires_at <= ?", now.Unix()).Delete(&Session{}).Error
}
