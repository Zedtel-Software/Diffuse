// Package auth implements password sign-in, 30-day sessions and brute-force protection.
package auth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Zedtel-Software/diffuse/internal/store"
	"golang.org/x/crypto/bcrypt"
)

// SessionLifetime is how long a sign-in lasts.
const SessionLifetime = 30 * 24 * time.Hour

var (
	ErrWrongPassword = errors.New("wrong password")
	ErrRateLimited   = errors.New("too many attempts; try again in a minute")
)

// Auth checks passwords and session tokens. With an empty password the server is open.
type Auth struct {
	password string
	store    *store.Store
	limiter  *Limiter
	now      func() time.Time
	// Verify signs in people whose accounts are elsewhere (Jellyfin), returning their account
	// and their token there. Nil: only accounts with a password here.
	Verify func(ctx context.Context, name, password string) (store.Account, string, error)
}

// Person is who a request comes from.
type Person struct {
	Account store.Account // zero for the server's own password
	// Admin may change the server's setup and sees every channel.
	Admin bool
	// Jellyfin is their own sign-in there ("" = none).
	Jellyfin string
	Token    string
}

func New(password string, st *store.Store) *Auth {
	a := &Auth{password: password, store: st, limiter: NewLimiter(5, time.Minute), now: time.Now}
	_ = st.PruneSessions(SessionLifetime, a.Tag(), a.now())
	return a
}

// Open reports whether no password is set.
func (a *Auth) Open() bool { return a.password == "" }

// Tag identifies the current password without storing it; sessions from an old password stop working.
func (a *Auth) Tag() string {
	sum := sha256.Sum256([]byte("transfuse:" + a.password))
	return hex.EncodeToString(sum[:8])
}

// Login checks the password and creates a session.
func (a *Auth) Login(password, client, ip string) (store.Session, error) {
	if !a.limiter.Allow(ip, a.now()) {
		return store.Session{}, ErrRateLimited
	}
	if !a.Open() && subtle.ConstantTimeCompare([]byte(password), []byte(a.password)) != 1 {
		a.limiter.Fail(ip, a.now())
		return store.Session{}, ErrWrongPassword
	}
	s := store.Session{Token: store.NewToken(), CreatedAt: a.now(), PasswordTag: a.Tag(), Client: client}
	return s, a.store.PutSession(s)
}

// LoginAs signs a person in by name.
func (a *Auth) LoginAs(ctx context.Context, name, password, client, ip string) (store.Session, error) {
	if !a.limiter.Allow(ip, a.now()) {
		return store.Session{}, ErrRateLimited
	}
	name = strings.TrimSpace(name)
	var account store.Account
	jellyfin := ""
	found := false
	for _, x := range a.store.Accounts() {
		if x.PasswordHash != "" && strings.EqualFold(x.Name, name) {
			if bcrypt.CompareHashAndPassword([]byte(x.PasswordHash), []byte(password)) == nil {
				account, found = x, true
			}
			break
		}
	}
	if !found && a.Verify != nil {
		var err error
		if account, jellyfin, err = a.Verify(ctx, name, password); err == nil {
			found = true
		} else if !errors.Is(err, ErrWrongPassword) {
			return store.Session{}, err // it couldn't be checked: not the person's fault
		}
	}
	if !found || account.Disabled {
		a.limiter.Fail(ip, a.now())
		return store.Session{}, ErrWrongPassword
	}
	s := store.Session{Token: store.NewToken(), CreatedAt: a.now(), PasswordTag: a.Tag(), Client: client, AccountID: account.ID, JellyfinToken: jellyfin}
	return s, a.store.PutSession(s)
}

// HashPassword prepares an account's password for storing.
func HashPassword(password string) (string, error) {
	h, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	return string(h), err
}

// Who returns the person behind a token.
func (a *Auth) Who(token string) (Person, bool) {
	if !a.Valid(token) {
		return Person{}, false
	}
	if a.Open() {
		return Person{Admin: true}, true
	}
	s, _ := a.store.Session(token)
	if s.AccountID == "" {
		return Person{Admin: true, Token: token}, true
	}
	account, err := a.store.Account(s.AccountID)
	if err != nil {
		return Person{}, false
	}
	return Person{Account: account, Admin: account.Admin, Jellyfin: s.JellyfinToken, Token: token}, true
}

// Valid reports whether token is a live session (always true when open).
func (a *Auth) Valid(token string) bool {
	if a.Open() {
		return true
	}
	if token == "" {
		return false
	}
	s, ok := a.store.Session(token)
	if !ok || s.PasswordTag != a.Tag() || a.now().Sub(s.CreatedAt) >= SessionLifetime {
		return false
	}
	if s.AccountID == "" {
		return true
	}
	account, err := a.store.Account(s.AccountID)
	return err == nil && !account.Disabled
}

// Logout ends a session.
func (a *Auth) Logout(token string) error { return a.store.DeleteSession(token) }

// TokenFrom reads the token from "Authorization: Bearer", the X-Transfuse-Token header,
// a "token" query parameter (for video players) or the session cookie (web admin).
func TokenFrom(r *http.Request) string {
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		return strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
	}
	if h := r.Header.Get("X-Transfuse-Token"); h != "" {
		return h
	}
	if q := r.URL.Query().Get("token"); q != "" {
		return q
	}
	if c, err := r.Cookie("transfuse_session"); err == nil {
		return c.Value
	}
	return ""
}

// ClientIP is the remote address without the port.
func ClientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// Limiter pauses an address after `max` failures within `window`, for `window`.
type Limiter struct {
	mu       sync.Mutex
	max      int
	window   time.Duration
	failures map[string][]time.Time
	paused   map[string]time.Time
}

func NewLimiter(max int, window time.Duration) *Limiter {
	return &Limiter{max: max, window: window, failures: map[string][]time.Time{}, paused: map[string]time.Time{}}
}

func (l *Limiter) Allow(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if until, ok := l.paused[key]; ok {
		if now.Before(until) {
			return false
		}
		delete(l.paused, key)
		delete(l.failures, key)
	}
	return true
}

func (l *Limiter) Fail(key string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	recent := l.failures[key][:0]
	for _, t := range l.failures[key] {
		if now.Sub(t) < l.window {
			recent = append(recent, t)
		}
	}
	recent = append(recent, now)
	l.failures[key] = recent
	if len(recent) >= l.max {
		l.paused[key] = now.Add(l.window)
	}
}
