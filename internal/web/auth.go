package web

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/fadlee/firebird25-autobackup/internal/store"
)

const (
	sessionCookie   = "fbbackup_session"
	sessionDuration = 24 * time.Hour
	csrfHeader      = "X-CSRF-Token"
	csrfField       = "csrf"

	maxFailures  = 5
	failWindow   = 15 * time.Minute
	lockDuration = 15 * time.Minute
)

// NewToken returns 32 random bytes in hex.
func NewToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// HashToken is how session and API tokens are stored.
func HashToken(t string) string {
	h := sha256.Sum256([]byte(t))
	return hex.EncodeToString(h[:])
}

func equal(a, b string) bool {
	// Compare digests so that the length does not leak either.
	x, y := sha256.Sum256([]byte(a)), sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(x[:], y[:]) == 1
}

// checkPassword always fails when no password is configured (token-only
// setup): otherwise an empty password would log anyone in.
func (s *Server) checkPassword(user, pass string) bool {
	cfg := s.App.Engine.Cfg
	if cfg.UIPassword == "" || pass == "" {
		return false
	}
	u, p := equal(user, cfg.UIUser), equal(pass, cfg.UIPassword)
	return u && p
}

// limiter locks an address after repeated failed logins.
type limiter struct {
	mu      sync.Mutex
	entries map[string]*attempts
}

type attempts struct {
	failures []time.Time
	locked   time.Time // until
}

func (l *limiter) locked(ip string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	a := l.entries[ip]
	return a != nil && now.Before(a.locked)
}

func (l *limiter) fail(ip string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.entries == nil {
		l.entries = map[string]*attempts{}
	}
	// Forget old entries so the map cannot grow forever.
	for k, a := range l.entries {
		if now.After(a.locked) && (len(a.failures) == 0 || now.Sub(a.failures[len(a.failures)-1]) > failWindow) {
			delete(l.entries, k)
		}
	}
	a := l.entries[ip]
	if a == nil {
		a = &attempts{}
		l.entries[ip] = a
	}
	for len(a.failures) > 0 && now.Sub(a.failures[0]) > failWindow {
		a.failures = a.failures[1:]
	}
	a.failures = append(a.failures, now)
	if len(a.failures) >= maxFailures {
		a.locked, a.failures = now.Add(lockDuration), nil
	}
}

func (l *limiter) succeed(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.entries, ip)
}

// trusted reports whether the direct peer is the configured reverse proxy.
func (s *Server) trusted(ip net.IP) bool {
	n := s.App.Engine.Cfg.TrustedProxy
	return n != nil && ip != nil && n.Contains(ip)
}

func peer(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// clientIP is the peer, or what a trusted proxy says it forwarded for.
func (s *Server) clientIP(r *http.Request) string {
	ip := peer(r)
	if !s.trusted(net.ParseIP(ip)) {
		return ip
	}
	// The right-most address not added by the proxy itself is the client.
	parts := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for i := len(parts) - 1; i >= 0; i-- {
		p := net.ParseIP(strings.TrimSpace(parts[i]))
		if p == nil {
			break
		}
		if !s.trusted(p) {
			return p.String()
		}
	}
	return ip
}

func (s *Server) isHTTPS(r *http.Request) bool {
	return r.TLS != nil || s.trusted(net.ParseIP(peer(r))) && strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

// sameOrigin reports whether a browser request comes from this UI. Browsers
// send Origin on POST and DELETE requests; a missing Origin means a
// non-browser client. SameSite=Lax alone does not help: another port on the
// same host is still "same-site".
func sameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	return err == nil && u.Host == r.Host
}

func safeMethod(m string) bool { return m == http.MethodGet || m == http.MethodHead }

// identity is who made an authenticated request.
type identity struct {
	name    string
	session *store.Session // nil for tokens and Basic auth
}

var (
	errNoAuth = errors.New("authentication required")
	errCSRF   = errors.New("cross-site request refused")
	errLocked = errors.New("too many failed logins; try again in 15 minutes")
)

func (s *Server) session(r *http.Request) (store.Session, bool) {
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return store.Session{}, false
	}
	v, err := s.App.Store.Session(HashToken(c.Value))
	return v, err == nil
}

// authenticate accepts a bearer token, Basic auth or a session cookie.
func (s *Server) authenticate(r *http.Request) (identity, error) {
	ip, now := s.clientIP(r), s.App.Engine.Now()
	if token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
		token = strings.TrimSpace(token)
		if legacy := s.App.Engine.Cfg.APIToken; legacy != "" && equal(token, legacy) {
			return identity{name: "token:BACKUP_API_TOKEN"}, nil
		}
		if token != "" {
			t, err := s.App.Store.UseToken(HashToken(token))
			if err == nil {
				return identity{name: "token:" + t.Name}, nil
			}
			if !errors.Is(err, store.ErrNotFound) {
				return identity{}, err
			}
		}
		s.limit.fail(ip, now)
		return identity{}, errNoAuth
	}
	if user, pass, ok := r.BasicAuth(); ok {
		if s.limit.locked(ip, now) {
			return identity{}, errLocked
		}
		if !s.checkPassword(user, pass) {
			s.limit.fail(ip, now)
			s.auditAs(r, user, "login.failed", "basic", "")
			return identity{}, errNoAuth
		}
		if !safeMethod(r.Method) && !sameOrigin(r) {
			return identity{}, errCSRF
		}
		return identity{name: user}, nil
	}
	v, ok := s.session(r)
	if !ok {
		return identity{}, errNoAuth
	}
	if !safeMethod(r.Method) {
		sent := r.Header.Get(csrfHeader)
		if sent == "" {
			sent = r.PostFormValue(csrfField)
		}
		if !sameOrigin(r) || !equal(sent, v.CSRF) {
			return identity{}, errCSRF
		}
	}
	return identity{name: v.Username, session: &v}, nil
}

type identityKey struct{}

func withIdentity(r *http.Request, id identity) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), identityKey{}, id))
}

func who(r *http.Request) identity {
	id, _ := r.Context().Value(identityKey{}).(identity)
	return id
}

// login checks the form and starts a session. It reports why it failed.
func (s *Server) login(w http.ResponseWriter, r *http.Request, user, pass string) error {
	ip, now := s.clientIP(r), s.App.Engine.Now()
	if s.limit.locked(ip, now) {
		s.auditAs(r, user, "login.locked", "", "")
		return errLocked
	}
	if !s.checkPassword(user, pass) {
		s.limit.fail(ip, now)
		s.auditAs(r, user, "login.failed", "", "")
		return errors.New("invalid username or password")
	}
	s.limit.succeed(ip)
	token, err := NewToken()
	if err != nil {
		return err
	}
	csrf, err := NewToken()
	if err != nil {
		return err
	}
	expires := time.Now().Add(sessionDuration)
	if err := s.App.Store.AddSession(HashToken(token), store.Session{Username: user, CSRF: csrf, ExpiresAt: expires}); err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: token, Path: "/", Expires: expires,
		HttpOnly: true, Secure: s.isHTTPS(r), SameSite: http.SameSiteLaxMode})
	s.auditAs(r, user, "login", "", "")
	return nil
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		if err := s.App.Store.DeleteSession(HashToken(c.Value)); err != nil {
			s.App.Engine.Log.Printf("logout: %v", err)
		}
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Path: "/", MaxAge: -1, HttpOnly: true})
}

func (s *Server) auditAs(r *http.Request, actor, action, target, details string) {
	if len(actor) > 100 {
		actor = actor[:100]
	}
	ip := s.clientIP(r)
	if ip == "@" { // Unix socket
		ip = ""
	}
	if err := s.App.Store.Audit(store.AuditEntry{Actor: actor, Action: action, Target: target, Details: details, IP: ip}); err != nil {
		s.App.Engine.Log.Printf("audit: %v", err)
	}
}

func (s *Server) audit(r *http.Request, action, target, details string) {
	s.auditAs(r, who(r).name, action, target, details)
}
