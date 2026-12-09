// Package auth protects the roomnode dashboard: a local admin password with
// a first-run setup flow, cookie sessions, login rate limiting and CSRF
// tokens. Devices use the password only; single sign-on (OIDC) is for the
// orchestrator and is off unless AllowOIDC is set.
//
// Its settings are the config.Section named "auth". Get never returns the
// password hash or the OIDC client secret; the store persists them through
// the store.Persister interface (Persist).
package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/elliotmatson/roomnode/internal/config"
)

// Settings are the user-editable auth settings.
type Settings struct {
	SessionHours      int    `json:"session_hours"`
	OIDCEnabled       bool   `json:"oidc_enabled"`
	OIDCIssuer        string `json:"oidc_issuer"`
	OIDCClientID      string `json:"oidc_client_id"`
	OIDCRedirectURL   string `json:"oidc_redirect_url"`
	OIDCAllowedEmails string `json:"oidc_allowed_emails"` // comma/space/newline separated
	OIDCAllowedGroups string `json:"oidc_allowed_groups"` // comma/space/newline separated
	OIDCGroupsClaim   string `json:"oidc_groups_claim"`   // default "groups"
}

// public is what Get returns: no secrets.
type public struct {
	Settings
	PasswordSet         bool `json:"password_set"`
	OIDCClientSecretSet bool `json:"oidc_client_secret_set"`
}

// devicePublic and devicePersisted are Get and Persist without SSO.
type devicePublic struct {
	SessionHours int  `json:"session_hours"`
	PasswordSet  bool `json:"password_set"`
}

type devicePersisted struct {
	SessionHours int    `json:"session_hours"`
	PasswordHash string `json:"password_hash,omitempty"`
}

// persisted is what the store writes to disk.
type persisted struct {
	Settings
	PasswordHash     string `json:"password_hash,omitempty"`
	OIDCClientSecret string `json:"oidc_client_secret,omitempty"`
}

// input is what Set accepts: the settings plus write-only fields.
// Absent keys keep their current value (merge semantics), so a form that
// leaves "password" empty doesn't clear the password.
type input struct {
	Settings
	Password         *string `json:"password"`
	PasswordHash     *string `json:"password_hash"`
	OIDCClientSecret *string `json:"oidc_client_secret"`
}

const (
	defaultSessionHours = 12
	cookieName          = "roomnode_session"
	// AdminUser is the session user name for local password logins.
	AdminUser = "admin"
)

// Session is one logged-in browser.
type Session struct {
	User    string
	CSRF    string
	Expires time.Time
}

// Auth is the "auth" config.Section and the session manager.
type Auth struct {
	// ForceSecureCookies marks session cookies Secure even on plain HTTP
	// requests (use when TLS terminates at a proxy). Cookies are always
	// Secure when the request itself arrived over TLS.
	ForceSecureCookies bool
	// HTTPClient is used for OIDC discovery, JWKS and token calls.
	HTTPClient *http.Client
	// SessionFile, if set, keeps logins across restarts (an update
	// restarts the device). It holds hashes of the session tokens, so the
	// file can't be used to log in. Call LoadSessions after setting it.
	SessionFile string
	// AllowOIDC enables single sign-on settings and login. roomnode devices
	// leave it off (log in to the orchestrator for SSO); stored OIDC
	// settings from older versions are then ignored and dropped.
	AllowOIDC bool

	log *slog.Logger
	now func() time.Time

	mu       sync.Mutex
	set      Settings
	hash     string
	secret   string
	sessions map[string]*Session
	oidc     oidcState

	limiter *Limiter

	// setupCode is the one-time code shown on the TV that first-run setup
	// asks for, so someone else on the network can't claim the device
	// first. setupLimiter counts wrong codes per client and in all.
	setupCode    string
	setupLimiter *Limiter
	setupTotal   *Limiter
}

var _ config.Section = (*Auth)(nil)
var _ config.Schema = (*Auth)(nil)

// New returns an Auth with no password set (first-run setup pending).
func New(log *slog.Logger) *Auth {
	if log == nil {
		log = slog.Default()
	}
	return &Auth{
		HTTPClient: &http.Client{Timeout: 10 * time.Second},
		log:        log,
		now:        time.Now,
		set:        Settings{SessionHours: defaultSessionHours, OIDCGroupsClaim: "groups"},
		sessions:   map[string]*Session{},
		limiter:    NewLimiter(5, 15*time.Minute),

		setupLimiter: NewLimiter(5, 15*time.Minute),
		setupTotal:   NewLimiter(30, 15*time.Minute),
	}
}

// Name implements config.Section.
func (a *Auth) Name() string { return "auth" }

// Title implements config.Section.
func (a *Auth) Title() string { return "Login & Security" }

// Get implements config.Section. It never includes the password hash or
// the OIDC client secret.
func (a *Auth) Get() any {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.AllowOIDC {
		return devicePublic{SessionHours: a.set.SessionHours, PasswordSet: a.hash != ""}
	}
	return public{Settings: a.set, PasswordSet: a.hash != "", OIDCClientSecretSet: a.secret != ""}
}

// Persist implements store.Persister: the on-disk form includes secrets.
func (a *Auth) Persist() any {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.AllowOIDC {
		return devicePersisted{SessionHours: a.set.SessionHours, PasswordHash: a.hash}
	}
	return persisted{Settings: a.set, PasswordHash: a.hash, OIDCClientSecret: a.secret}
}

// Status implements config.Section.
func (a *Auth) Status() any {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	now := a.now()
	for _, s := range a.sessions {
		if now.Before(s.Expires) {
			n++
		}
	}
	st := map[string]any{
		"password_set":    a.hash != "",
		"active_sessions": n,
	}
	if a.AllowOIDC {
		st["oidc_enabled"] = a.set.OIDCEnabled
	}
	return st
}

// Fields implements config.Schema.
// The device dashboard changes the password on its own page (current,
// new and confirm), so the password is not one of these fields.
func (a *Auth) Fields() []config.Field {
	session := config.Field{Key: "session_hours", Label: "Stay logged in for (hours)", Type: "int",
		Min: config.Int(1), Max: config.Int(720), Help: "After this long the dashboard asks for the password again."}
	if !a.AllowOIDC {
		return []config.Field{session}
	}
	return []config.Field{
		session,
		{Key: "oidc_enabled", Label: "Enable single sign-on (OIDC)", Type: "bool"},
		{Key: "oidc_issuer", Label: "OIDC issuer URL", Type: "string", Help: "e.g. https://accounts.google.com"},
		{Key: "oidc_client_id", Label: "OIDC client ID", Type: "string"},
		{Key: "oidc_client_secret", Label: "OIDC client secret", Type: "password", Help: "Leave blank to keep the current secret."},
		{Key: "oidc_redirect_url", Label: "OIDC redirect URL", Type: "string", Help: "http(s)://<this device>/auth/oidc/callback, registered with your identity provider."},
		{Key: "oidc_allowed_emails", Label: "Allowed emails", Type: "text", Help: "One per line. Users matching an email or a group may log in."},
		{Key: "oidc_allowed_groups", Label: "Allowed groups", Type: "text", Help: "One per line."},
		{Key: "oidc_groups_claim", Label: "Groups claim", Type: "string", Help: `ID token claim holding groups (default "groups").`},
	}
}

// Set implements config.Section. Keys absent from raw keep their value.
// "password" sets a new password (hashed here); "password_hash" restores a
// stored hash (used by the store on load and by orchestrator pushes).
func (a *Auth) Set(raw json.RawMessage) error {
	a.mu.Lock()
	cur := a.set
	hash, secret := a.hash, a.secret
	a.mu.Unlock()

	in := input{Settings: cur}
	if err := json.Unmarshal(raw, &in); err != nil {
		return fmt.Errorf("auth: %w", err)
	}
	next := in.Settings
	if !a.AllowOIDC {
		// SSO is the orchestrator's job: ignore OIDC keys (also those an
		// older version stored) and keep them off.
		next = Settings{SessionHours: next.SessionHours}
		secret = ""
	}
	if next.SessionHours == 0 {
		next.SessionHours = defaultSessionHours
	}
	if next.OIDCGroupsClaim == "" {
		next.OIDCGroupsClaim = "groups"
	}
	if in.OIDCClientSecret != nil && *in.OIDCClientSecret != "" {
		secret = *in.OIDCClientSecret
	}
	newHash := hash
	switch {
	case in.Password != nil && *in.Password != "":
		h, err := HashPassword(*in.Password)
		if err != nil {
			return err
		}
		newHash = h
	case in.PasswordHash != nil && *in.PasswordHash != "":
		if _, _, _, err := parseHash(*in.PasswordHash); err != nil {
			return err
		}
		newHash = *in.PasswordHash
	}
	if err := validate(next, secret); err != nil {
		return err
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	if a.set.OIDCIssuer != next.OIDCIssuer {
		a.oidc.provider = nil // rediscover
	}
	a.set, a.secret = next, secret
	if newHash != a.hash {
		if a.hash != "" {
			// Password changed: log everyone out.
			a.sessions = map[string]*Session{}
			a.saveLocked()
		}
		a.hash = newHash
	}
	return nil
}

func validate(s Settings, secret string) error {
	if s.SessionHours < 1 || s.SessionHours > 24*30 {
		return errors.New("session_hours must be between 1 and 720")
	}
	if !s.OIDCEnabled {
		return nil
	}
	return ValidateOIDC(s, secret)
}

// ValidateOIDC checks an OIDC configuration without network access.
func ValidateOIDC(s Settings, secret string) error {
	var errs []error
	if err := checkURL(s.OIDCIssuer, "oidc_issuer"); err != nil {
		errs = append(errs, err)
	}
	if strings.TrimSpace(s.OIDCClientID) == "" {
		errs = append(errs, errors.New("oidc_client_id is required"))
	}
	if secret == "" {
		errs = append(errs, errors.New("oidc_client_secret is required"))
	}
	if err := checkURL(s.OIDCRedirectURL, "oidc_redirect_url"); err != nil {
		errs = append(errs, err)
	} else if u, _ := url.Parse(s.OIDCRedirectURL); u.Path != "/auth/oidc/callback" {
		errs = append(errs, errors.New("oidc_redirect_url must end in /auth/oidc/callback"))
	}
	if len(splitList(s.OIDCAllowedEmails)) == 0 && len(splitList(s.OIDCAllowedGroups)) == 0 {
		errs = append(errs, errors.New("set allowed emails or allowed groups; otherwise anyone at the identity provider could log in"))
	}
	return errors.Join(errs...)
}

// checkURL requires an absolute https URL; plain http is allowed only for
// loopback hosts and for the redirect URL (devices are often HTTP-only on a
// LAN; the provider decides whether to accept it).
func checkURL(raw, key string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return fmt.Errorf("%s must be an absolute http(s) URL", key)
	}
	if u.Scheme == "http" && key == "oidc_issuer" {
		h := u.Hostname()
		if ip := net.ParseIP(h); h != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return fmt.Errorf("%s must use https", key)
		}
	}
	return nil
}

func splitList(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\n' || r == '\r' || r == '\t' || r == ';'
	})
}

// NeedsSetup reports whether no admin password has been set yet.
func (a *Auth) NeedsSetup() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.hash == ""
}

// OIDCEnabled reports whether SSO login should be offered.
func (a *Auth) OIDCEnabled() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.AllowOIDC && a.set.OIDCEnabled
}

// ErrWrongCurrent is returned by CheckCurrent for a wrong current password.
var ErrWrongCurrent = errors.New("the current password is not right")

// CheckCurrent verifies the current password before a change, with the
// same rate limiting as logins (keyed by the client address).
func (a *Auth) CheckCurrent(r *http.Request, pw string) error {
	ip := ClientIP(r)
	key := LimitKey(ip)
	if !a.limiter.Take(key) {
		return ErrRateLimited
	}
	if !a.CheckPassword(pw) {
		a.log.Warn("wrong current password on password change", "ip", ip)
		return ErrWrongCurrent
	}
	a.limiter.Reset(key)
	return nil
}

// verifySem bounds concurrent password hashing (PBKDF2 is deliberately
// slow): a burst of logins from many addresses can't use every CPU.
var verifySem = make(chan struct{}, 2)

// CheckPassword verifies the admin password.
func (a *Auth) CheckPassword(pw string) bool {
	a.mu.Lock()
	h := a.hash
	a.mu.Unlock()
	if h == "" {
		return false
	}
	verifySem <- struct{}{}
	defer func() { <-verifySem }()
	return VerifyPassword(h, pw)
}

// ErrBadSetupCode is returned by CheckSetupCode for a wrong code.
var ErrBadSetupCode = errors.New("that setup code is not right; check the code on the screen")

// SetupCode returns the six-digit code the TV shows during first-run
// setup, or "" once a password is set.
func (a *Auth) SetupCode() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.hash != "" {
		a.setupCode = ""
		return ""
	}
	if a.setupCode == "" {
		n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
		if err != nil {
			return ""
		}
		a.setupCode = fmt.Sprintf("%06d", n.Int64())
	}
	return a.setupCode
}

// CheckSetupCode verifies the setup code, rate limited per client and in
// total (so a network full of guessers gets few tries).
func (a *Auth) CheckSetupCode(r *http.Request, code string) error {
	ip := ClientIP(r)
	key := LimitKey(ip)
	if !a.setupLimiter.Take(key) || !a.setupTotal.Take("all") {
		return ErrRateLimited
	}
	want := a.SetupCode()
	code = strings.TrimSpace(code)
	if want == "" || subtle.ConstantTimeCompare([]byte(code), []byte(want)) != 1 {
		a.log.Warn("wrong setup code", "ip", ip)
		return ErrBadSetupCode
	}
	a.setupLimiter.Reset(key)
	return nil
}

// Limiter returns the login rate limiter.
func (a *Auth) Limiter() *Limiter { return a.limiter }

// ErrRateLimited is returned when too many logins failed from one client.
var ErrRateLimited = errors.New("too many failed logins; try again later")

// ErrBadPassword is returned for a wrong password.
var ErrBadPassword = errors.New("incorrect password")

// PasswordLogin checks pw with rate limiting keyed by the client IP and, on
// success, starts a session (setting the cookie on w).
func (a *Auth) PasswordLogin(w http.ResponseWriter, r *http.Request, pw string) error {
	ip := ClientIP(r)
	key := LimitKey(ip)
	if !a.limiter.Take(key) {
		return ErrRateLimited
	}
	if !a.CheckPassword(pw) {
		a.log.Warn("failed dashboard login", "ip", ip)
		return ErrBadPassword
	}
	a.limiter.Reset(key)
	_, err := a.StartSession(w, r, AdminUser)
	return err
}

// StartSession creates a session for user and sets the cookie.
func (a *Auth) StartSession(w http.ResponseWriter, r *http.Request, user string) (*Session, error) {
	tok, err := randToken()
	if err != nil {
		return nil, err
	}
	csrf, err := randToken()
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	hours := a.set.SessionHours
	exp := a.now().Add(time.Duration(hours) * time.Hour)
	s := &Session{User: user, CSRF: csrf, Expires: exp}
	a.gcLocked()
	a.sessions[sessionKey(tok)] = s
	a.saveLocked()
	a.mu.Unlock()
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName,
		Value:    tok,
		Path:     "/",
		Expires:  exp,
		MaxAge:   hours * 3600,
		HttpOnly: true,
		Secure:   a.secure(r),
		SameSite: http.SameSiteLaxMode,
	})
	return s, nil
}

// Logout ends the request's session and clears the cookie.
func (a *Auth) Logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(cookieName); err == nil {
		a.mu.Lock()
		delete(a.sessions, sessionKey(c.Value))
		a.saveLocked()
		a.mu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: a.secure(r), SameSite: http.SameSiteLaxMode})
}

// SessionFor returns the request's valid session, if any.
func (a *Auth) SessionFor(r *http.Request) (*Session, bool) {
	c, err := r.Cookie(cookieName)
	if err != nil || c.Value == "" {
		return nil, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	s, ok := a.sessions[sessionKey(c.Value)]
	if !ok {
		return nil, false
	}
	if !a.now().Before(s.Expires) {
		delete(a.sessions, sessionKey(c.Value))
		return nil, false
	}
	cp := *s
	return &cp, true
}

// sessionKey is how a session token is stored: its SHA-256, so neither
// the map nor the session file holds a usable cookie.
func sessionKey(tok string) string {
	h := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(h[:])
}

// LoadSessions reads the logins kept in SessionFile.
func (a *Auth) LoadSessions() {
	if a.SessionFile == "" {
		return
	}
	b, err := os.ReadFile(a.SessionFile)
	if err != nil {
		return
	}
	var m map[string]*Session
	if err := json.Unmarshal(b, &m); err != nil {
		a.log.Warn("session file unreadable; everyone logs in again", "err", err)
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	for k, s := range m {
		if s != nil && now.Before(s.Expires) && len(k) == 64 {
			a.sessions[k] = s
		}
	}
}

// saveLocked writes the sessions to SessionFile (0600, atomically).
func (a *Auth) saveLocked() {
	if a.SessionFile == "" {
		return
	}
	a.gcLocked()
	b, err := json.Marshal(a.sessions)
	if err != nil {
		return
	}
	tmp := a.SessionFile + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		a.log.Warn("saving logins failed", "err", err)
		return
	}
	if err := os.Rename(tmp, a.SessionFile); err != nil {
		a.log.Warn("saving logins failed", "err", err)
	}
}

func (a *Auth) gcLocked() {
	now := a.now()
	for k, s := range a.sessions {
		if !now.Before(s.Expires) {
			delete(a.sessions, k)
		}
	}
}

func (a *Auth) secure(r *http.Request) bool {
	return a.ForceSecureCookies || r.TLS != nil
}

type ctxKey struct{}

// FromContext returns the session attached by Require.
func FromContext(r *http.Request) (*Session, bool) {
	s, ok := r.Context().Value(ctxKey{}).(*Session)
	return s, ok
}

// Require protects next. Unauthenticated requests get 401 JSON for paths
// under /api/, otherwise a redirect to /setup (no password yet) or /login.
// Unsafe methods (POST, PUT, PATCH, DELETE) must carry the session's CSRF
// token in the X-CSRF-Token header or the "csrf_token" form field.
func (a *Auth) Require(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s, ok := a.SessionFor(r)
		if !ok {
			if strings.HasPrefix(r.URL.Path, "/api/") {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				w.Write([]byte(`{"error":"authentication required"}`))
				return
			}
			dest := "/login"
			if a.NeedsSetup() {
				dest = "/setup"
			}
			http.Redirect(w, r, dest, http.StatusSeeOther)
			return
		}
		if !safeMethod(r.Method) && !validCSRF(r, s.CSRF) {
			http.Error(w, "invalid or missing CSRF token", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r.WithContext(withSession(r.Context(), s)))
	})
}

func safeMethod(m string) bool {
	return m == http.MethodGet || m == http.MethodHead || m == http.MethodOptions
}

func validCSRF(r *http.Request, want string) bool {
	got := r.Header.Get("X-CSRF-Token")
	if got == "" {
		got = r.PostFormValue("csrf_token")
	}
	return got != "" && subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

// SameOrigin is a CSRF check for forms posted before a session exists
// (login, setup): if the browser sent Origin (or Referer), it must match
// the request's Host. Combined with SameSite=Lax cookies this blocks
// cross-site login/setup posts.
func SameOrigin(r *http.Request) bool {
	src := r.Header.Get("Origin")
	if src == "" {
		src = r.Header.Get("Referer")
	}
	if src == "" || src == "null" {
		return src == "" // non-browser clients send neither
	}
	u, err := url.Parse(src)
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}

// ClientIP is the TCP peer address (X-Forwarded-For is not trusted).
func ClientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func randToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
