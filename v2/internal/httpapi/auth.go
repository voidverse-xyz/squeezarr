package httpapi

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	sessionTTL  = 12 * time.Hour
	loginWindow = 15 * time.Minute
	loginLimit  = 5
)

type attempts struct {
	count int
	until time.Time
}

// Only session digests are retained in process memory. A monitor restart
// invalidates previous sessions without persisting any administrative secret.
type auth struct {
	passwordless bool
	digest       [32]byte
	mu           sync.Mutex
	sessions     map[[32]byte]time.Time
	failures     map[string]attempts
	now          func() time.Time
}

func newAuth(password string, passwordless bool) *auth {
	return &auth{passwordless: passwordless && password == "", digest: sha256.Sum256([]byte(password)),
		sessions: map[[32]byte]time.Time{}, failures: map[string]attempts{}, now: time.Now}
}

type session struct {
	Passwordless  bool   `json:"passwordless"`
	Authenticated bool   `json:"authenticated"`
	ExpiresAt     int64  `json:"expiresAt,omitempty"`
	Token         string `json:"token,omitempty"`
}

func bearer(r *http.Request) [32]byte {
	header := r.Header.Get("Authorization")
	if !strings.HasPrefix(header, "Bearer ") {
		return [32]byte{}
	}
	return sha256.Sum256([]byte(strings.TrimPrefix(header, "Bearer ")))
}

func (a *auth) current(r *http.Request) session {
	if a.passwordless {
		return session{Passwordless: true, Authenticated: true}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	key := bearer(r)
	expires, ok := a.sessions[key]
	if !ok || !expires.After(a.now()) {
		delete(a.sessions, key)
		return session{}
	}
	return session{Authenticated: true, ExpiresAt: expires.UnixMilli()}
}

func (a *auth) login(r *http.Request) response {
	var input struct {
		Password string `json:"password"`
	}
	if err := decode(r, &input); err != nil {
		return badRequest()
	}
	if a.passwordless {
		return ok("authenticated", a.current(r))
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	for k, v := range a.failures {
		if !v.until.After(now) {
			delete(a.failures, k)
		}
	}
	for k, expiry := range a.sessions {
		if !expiry.After(now) {
			delete(a.sessions, k)
		}
	}
	failure := a.failures[host]
	if failure.count >= loginLimit || len(a.sessions) >= 1024 || len(a.failures) >= 4096 {
		return failureResponse(429, "too_many_attempts")
	}
	password := strings.TrimSpace(input.Password)
	supplied := sha256.Sum256([]byte(password))
	if password == "" || subtle.ConstantTimeCompare(a.digest[:], supplied[:]) != 1 {
		if failure.count == 0 {
			failure.until = now.Add(loginWindow)
		}
		failure.count++
		a.failures[host] = failure
		return failureResponse(401, "invalid_password")
	}
	delete(a.failures, host)
	token := rand.Text() + rand.Text()
	expires := now.Add(sessionTTL)
	a.sessions[sha256.Sum256([]byte(token))] = expires
	return ok("authenticated", session{Authenticated: true, Token: token, ExpiresAt: expires.UnixMilli()})
}

func (a *auth) logout(r *http.Request) response {
	a.mu.Lock()
	delete(a.sessions, bearer(r))
	a.mu.Unlock()
	return ok("logged_out", nil)
}
