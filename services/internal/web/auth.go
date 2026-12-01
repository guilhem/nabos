// Package web holds the admin authentication of the local interface.
package web

import (
	"crypto/pbkdf2"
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

	"github.com/guilhem/nabos/services/internal/config"
	"golang.org/x/sys/unix"
)

const (
	CookieName  = "nab_session"
	maxSessions = 32
	maxFailures = 5
	lockout     = time.Minute
	iterations  = 60000 // about a second on a Pi Zero
	presenceTTL = 5 * time.Minute
	minPassword = 8
	maxPassword = 128
)

var (
	ErrLocked         = errors.New("trop d'essais, réessayez dans une minute")
	ErrNoPresence     = errors.New("appuyez d'abord sur le bouton de la tête du lapin")
	ErrConfigured     = errors.New("un mot de passe existe déjà")
	ErrPasswordLength = errors.New("le mot de passe doit faire de 8 à 128 caractères")
	errBadPassword    = errors.New("mot de passe incorrect")
)

func hashPassword(pw string, salt []byte, iter int) string {
	k, _ := pbkdf2.Key(sha256.New, pw, salt, iter, 32)
	return hex.EncodeToString(k)
}

func NewAdmin(pw string) (config.Admin, error) {
	if len(pw) < minPassword || len(pw) > maxPassword {
		return config.Admin{}, ErrPasswordLength
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return config.Admin{}, err
	}
	return config.Admin{Salt: hex.EncodeToString(salt), Hash: hashPassword(pw, salt, iterations), Iterations: iterations}, nil
}

func checkPassword(a config.Admin, pw string) bool {
	salt, err := hex.DecodeString(a.Salt)
	if err != nil || a.Hash == "" || a.Iterations <= 0 {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(hashPassword(pw, salt, a.Iterations)), []byte(a.Hash)) == 1
}

type Auth struct {
	store   *config.Store
	prefs   *PreferencesPolicy
	Now     func() time.Time
	MonoNow func() uint64

	// login serialises password checks: the global lockout cannot be
	// bypassed by concurrent attempts, and hashing is rate limited.
	login sync.Mutex

	mu                  sync.Mutex
	sessions            map[string]time.Time
	failures            int
	locked              time.Time
	armed               bool
	cutoff              uint64
	presence            uint64
	lastPress           string
	lastPressAt         uint64
	setupReportComplete bool
}

// PresenceStatus describes the current setup proof and the last observed button press.
type PresenceStatus struct {
	State       string
	LastPress   string
	LastPressAt uint64 // CLOCK_MONOTONIC at observation, in nanoseconds
}

func NewAuth(store *config.Store, prefs *PreferencesPolicy) *Auth {
	a := &Auth{store: store, prefs: prefs, Now: time.Now, MonoNow: monotonicNow, sessions: map[string]time.Time{}}
	a.setupReportComplete = a.Configured()
	return a
}

func (a *Auth) Configured() bool { return a.store.Get().Admin.Hash != "" }

func monotonicNow() uint64 {
	var ts unix.Timespec
	if unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts) != nil || ts.Nano() <= 0 {
		return 0
	}
	return uint64(ts.Nano())
}

// ArmPresence opens setup once. Reloads must preserve the cutoff and proof.
func (a *Auth) ArmPresence() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.armed {
		now := a.MonoNow()
		if now == 0 {
			return false
		}
		a.armed, a.cutoff, a.presence = true, now, 0
	}
	return true
}

func (a *Auth) DisarmPresence() {
	a.mu.Lock()
	a.armed, a.cutoff, a.presence = false, 0, 0
	a.mu.Unlock()
}

// MarkPresence uses the GPIO CLOCK_MONOTONIC edge and returns its diagnostic
// outcome while first setup is incomplete.
func (a *Auth) MarkPresence(edge uint64) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.MonoNow()
	var result string
	switch {
	case !a.armed:
		result = "not_armed"
	case edge == 0:
		result = "missing_timestamp"
	case now == 0:
		result = "clock_unavailable"
	case edge <= a.cutoff:
		result = "before_arm"
	case edge > now:
		result = "future"
	case now-edge >= uint64(presenceTTL):
		result = "stale"
	case edge <= a.presence:
		result = "out_of_order"
	default:
		a.presence = edge
		result = "accepted"
	}
	if !a.setupReportComplete {
		a.lastPress, a.lastPressAt = result, now
		return result
	}
	return ""
}

// present is called with mu held, including at the config commit boundary.
func (a *Auth) present() bool {
	return a.presentAt(a.MonoNow())
}

func (a *Auth) presentAt(now uint64) bool {
	return a.armed && a.cutoff < a.presence && a.presence <= now && now-a.presence < uint64(presenceTTL)
}

func (a *Auth) Present() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.present()
}

// PresenceStatus reads the proof without arming or extending it.
func (a *Auth) PresenceStatus() PresenceStatus {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.MonoNow()
	state := "waiting"
	switch {
	case a.setupReportComplete || !a.armed:
		state = "inactive"
	case a.presentAt(now):
		state = "confirmed"
	case a.presence > a.cutoff && a.presence <= now:
		state = "expired"
	}
	return PresenceStatus{State: state, LastPress: a.lastPress, LastPressAt: a.lastPressAt}
}

// Reset forgets the password (physical recovery: click then hold the button).
func (a *Auth) Reset() error {
	settings, err := a.store.Update(func(s *config.Settings) error {
		// Keep the report and the persisted admin synchronized with concurrent setup.
		a.mu.Lock()
		s.Admin = config.Admin{}
		return nil
	})
	a.sessions = map[string]time.Time{}
	a.armed, a.cutoff, a.presence = false, 0, 0
	a.setupReportComplete = settings.Admin.Hash != ""
	if !a.setupReportComplete {
		a.lastPress, a.lastPressAt = "", 0
	}
	a.mu.Unlock()
	return err
}

func (a *Auth) newSession() string {
	prefs, _ := a.prefs.Current()
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	tok := hex.EncodeToString(b)
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.Now()
	oldest, oldestExp := "", time.Time{}
	for k, exp := range a.sessions {
		if !now.Before(exp) {
			delete(a.sessions, k)
		} else if oldest == "" || exp.Before(oldestExp) {
			oldest, oldestExp = k, exp
		}
	}
	if len(a.sessions) >= maxSessions {
		delete(a.sessions, oldest)
	}
	a.sessions[tok] = now.Add(time.Duration(prefs.SessionHours) * time.Hour)
	return tok
}

// Setup sets the first password; it needs a recent button press and is
// refused once a password exists.
func (a *Auth) Setup(pw string) (string, error) {
	if !a.Present() {
		return "", ErrNoPresence
	}
	admin, err := NewAdmin(pw)
	if err != nil {
		return "", err
	}
	// Acquire Store before Auth, so invalidation can proceed while Update waits.
	// Keep Auth locked through persistence, then release it before newSession.
	locked := false
	settings, err := a.store.Update(func(s *config.Settings) error {
		a.mu.Lock()
		locked = true
		if !a.present() {
			return ErrNoPresence
		}
		if s.Admin.Hash != "" {
			return ErrConfigured
		}
		s.Admin = admin
		return nil
	})
	if locked {
		a.setupReportComplete = settings.Admin.Hash != ""
		a.mu.Unlock()
	}
	if err != nil {
		return "", err
	}
	return a.newSession(), nil
}

func (a *Auth) ChangePassword(old, pw string) error {
	if err := a.check(old); err != nil {
		return err
	}
	admin, err := NewAdmin(pw)
	if err != nil {
		return err
	}
	if _, err := a.store.Update(func(s *config.Settings) error { s.Admin = admin; return nil }); err != nil {
		return err
	}
	a.mu.Lock()
	a.sessions = map[string]time.Time{}
	a.mu.Unlock()
	return nil
}

// check verifies pw under the login lock with the global failure counter.
func (a *Auth) check(pw string) error {
	a.login.Lock()
	defer a.login.Unlock()
	a.mu.Lock()
	locked := a.Now().Before(a.locked)
	a.mu.Unlock()
	if locked {
		return ErrLocked
	}
	ok := len(pw) <= maxPassword && checkPassword(a.store.Get().Admin, pw)
	a.mu.Lock()
	defer a.mu.Unlock()
	if !ok {
		a.failures++
		if a.failures >= maxFailures {
			a.failures = 0
			a.locked = a.Now().Add(lockout)
		}
		return errBadPassword
	}
	a.failures = 0
	return nil
}

func (a *Auth) Login(pw string) (string, error) {
	if err := a.check(pw); err != nil {
		return "", err
	}
	return a.newSession(), nil
}

func (a *Auth) Logout(r *http.Request) {
	if c, err := r.Cookie(CookieName); err == nil {
		a.mu.Lock()
		delete(a.sessions, c.Value)
		a.mu.Unlock()
	}
}

func (a *Auth) Valid(r *http.Request) bool {
	c, err := r.Cookie(CookieName)
	if err != nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	exp, ok := a.sessions[c.Value]
	if !ok || !a.Now().Before(exp) {
		delete(a.sessions, c.Value)
		return false
	}
	return true
}

func (a *Auth) SetCookie(w http.ResponseWriter, r *http.Request, tok string) {
	a.mu.Lock()
	expires := a.sessions[tok]
	remaining := expires.Sub(a.Now())
	a.mu.Unlock()
	if remaining <= 0 {
		return
	}
	http.SetCookie(w, &http.Cookie{Name: CookieName, Value: tok, Path: Path(r, "/"), Secure: Scheme(r) == "https", HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: int((remaining + time.Second - 1) / time.Second), Expires: expires})
}

// sameOrigin rejects cross-site form posts (CSRF) in addition to SameSite cookies.
func sameOrigin(r *http.Request) bool {
	values := r.Header.Values("Origin")
	origin := len(values) != 0
	if !origin {
		values = r.Header.Values("Referer")
	}
	if len(values) != 1 || values[0] == "" {
		return false
	}
	u, err := url.Parse(values[0])
	return err == nil && u.Scheme == Scheme(r) && u.Host == r.Host && u.User == nil &&
		(!origin || (u.Path == "" && u.RawQuery == "" && !u.ForceQuery && u.Fragment == ""))
}

// Middleware protects everything except the public paths.
func (a *Auth) Middleware(next http.Handler, public ...string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead && !sameOrigin(r) {
			http.Error(w, "cross-site request refused", http.StatusForbidden)
			return
		}
		for _, p := range public {
			if r.URL.Path == p || (strings.HasSuffix(p, "/") && strings.HasPrefix(r.URL.Path, p)) {
				next.ServeHTTP(w, r)
				return
			}
		}
		switch {
		case !a.Configured():
			http.Redirect(w, r, Path(r, "/setup"), http.StatusSeeOther)
		case !a.Valid(r):
			if r.Method == http.MethodGet {
				http.Redirect(w, r, Path(r, "/login"), http.StatusSeeOther)
			} else {
				http.Error(w, "authentication required", http.StatusUnauthorized)
			}
		default:
			next.ServeHTTP(w, r)
		}
	})
}

// Loopback reports whether the request comes from the rabbit itself.
func Loopback(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	ip := net.ParseIP(host)
	return err == nil && ip != nil && ip.IsLoopback()
}
