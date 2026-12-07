// Package classic lets this app share sessions and logins with the Laravel
// PHP ("Laravel Classic") app it is replacing, which runs in the same process
// for every route Go hasn't claimed yet. Laravel for Go already encrypts
// cookies and payloads the way Laravel Classic does; this package translates
// the parts whose formats differ: the session payload, the logged-in user's
// session keys, and the remember-me cookie.
//
// It supports Laravel Classic's database and redis drivers for sessions
// (with session.serialization set to json), the cache and queues, and the
// "web" session guard backed by the users table.
package classic

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"strings"

	"go.laravel.com/config"
	"go.laravel.com/crypt"
	"go.laravel.com/db"
)

// Laravel Classic's SessionGuard names its keys after the class:
// 'login_web_'.sha1(SessionGuard::class) and 'remember_web_'.sha1(...).
var (
	guardHash      = sha1Hex(`Illuminate\Auth\SessionGuard`)
	loginKey       = "login_web_" + guardHash
	rememberCookie = "remember_web_" + guardHash
)

const (
	passwordHashKey = "password_hash_web"
	usersTable      = "users"
)

// Laravel for Go's names for the same things.
const (
	goUserIDKey      = "_auth.web.id"
	goFingerprintKey = "_auth.web.fingerprint"
	goRememberCookie = "remember_web"
)

// signatures converts between the two frameworks' signatures of a user's
// password hash, which each puts in the session and the remember cookie so a
// password change logs out other devices. Laravel Classic signs with the raw
// APP_KEY string, "base64:" prefix included, and Laravel for Go with the
// decoded key bytes.
type signatures struct {
	classicKey []byte
	goKey      []byte
}

func signaturesFrom(ctx context.Context) (signatures, error) {
	encrypter, err := crypt.From(ctx)
	if err != nil {
		return signatures{}, err
	}
	return signatures{classicKey: []byte(config.From(ctx).App.Key), goKey: encrypter.Keys()[0]}, nil
}

// toGo re-signs a Laravel Classic signature for Laravel for Go. It returns ""
// when the signature doesn't match the user's current password hash, so the
// session or cookie stops authenticating, as it would in Laravel Classic.
func (s signatures) toGo(password, classic string) string {
	if !equal(sign(s.classicKey, password), classic) && !equal(password, classic) {
		return ""
	}
	return sign(s.goKey, password)
}

// toClassic is toGo in the other direction.
func (s signatures) toClassic(password, fingerprint string) string {
	if !equal(sign(s.goKey, password), fingerprint) {
		return ""
	}
	return sign(s.classicKey, password)
}

// passwordOf returns the password hash of the user with id, or "" when there
// is no such user.
func passwordOf(ctx context.Context, id string) (string, error) {
	type user struct{ Password string }
	users, err := db.Table(usersTable).Select("password").Where("id", "=", id).Limit(1).Get[user](ctx)
	if err != nil || len(users) == 0 {
		return "", err
	}
	return users[0].Password, nil
}

func sign(key []byte, value string) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(value))
	return hex.EncodeToString(mac.Sum(nil))
}

func equal(a, b string) bool {
	return hmac.Equal([]byte(a), []byte(b))
}

func sha1Hex(s string) string {
	sum := sha1.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

// ShareEnv gives Laravel Classic the settings a host such as Laravel Cloud
// sets for Laravel for Go: the database arrives as DATABASE_URL, which Laravel
// Classic reads as DB_URL, with DB_CONNECTION naming its driver. It also
// names the session cookie the way Laravel Classic does (APP_NAME's slug plus
// "-session"; Laravel for Go would add "_session"), so both apps share one
// session. Call it before PHP starts; variables already set win.
func ShareEnv() {
	if os.Getenv("SESSION_COOKIE") == "" {
		name := os.Getenv("APP_NAME")
		if name == "" {
			name = "laravel"
		}
		os.Setenv("SESSION_COOKIE", slug(name)+"-session")
	}
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		return
	}
	if os.Getenv("DB_URL") == "" {
		os.Setenv("DB_URL", url)
	}
	if os.Getenv("DB_CONNECTION") == "" {
		scheme, _, _ := strings.Cut(url, "://")
		switch scheme {
		case "postgres", "postgresql", "pgsql":
			os.Setenv("DB_CONNECTION", "pgsql")
		case "mysql", "mariadb":
			os.Setenv("DB_CONNECTION", scheme)
		}
	}
}

// ConfigureDatabase ignores a DB_CONNECTION that names one of Laravel
// Classic's connections, such as pgsql, rather than one of Laravel for Go's:
// both apps read it, and Laravel for Go then uses DATABASE_URL. Call it from
// Options.Configure.
func ConfigureDatabase(cfg *config.Config) {
	if _, ok := cfg.Database.Connections[cfg.Database.Default]; !ok {
		cfg.Database.Default = ""
	}
}
